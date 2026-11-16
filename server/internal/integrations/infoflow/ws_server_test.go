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
// "refuse" rejects the upgrade, "slam" completes the handshake, waits for the
// adapter's first liveness frame and closes at once (a gateway shedding sockets
// right after accept).
type fakeGateway struct {
	server *httptest.Server
	mode   atomic.Value

	mu     sync.Mutex
	pings  int
	pongs  int
	accept int
	// live holds the sockets currently attached, so setMode can apply a new
	// rule to them: only a peer that drops a live socket imitates a gateway
	// losing its connections.
	live []*coderws.Conn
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
		g.track(conn)
		defer func() {
			_ = conn.CloseNow()
			g.untrack(conn)
		}()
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
				if g.mode.Load() == "slam" {
					// Handshake done and the adapter is alive: the peer is
					// gone immediately afterwards.
					return
				}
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
	return g.connectorWithPing(t, logger, 20*time.Millisecond)
}

// connectorWithPing is connector with a configurable ping cadence; a short
// cadence lets a test prove the first socket is live before changing the
// gateway's behaviour.
func (g *fakeGateway) connectorWithPing(t *testing.T, logger *slog.Logger, pingInterval time.Duration) *wsConnector {
	t.Helper()
	connector := &wsConnector{
		httpClient: g.server.Client(),
		appKey:     "key",
		appSecret:  "secret",
		logger:     logger,
		onEvent:    func(context.Context, []byte) error { return nil },
	}
	connector.session = func(context.Context) (infoflowSession, error) {
		ping := pingInterval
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

func (g *fakeGateway) track(conn *coderws.Conn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.accept++
	g.live = append(g.live, conn)
}

func (g *fakeGateway) untrack(conn *coderws.Conn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, c := range g.live {
		if c == conn {
			g.live = append(g.live[:i], g.live[i+1:]...)
			return
		}
	}
}

// setMode switches the rule and, for the modes that mean "the peer is gone",
// applies it to the sockets already up.
func (g *fakeGateway) setMode(mode string) {
	g.mode.Store(mode)
	// "silent" leaves the live sockets alone on purpose: a half-open link
	// (NAT/LB blackholing traffic, no FIN) is exactly what the read watchdog
	// must catch. "slam" is the opposite: the peer drops the socket at once.
	if mode != "slam" {
		return
	}
	g.mu.Lock()
	live := append([]*coderws.Conn(nil), g.live...)
	g.mu.Unlock()
	for _, conn := range live {
		_ = conn.CloseNow()
	}
}

func (g *fakeGateway) counts() (pings, pongs, upgrades int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pings, g.pongs, g.accept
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
	oldGrace := defaultStartupGrace
	defer func() {
		defaultPingInterval, defaultReadDeadline = oldPing, oldWindow
		infoflowReconnectInterval, reconnectJitter = oldInterval, oldJitter
		defaultStartupGrace = oldGrace
	}()
	defaultPingInterval, defaultReadDeadline = 20*time.Millisecond, 150*time.Millisecond
	// The first socket must outlive the grace before the watchdog kills it:
	// otherwise it is a bad first connect (terminal), not a redial.
	defaultStartupGrace = 20 * time.Millisecond
	infoflowReconnectInterval = 10 * time.Millisecond
	reconnectJitter = func(time.Duration) time.Duration { return 0 }

	g := newFakeGateway(t)
	var logs syncBuffer
	connector := g.connector(t, logTo(&logs))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- connector.run(ctx) }()
	// Prove the first socket is live (two round trips) and let it outlive the
	// grace, then make it half-open: only then is the loss a redial, not a bad
	// first connect.
	g.waitFor(t, "the first pong exchange", func() bool {
		pings, pongs, _ := g.counts()
		return pings >= 2 && pongs >= pings
	})
	time.Sleep(defaultStartupGrace + 40*time.Millisecond)
	g.setMode("silent")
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
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- connector.run(ctx) }()
	g.waitFor(t, "the first connection", func() bool { _, pongs, _ := g.counts(); return pongs >= 1 })
	// From now on the gateway refuses every new socket.
	g.setMode("refuse")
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

// TestSDKGatewaySlamDoesNotResetBudget is the N113-1 acceptance probe: a gateway
// that completes the handshake and closes at once must not be able to reset the
// redial budget. With budget=N the connector redials at most N times, then
// Done closes and run returns the terminal error.
func TestSDKGatewaySlamDoesNotResetBudget(t *testing.T) {
	oldGrace, oldInterval, oldBudget, oldJitter := defaultStartupGrace, infoflowReconnectInterval, maxReconnectAttempts, reconnectJitter
	oldPing, oldWindow := defaultPingInterval, defaultReadDeadline
	defer func() {
		defaultStartupGrace, infoflowReconnectInterval, maxReconnectAttempts, reconnectJitter = oldGrace, oldInterval, oldBudget, oldJitter
		defaultPingInterval, defaultReadDeadline = oldPing, oldWindow
	}()
	defaultPingInterval, defaultReadDeadline = 20*time.Millisecond, 100*time.Millisecond
	defaultStartupGrace, infoflowReconnectInterval = 40*time.Millisecond, 2*time.Millisecond
	maxReconnectAttempts = 3
	reconnectJitter = func(time.Duration) time.Duration { return 0 }

	g := newFakeGateway(t)
	var logs syncBuffer
	connector := g.connectorWithPing(t, logTo(&logs), time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	var session *ackSession
	var mu sync.Mutex
	{ // capture the session so the test can watch Done()
		inner := connector.session
		connector.session = func(ctx context.Context) (infoflowSession, error) {
			opened, err := inner(ctx)
			if s, ok := opened.(*ackSession); ok {
				mu.Lock()
				session = s
				mu.Unlock()
			}
			return opened, err
		}
	}
	go func() { done <- connector.run(ctx) }()
	// Wait for a real round trip, so the first socket is demonstrably live
	// (the fixture drops a socket as soon as it sees a ping in slam mode).
	g.waitFor(t, "the first connection", func() bool { pings, pongs, _ := g.counts(); return pings >= 1 && pongs >= 1 })
	g.waitFor(t, "the adapter's pongs", func() bool { _, pongs, _ := g.counts(); return pongs >= 2 })
	// Let the first socket outlive the grace, then the endpoint starts shedding
	// every socket right after the handshake: no redial can count as a
	// recovery, so the budget must bound how many of them it gets to see.
	time.Sleep(defaultStartupGrace + 40*time.Millisecond)
	g.setMode("slam")

	var err error
	select {
	case err = <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("run never returned on a slam endpoint (upgrades so far: %d) logs=%s", func() int { _, _, u := g.counts(); return u }(), logs.String())
	}
	if !errors.Is(err, errReconnectExhausted) {
		t.Fatalf("err = %v, want errReconnectExhausted", err)
	}
	if _, _, upgrades := g.counts(); upgrades > maxReconnectAttempts+1 {
		t.Fatalf("gateway saw %d upgrades, want at most %d (initial + budget)", upgrades, maxReconnectAttempts+1)
	}
	mu.Lock()
	captured := session
	mu.Unlock()
	if captured == nil {
		t.Fatal("session was not captured")
	}
	select {
	case <-captured.Done():
	default:
		t.Fatal("Done() is still open after the terminal error")
	}
	if captured.State() != websocket.StateDisconnected {
		t.Fatalf("state = %v, want Disconnected", captured.State())
	}
	if !strings.Contains(logs.String(), "reconnect budget spent") {
		t.Fatalf("budget exhaustion not logged: %s", logs.String())
	}
	// The regression this pins: a handshake must never be reported as success.
	if strings.Contains(logs.String(), "held the startup grace") {
		t.Fatalf("a socket that died inside the grace was counted as a recovery: %s", logs.String())
	}
}

// TestSDKGatewayRearmAfterStableRecovery is the other side: once a redialled
// socket survives startupGrace the budget is reset, so an unrelated later
// outage gets a full budget again.
func TestSDKGatewayRearmAfterStableRecovery(t *testing.T) {
	oldGrace, oldInterval, oldBudget, oldJitter := defaultStartupGrace, infoflowReconnectInterval, maxReconnectAttempts, reconnectJitter
	oldPing, oldWindow := defaultPingInterval, defaultReadDeadline
	defer func() {
		defaultStartupGrace, infoflowReconnectInterval, maxReconnectAttempts, reconnectJitter = oldGrace, oldInterval, oldBudget, oldJitter
		defaultPingInterval, defaultReadDeadline = oldPing, oldWindow
	}()
	defaultPingInterval, defaultReadDeadline = 20*time.Millisecond, 150*time.Millisecond
	defaultStartupGrace, infoflowReconnectInterval = 60*time.Millisecond, 2*time.Millisecond
	maxReconnectAttempts = 1
	reconnectJitter = func(time.Duration) time.Duration { return 0 }

	g := newFakeGateway(t)
	var logs syncBuffer
	connector := g.connector(t, logTo(&logs))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- connector.run(ctx) }()
	g.waitFor(t, "the first connection", func() bool { pings, pongs, _ := g.counts(); return pings >= 2 && pongs >= pings })
	// The first socket outlives its grace, then a loss starts a redial whose
	// socket must hold the grace: a recovery refunds the attempt instead of
	// the budget ending the session.
	time.Sleep(defaultStartupGrace + 40*time.Millisecond)
	g.setMode("silent")
	g.waitFor(t, "the stable recovery", func() bool {
		return strings.Contains(logs.String(), "held the startup grace")
	})
	if strings.Contains(logs.String(), "reconnect budget spent") {
		t.Fatalf("budget spent on a stable recovery: %s", logs.String())
	}
	select {
	case err := <-done:
		t.Fatalf("run returned %v; the session recovered and should still be running", err)
	default:
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run after cancellation = %v, want nil", err)
	}
}

// TestSDKGatewayLossRightAfterDialKeepsTheOwner is the W1 regression probe
// (N113): a socket that dies in the gap between "dial returned" and "the owner
// observed it" must never leave the session parked in Reconnecting with nobody
// driving it. The gateway slams every socket right after the handshake, so each
// round crosses that gap; the session must still converge on the terminal
// state instead of sitting in Reconnecting forever.
func TestSDKGatewayLossRightAfterDialKeepsTheOwner(t *testing.T) {
	oldGrace, oldInterval, oldBudget, oldJitter := defaultStartupGrace, infoflowReconnectInterval, maxReconnectAttempts, reconnectJitter
	oldPing, oldWindow := defaultPingInterval, defaultReadDeadline
	defer func() {
		defaultStartupGrace, infoflowReconnectInterval, maxReconnectAttempts, reconnectJitter = oldGrace, oldInterval, oldBudget, oldJitter
		defaultPingInterval, defaultReadDeadline = oldPing, oldWindow
	}()
	defaultPingInterval, defaultReadDeadline = 20*time.Millisecond, 100*time.Millisecond
	defaultStartupGrace, infoflowReconnectInterval = 60*time.Millisecond, 2*time.Millisecond
	maxReconnectAttempts = 1
	reconnectJitter = func(time.Duration) time.Duration { return 0 }

	for round := 0; round < 50; round++ {
		g := newFakeGateway(t)
		connector := g.connectorWithPing(t, discardLogger(), time.Millisecond)
		var session *ackSession
		inner := connector.session
		connector.session = func(ctx context.Context) (infoflowSession, error) {
			opened, err := inner(ctx)
			session, _ = opened.(*ackSession)
			return opened, err
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- connector.run(ctx) }()
		g.waitFor(t, "the first connection", func() bool { pings, pongs, _ := g.counts(); return pings >= 1 && pongs >= pings })
		g.setMode("slam")
		select {
		case err := <-done:
			if err == nil {
				cancel()
				t.Fatalf("round %d: run returned nil, want the terminal cause", round)
			}
		case <-time.After(10 * time.Second):
			state := websocket.StateConnected
			if session != nil {
				state = session.State()
			}
			cancel()
			t.Fatalf("round %d: session stuck after repeated losses (state=%v): nobody drives it", round, state)
		}
		if session == nil {
			cancel()
			t.Fatalf("round %d: session was not captured", round)
		}
		select {
		case <-session.Done():
		default:
			cancel()
			t.Fatalf("round %d: run returned but Done is still open", round)
		}
		if session.State() != websocket.StateDisconnected {
			cancel()
			t.Fatalf("round %d: terminal state = %v, want Disconnected", round, session.State())
		}
		cancel()
	}
}
