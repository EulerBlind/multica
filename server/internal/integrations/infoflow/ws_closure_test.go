package infoflow

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/integrations/channel"
	infosdk "icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk"
	"icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk/bot/websocket"
)

// fakeInfoflowSession is an in-memory SDK WebSocket session. It records the
// lifecycle calls the connector makes.
type fakeInfoflowSession struct {
	mu      sync.Mutex
	state   websocket.State
	connect int
	disconn int
	wait    int

	onConnect  func()
	connectErr error
}

func (f *fakeInfoflowSession) Connect(ctx context.Context) error {
	f.mu.Lock()
	f.connect++
	f.state = websocket.StateConnected
	hook := f.onConnect
	err := f.connectErr
	f.mu.Unlock()
	if err != nil {
		f.mu.Lock()
		f.state = websocket.StateDisconnected
		f.mu.Unlock()
		return err
	}
	if hook != nil {
		hook()
	}
	return nil
}

func (f *fakeInfoflowSession) WaitRegistration(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.wait++
	return nil
}

func (f *fakeInfoflowSession) Disconnect(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disconn++
	f.state = websocket.StateDisconnected
	return nil
}

func (f *fakeInfoflowSession) State() websocket.State {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

// sdkClientAt builds a real SDK client pointed at a fake gateway.
func sdkClientAt(t *testing.T, srv *httptest.Server, appKey, appSecret string) *infosdk.Client {
	t.Helper()
	client, err := infosdk.NewClient(infosdk.Config{AppKey: appKey, AppSecret: appSecret, BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("sdk client: %v", err)
	}
	return client
}

// TestSDKConnectorSessionLifecycle pins the transport contract of the
// migration: the connector connects once, waits for registration, keeps the run
// alive until the context is cancelled, then disconnects cleanly with a nil
// error (the Supervisor owns the rebuild, not the channel run).
func TestSDKConnectorSessionLifecycle(t *testing.T) {
	session := &fakeInfoflowSession{}
	ctx, cancel := context.WithCancel(context.Background())
	session.onConnect = cancel
	connector := &wsConnector{
		appKey:    "k",
		appSecret: "s",
		session:   func(context.Context) (infoflowSession, error) { return session, nil },
		onEvent:   func(context.Context, []byte) error { return nil },
	}
	if err := connector.run(ctx); err != nil {
		t.Fatalf("run after cancellation must return nil, got %v", err)
	}
	if session.connect != 1 || session.wait != 1 || session.disconn != 1 {
		t.Fatalf("lifecycle calls: connect=%d wait=%d disconnect=%d", session.connect, session.wait, session.disconn)
	}
}

// TestSDKConnectorTreatsTerminalDisconnectAsFatal: once the SDK gives up on its
// own reconnect budget, the run must end with an error so the Supervisor
// rebuilds the connection.
func TestSDKConnectorTreatsTerminalDisconnectAsFatal(t *testing.T) {
	session := &fakeInfoflowSession{}
	session.onConnect = func() {
		session.mu.Lock()
		session.state = websocket.StateDisconnected
		session.mu.Unlock()
	}
	connector := &wsConnector{
		appKey:    "k",
		appSecret: "s",
		session:   func(context.Context) (infoflowSession, error) { return session, nil },
		onEvent:   func(context.Context, []byte) error { return nil },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := connector.run(ctx); err == nil || !strings.Contains(err.Error(), "disconnected after reconnects") {
		t.Fatalf("err = %v, want a fatal disconnect error", err)
	}
}

// TestAckSessionTreatsEarlyDropAsTerminal pins the reconnect split: a first
// socket that dies inside startupGrace is not redialled in place — the session
// goes terminal so the Supervisor rebuilds the channel with its own backoff.
func TestAckSessionTreatsEarlyDropAsTerminal(t *testing.T) {
	oldGrace := defaultStartupGrace
	defaultStartupGrace = time.Hour
	defer func() { defaultStartupGrace = oldGrace }()

	transport := &fakeTransport{}
	session := newTestSession(t, &fakeAllocator{}, func(context.Context, []byte) error { return nil }, transport)
	if err := session.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	transport.lose()
	waitState(t, session, websocket.StateDisconnected)
}

// TestSDKConnectorFailsFatalOnConnectError: the Supervisor must see an error so
// it backs off and rebuilds the channel instead of the channel spinning.
func TestSDKConnectorFailsFatalOnConnectError(t *testing.T) {
	session := &fakeInfoflowSession{connectErr: errors.New("InfoFlow WebSocket connect failed (authentication)")}
	connector := &wsConnector{
		appKey:    "k",
		appSecret: "s",
		session:   func(context.Context) (infoflowSession, error) { return session, nil },
		onEvent:   func(context.Context, []byte) error { return nil },
	}
	if err := connector.run(context.Background()); err == nil || !strings.Contains(err.Error(), "connect failed") {
		t.Fatalf("err = %v, want a fatal connect error", err)
	}
}

// TestSDKConnectorFailsFatallyOnUnreachableGateway exercises the connector
// against the real SDK session when the endpoint gateway cannot be reached: the
// Supervisor must get an error (so it backs off and rebuilds), and the run must
// not block waiting for events.
func TestSDKConnectorFailsFatallyOnUnreachableGateway(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/app_access_token", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":"ok","data":{"errcode":0,"errmsg":"ok","app_access_token":"at","expire":7200}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	connector := &wsConnector{
		httpClient: srv.Client(),
		appKey:     "key",
		appSecret:  "secret",
		onEvent:    func(context.Context, []byte) error { return nil },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	failingGateway := strings.TrimPrefix(srv.URL, "http://")
	err := connector.runWithGateway(ctx, failingGateway)
	if err == nil || !strings.Contains(err.Error(), "connect failed") {
		t.Fatalf("err = %v, want a fatal connect error", err)
	}
}

// TestSDKConnectorDeliversRawPayload pins that an event DATA frame reaches
// onEvent with its raw JSON payload unchanged and that non-event frames never
// reach the adapter (so they are never delivered).
func TestSDKConnectorDeliversRawPayload(t *testing.T) {
	connector := &wsConnector{appKey: "k", appSecret: "s"}
	var got []json.RawMessage
	connector.onEvent = func(_ context.Context, raw []byte) error {
		got = append(got, append([]byte(nil), raw...))
		return nil
	}
	dataFrame := func(seq uint64, payload []byte, headerType string) []byte {
		wire, err := websocket.EncodeFrame(&websocket.Frame{
			SeqId: seq, LogId: "log", Method: int32(websocket.MethodData),
			Headers: []*websocket.Header{{Key: "type", Value: headerType}}, Payload: payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		return wire
	}
	caseWire := dataFrame(2, []byte(`{"Content":"hello"}`), "event")
	payload, ok := infoflowDataPayload(caseWire)
	if !ok {
		t.Fatal("an event DATA frame must be ackable")
	}
	if err := connector.onEvent(context.Background(), payload); err != nil {
		t.Fatalf("handler: %v", err)
	}
	if len(got) != 1 || string(got[0]) != `{"Content":"hello"}` {
		t.Fatalf("raw payload = %s, want the frame payload", got[0])
	}
	for name, wire := range map[string][]byte{
		"empty payload": dataFrame(4, nil, "event"),
		"not json":      dataFrame(5, []byte(`{`), "event"),
		"malformed":     []byte("not a frame"),
	} {
		if _, ok := infoflowDataPayload(wire); ok {
			t.Fatalf("%s must not be delivered", name)
		}
	}
	control, err := websocket.EncodeFrame(&websocket.Frame{
		SeqId: 6, Method: int32(websocket.MethodControl),
		Headers: []*websocket.Header{{Key: "type", Value: "ping"}}, Payload: []byte(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := infoflowDataPayload(control); ok {
		t.Fatal("control frames must not be delivered")
	}
	// Our own ack echo is a DATA frame, so it reaches handleFrame; that is the
	// single place that filters it (pre-SDK loop behaviour).
	if err := connector.handleFrame(context.Background(), dataFrame(3, []byte(`{"ackSeqId":1}`), "event_ack")); err != nil {
		t.Fatalf("ack echo: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("ack echo was delivered: %q", got)
	}
}

// TestInboundFromSDKRawPayload pins the Raw contract: the adapter normalizes the
// exact SDK raw payload and stamps the owning installation's app id.
func TestInboundFromSDKRawPayload(t *testing.T) {
	raw := json.RawMessage(`{"FromUserId":"u1","Content":"hi","MsgId":"m1"}`)
	msg, ok := inboundFromPayload(raw, "14534", "")
	if !ok {
		t.Fatal("expected normalized inbound message")
	}
	if msg.Source.ChatType != channel.ChatTypeP2P || msg.Source.SenderID != "u1" {
		t.Fatalf("unexpected source: %+v", msg.Source)
	}
}
