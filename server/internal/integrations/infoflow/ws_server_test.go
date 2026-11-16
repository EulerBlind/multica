package infoflow

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk/bot/websocket"
)

// fakeGateway is a real WebSocket server standing in for the InfoFlow gateway.
// mode decides what a connected socket does: "echo" answers every ping with a
// pong and also sends its own ping (so the adapter must pong back), "silent"
// never writes and never closes (the half-open socket: NAT/LB drop with no FIN),
// "refuse" rejects the upgrade.
type fakeGateway struct {
	server *httptest.Server
	mode   atomic.Value

	mu      sync.Mutex
	pings   int
	pongs   int
	upgrade int
}

func newFakeGateway(t *testing.T) *fakeGateway {
	t.Helper()
	g := &fakeGateway{}
	g.mode.Store("echo")
	g.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.mode.Load() == "refuse" {
			http.Error(w, "refused", http.StatusServiceUnavailable)
			return
		}
		conn, err := coderws.Accept(w, r, &coderws.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow() //nolint:errcheck
		g.mu.Lock()
		g.upgrade++
		g.mu.Unlock()
		ctx := r.Context()
		for {
			_, payload, err := conn.Read(ctx)
			if err != nil {
				return
			}
			frame, err := websocket.DecodeFrame(payload)
			if err != nil {
				continue
			}
			switch headerValue(frame.GetHeaders(), "type") {
			case "ping":
				g.mu.Lock()
				g.pings++
				g.mu.Unlock()
				if g.mode.Load() != "echo" {
					continue
				}
				pong, _ := websocket.EncodeFrame(&websocket.Frame{
					SeqId: frame.GetSeqId(), Method: int32(websocket.MethodControl),
					Headers: []*websocket.Header{{Key: "type", Value: "pong"}}, Payload: []byte("{}"),
				})
				if err := conn.Write(ctx, coderws.MessageBinary, pong); err != nil {
					return
				}
				ping, _ := websocket.EncodeFrame(&websocket.Frame{
					SeqId: 900, Method: int32(websocket.MethodControl),
					Headers: []*websocket.Header{{Key: "type", Value: "ping"}}, Payload: []byte("{}"),
				})
				if err := conn.Write(ctx, coderws.MessageBinary, ping); err != nil {
					return
				}
			case "pong":
				g.mu.Lock()
				g.pongs++
				g.mu.Unlock()
			}
		}
	}))
	t.Cleanup(g.server.Close)
	return g
}

// connector wires a production ackSession whose Phase-2 dial goes to the fake
// gateway through the SDK's real Coder dialer. The endpoint carries a
// ping_interval like the platform's client_config, so the adapter must use it.
func (g *fakeGateway) connector(t *testing.T, logger *slog.Logger) *wsConnector {
	t.Helper()
	connector := &wsConnector{
		httpClient: g.server.Client(),
		appKey:     "key",
		appSecret:  "secret",
		logger:     logger,
		onEvent:    func(context.Context, []byte) error { return nil },
	}
	connector.session = func(context.Context) (infoflowSession, error) {
		ping := 20 * time.Millisecond
		session := newAckSession(&staticAllocator{
			endpoint: websocket.Endpoint{
				URL:    "ws" + strings.TrimPrefix(g.server.URL, "http") + "/ws?connection_id=abc",
				Config: websocket.ServerConfig{PingInterval: &ping},
			},
		}, g.server.Client(), func(ctx context.Context, wire []byte) error {
			return connector.handleFrame(ctx, wire)
		})
		session.logger = logger
		session.dialer = websocket.NewCoderDialer
		return session, nil
	}
	return connector
}

// staticAllocator returns one endpoint (or a fixed error).
type staticAllocator struct {
	endpoint websocket.Endpoint
	err      error
}

func (a *staticAllocator) Allocate(context.Context) (websocket.Endpoint, error) {
	if a.err != nil {
		return websocket.Endpoint{}, a.err
	}
	return a.endpoint, nil
}

func (g *fakeGateway) counts() (pings, pongs, upgrades int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pings, g.pongs, g.upgrade
}

func (g *fakeGateway) waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			pings, pongs, upgrades := g.counts()
			t.Fatalf("timed out waiting for %s (pings=%d pongs=%d upgrades=%d)", what, pings, pongs, upgrades)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestSDKGatewayPingsAndPongs drives the production session against a real
// WebSocket server: the adapter pings on the platform interval, the gateway
// pongs, and the adapter answers the gateway's ping with a pong.
func TestSDKGatewayPingsAndPongs(t *testing.T) {
	g := newFakeGateway(t)
	var logs syncBuffer
	connector := g.connector(t, logTo(&logs))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- connector.run(ctx) }()
	g.waitFor(t, "upstream pings", func() bool { pings, _, _ := g.counts(); return pings >= 2 })
	g.waitFor(t, "the adapter's pong", func() bool { _, pongs, _ := g.counts(); return pongs >= 1 })
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("unexpected errors on a healthy connection: %s", logs.String())
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run after cancellation = %v, want nil", err)
	}
}

// TestSDKGatewayHalfOpenSocketIsRebuilt is the B1 acceptance probe: the server
// goes silent without closing, the watchdog must notice within the read window,
// and the connector must redial (a second upgrade proves the rebuild).
func TestSDKGatewayHalfOpenSocketIsRebuilt(t *testing.T) {
	oldPing, oldWindow, oldInterval, oldJitter := defaultPingInterval, defaultReadDeadline, infoflowReconnectInterval, reconnectJitter
	defer func() {
		defaultPingInterval, defaultReadDeadline = oldPing, oldWindow
		infoflowReconnectInterval, reconnectJitter = oldInterval, oldJitter
	}()
	defaultPingInterval, defaultReadDeadline = 20*time.Millisecond, 150*time.Millisecond
	infoflowReconnectInterval = 10 * time.Millisecond
	reconnectJitter = func(time.Duration) time.Duration { return 0 }

	g := newFakeGateway(t)
	var logs syncBuffer
	connector := g.connector(t, logTo(&logs))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- connector.run(ctx) }()
	g.waitFor(t, "the first pong exchange", func() bool { _, pongs, _ := g.counts(); return pongs >= 1 })
	g.mode.Store("silent")
	g.waitFor(t, "a redial after the watchdog", func() bool { _, _, upgrades := g.counts(); return upgrades >= 2 })
	if !strings.Contains(logs.String(), "silent past read deadline") {
		t.Fatalf("watchdog event not logged: %s", logs.String())
	}
	select {
	case err := <-done:
		t.Fatalf("run returned %v; the session was supposed to reconnect", err)
	default:
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run after cancellation = %v, want nil", err)
	}
}

// TestSDKGatewayRedialFailuresAreBoundedAndLogged is the B2 acceptance probe:
// every redial fails, each attempt is logged with its delay, and the run
// finally returns an exhausted-budget error for the Supervisor.
func TestSDKGatewayRedialFailuresAreBoundedAndLogged(t *testing.T) {
	oldPing, oldWindow := defaultPingInterval, defaultReadDeadline
	oldInterval, oldBudget, oldJitter := infoflowReconnectInterval, maxReconnectAttempts, reconnectJitter
	defer func() {
		defaultPingInterval, defaultReadDeadline = oldPing, oldWindow
		infoflowReconnectInterval, maxReconnectAttempts, reconnectJitter = oldInterval, oldBudget, oldJitter
	}()
	defaultPingInterval, defaultReadDeadline = 20*time.Millisecond, 100*time.Millisecond
	infoflowReconnectInterval, maxReconnectAttempts = 5*time.Millisecond, 2
	reconnectJitter = func(time.Duration) time.Duration { return 0 }

	g := newFakeGateway(t)
	var logs syncBuffer
	connector := g.connector(t, logTo(&logs))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- connector.run(ctx) }()
	g.waitFor(t, "the first connection", func() bool { _, pongs, _ := g.counts(); return pongs >= 1 })
	// From now on the gateway refuses every new socket.
	g.mode.Store("refuse")
	var err error
	select {
	case err = <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("run never returned; redials are unbounded")
	}
	if err == nil || !strings.Contains(err.Error(), "reconnect attempts exhausted") {
		t.Fatalf("err = %v, want the exhausted-budget cause", err)
	}
	if n := strings.Count(logs.String(), "reconnect attempt failed"); n != maxReconnectAttempts {
		t.Fatalf("logged %d failed attempts, want %d: %s", n, maxReconnectAttempts, logs.String())
	}
	if !errors.Is(err, errReconnectExhausted) {
		t.Fatalf("err = %v, want it to wrap errReconnectExhausted", err)
	}
	if !strings.Contains(logs.String(), "reconnect budget spent") {
		t.Fatalf("budget exhaustion not logged: %s", logs.String())
	}
}
