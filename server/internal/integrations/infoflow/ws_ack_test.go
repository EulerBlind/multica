package infoflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk/bot/websocket"
)

// fakeTransport records writes so a test can assert which frames went out,
// and lets a test push inbound frames or a socket loss.
type fakeTransport struct {
	mu       sync.Mutex
	writes   [][]byte
	closed   bool
	writeErr error
	callback websocket.TransportCallbacks
}

func (f *fakeTransport) Write(_ context.Context, payload []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writeErr != nil {
		return f.writeErr
	}
	f.writes = append(f.writes, append([]byte(nil), payload...))
	return nil
}

func (f *fakeTransport) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeTransport) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakeTransport) setCallback(cb websocket.TransportCallbacks) {
	f.mu.Lock()
	f.callback = cb
	f.mu.Unlock()
}

// callbackOf returns the currently registered callbacks.
func (f *fakeTransport) callbackOf() websocket.TransportCallbacks {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.callback
}

// push delivers one inbound frame, like the real read loop.
func (f *fakeTransport) push(wire []byte) {
	f.mu.Lock()
	cb := f.callback.OnMessage
	f.mu.Unlock()
	if cb != nil {
		cb(wire)
	}
}

// lose reports a socket close, like the real read loop after an error.
func (f *fakeTransport) lose() {
	f.mu.Lock()
	cb := f.callback.OnClose
	f.mu.Unlock()
	if cb != nil {
		cb()
	}
}

// framesOfType decodes the written frames of one header type.
func (f *fakeTransport) framesOfType(t *testing.T, kind string) []*websocket.Frame {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var frames []*websocket.Frame
	for _, wire := range f.writes {
		frame, err := websocket.DecodeFrame(wire)
		if err != nil {
			t.Fatalf("decode written frame: %v", err)
		}
		if headerValue(frame.GetHeaders(), "type") == kind {
			frames = append(frames, frame)
		}
	}
	return frames
}

func (f *fakeTransport) ackSeqIDs(t *testing.T) []float64 {
	t.Helper()
	var seqs []float64
	for _, frame := range f.framesOfType(t, "event_ack") {
		var payload struct {
			AckSeqID float64 `json:"ackSeqId"`
		}
		if err := json.Unmarshal(frame.GetPayload(), &payload); err != nil {
			t.Fatalf("decode ack payload: %v", err)
		}
		seqs = append(seqs, payload.AckSeqID)
	}
	return seqs
}

type fakeAllocator struct {
	mu     sync.Mutex
	calls  int
	config websocket.ServerConfig
	err    error
}

func (a *fakeAllocator) Allocate(context.Context) (websocket.Endpoint, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	if a.err != nil {
		return websocket.Endpoint{}, a.err
	}
	return websocket.Endpoint{URL: "wss://probe.invalid/ws?connection_id=x", Config: a.config}, nil
}

func (a *fakeAllocator) attempts() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

// fakeDialer is a websocket.Dialer factory that hands out the given transports
// in order (the last one repeats) and registers the callbacks like the real one.
func fakeDialer(transports ...*fakeTransport) func(*http.Client) websocket.Dialer {
	var mu sync.Mutex
	next := 0
	return func(*http.Client) websocket.Dialer {
		return websocket.DialerFunc(func(_ context.Context, _ string, _ websocket.DialOptions, cb websocket.TransportCallbacks) (websocket.Transport, error) {
			mu.Lock()
			index := next
			next++
			mu.Unlock()
			if index >= len(transports) {
				index = len(transports) - 1
			}
			transports[index].setCallback(cb)
			return transports[index], nil
		})
	}
}

// syncBuffer is a mutex-guarded log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// logTo builds a logger writing into buf.
func logTo(buf *syncBuffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, nil))
}

// discardLogger is a logger whose output no test reads.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newTestSession builds an ackSession over fake transports with a silent logger.
func newTestSession(t *testing.T, allocator endpointAllocator, handle func(context.Context, []byte) error, transports ...*fakeTransport) *ackSession {
	t.Helper()
	session := newAckSession(allocator, nil, handle)
	session.logger = discardLogger()
	session.dialer = fakeDialer(transports...)
	t.Cleanup(func() { _ = session.Disconnect(context.Background()) })
	return session
}

// waitState blocks until the session reaches want (or the deadline passes).
func waitState(t *testing.T, session *ackSession, want websocket.State) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for session.State() != want {
		if time.Now().After(deadline) {
			t.Fatalf("state = %v, want %v", session.State(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func eventFrame(t *testing.T, seq uint64, payload string) []byte {
	t.Helper()
	wire, err := websocket.EncodeFrame(&websocket.Frame{
		SeqId: seq, LogId: "log", Method: int32(websocket.MethodData),
		Headers: []*websocket.Header{{Key: "type", Value: "event"}},
		Payload: []byte(payload),
	})
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

func controlFrame(t *testing.T, seq uint64, kind string) []byte {
	t.Helper()
	wire, err := websocket.EncodeFrame(&websocket.Frame{
		SeqId: seq, Method: int32(websocket.MethodControl),
		Headers: []*websocket.Header{{Key: "type", Value: kind}},
		Payload: []byte("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

// TestAckSessionAcksAfterSuccessfulHandling is the B2 guard: a delivered event
// is acked exactly once, with the frame's seqId, AFTER the handler returned.
func TestAckSessionAcksAfterSuccessfulHandling(t *testing.T) {
	transport := &fakeTransport{}
	handled := 0
	session := newTestSession(t, &fakeAllocator{}, func(context.Context, []byte) error {
		handled++
		if seqs := transport.ackSeqIDs(t); len(seqs) != 0 {
			t.Fatalf("ack written before the handler returned: %v", seqs)
		}
		return nil
	}, transport)
	if err := session.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	transport.push(eventFrame(t, 42, `{"a":1}`))
	if handled != 1 {
		t.Fatalf("handled = %d, want 1", handled)
	}
	if seqs := transport.ackSeqIDs(t); len(seqs) != 1 || seqs[0] != 42 {
		t.Fatalf("acks = %v, want one event_ack for seq 42", seqs)
	}
}

// TestAckSessionLeavesFailedFrameUnacked is the B2 guard on the failure path: a
// handler error must produce NO event_ack, so the platform redelivers.
func TestAckSessionLeavesFailedFrameUnacked(t *testing.T) {
	transport := &fakeTransport{}
	calls := 0
	session := newTestSession(t, &fakeAllocator{}, func(context.Context, []byte) error {
		calls++
		return errors.New("db unavailable")
	}, transport)
	if err := session.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	transport.push(eventFrame(t, 7, `{"a":2}`))
	if calls != 1 {
		t.Fatalf("handler calls = %d, want 1", calls)
	}
	if seqs := transport.ackSeqIDs(t); len(seqs) != 0 {
		t.Fatalf("a failed frame must not be acked, got %v", seqs)
	}
}

// TestAckSessionSecondAttemptAcked pins redelivery: the platform's retry of the
// same frame is acked once handling succeeds.
func TestAckSessionSecondAttemptAcked(t *testing.T) {
	transport := &fakeTransport{}
	attempts := 0
	session := newTestSession(t, &fakeAllocator{}, func(context.Context, []byte) error {
		attempts++
		if attempts == 1 {
			return errors.New("transient")
		}
		return nil
	}, transport)
	if err := session.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	wire := eventFrame(t, 9, `{"a":3}`)
	transport.push(wire)
	transport.push(wire)
	if seqs := transport.ackSeqIDs(t); len(seqs) != 1 || seqs[0] != 9 {
		t.Fatalf("acks = %v, want exactly one ack for the retried frame", seqs)
	}
}

// TestConnectorLeavesFailedFrameUnacked is the B2 guard on the production
// wiring (openAckSession → handleFrame → ack): when the inbound handler fails,
// the frame is never acked; the platform's redelivery is acked once handling
// succeeds.
func TestConnectorLeavesFailedFrameUnacked(t *testing.T) {
	transport := &fakeTransport{}
	attempts := 0
	connector := &wsConnector{
		appKey:    "k",
		appSecret: "s",
		logger:    discardLogger(),
		onEvent: func(context.Context, []byte) error {
			attempts++
			if attempts == 1 {
				return errors.New("engine unavailable")
			}
			return nil
		},
	}
	opened, err := connector.openSession(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	session, ok := opened.(*ackSession)
	if !ok {
		t.Fatalf("openSession built %T, want the production ack session", opened)
	}
	session.allocator = &fakeAllocator{}
	session.dialer = fakeDialer(transport)
	if err := session.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Disconnect(context.Background()) })
	wire := eventFrame(t, 11, `{"a":4}`)
	transport.push(wire)
	if seqs := transport.ackSeqIDs(t); len(seqs) != 0 {
		t.Fatalf("a failed frame must not be acked, got %v", seqs)
	}
	transport.push(wire)
	if seqs := transport.ackSeqIDs(t); len(seqs) != 1 || seqs[0] != 11 {
		t.Fatalf("acks = %v, want exactly one ack for seq 11 after the retry", seqs)
	}
	if attempts != 2 {
		t.Fatalf("delivery attempts = %d, want 2", attempts)
	}
}

// TestAckSessionAnswersPingWithPong is the W2/keepalive guard: a control ping
// gets a pong with the same seq and NO event_ack; responses get nothing.
func TestAckSessionAnswersPingWithPong(t *testing.T) {
	transport := &fakeTransport{}
	handled := 0
	session := newTestSession(t, &fakeAllocator{}, func(context.Context, []byte) error {
		handled++
		return nil
	}, transport)
	if err := session.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	transport.push(controlFrame(t, 77, "ping"))
	pongs := transport.framesOfType(t, "pong")
	if len(pongs) != 1 || pongs[0].GetSeqId() != 77 {
		t.Fatalf("pongs = %v, want one pong for seq 77", pongs)
	}
	if seqs := transport.ackSeqIDs(t); len(seqs) != 0 {
		t.Fatalf("a control ping must not be event-acked, got %v", seqs)
	}
	response, err := websocket.EncodeFrame(&websocket.Frame{
		SeqId: 5, Method: int32(websocket.MethodResponse),
		Headers: []*websocket.Header{{Key: "type", Value: "response"}}, Payload: []byte("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	transport.push(response)
	if seqs := transport.ackSeqIDs(t); len(seqs) != 0 {
		t.Fatalf("a response frame must not be acked, got %v", seqs)
	}
	if handled != 0 {
		t.Fatalf("control/response frames reached the adapter %d times", handled)
	}
}

// TestAckSessionSendsPingOnInterval pins the upstream keepalive: with a 5ms
// ping interval the session writes pings on its own.
func TestAckSessionSendsPingOnInterval(t *testing.T) {
	old := defaultPingInterval
	defaultPingInterval = 5 * time.Millisecond
	defer func() { defaultPingInterval = old }()
	transport := &fakeTransport{}
	session := newTestSession(t, &fakeAllocator{}, func(context.Context, []byte) error { return nil }, transport)
	if err := session.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(transport.framesOfType(t, "ping")) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("pings written = %d, want the adapter to ping on its interval", len(transport.framesOfType(t, "ping")))
		}
		time.Sleep(time.Millisecond)
	}
}

// TestAckSessionUsesPlatformPingInterval proves client_config.ping_interval
// wins over the adapter default.
func TestAckSessionUsesPlatformPingInterval(t *testing.T) {
	old := defaultPingInterval
	defaultPingInterval = time.Hour
	defer func() { defaultPingInterval = old }()
	ping := 5 * time.Millisecond
	transport := &fakeTransport{}
	allocator := &fakeAllocator{config: websocket.ServerConfig{PingInterval: &ping}}
	session := newTestSession(t, allocator, func(context.Context, []byte) error { return nil }, transport)
	if err := session.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(transport.framesOfType(t, "ping")) < 1 {
		if time.Now().After(deadline) {
			t.Fatal("platform ping_interval was ignored: no ping written")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestAckSessionWatchdogKillsHalfOpenSocket is the B1 guard: a socket that
// stops delivering frames (no OnClose ever fires, like NAT/LB silent drops) is
// closed by the watchdog within the read window; the state leaves Connected and
// a fresh socket replaces it, so inbound flow resumes without a restart.
func TestAckSessionWatchdogKillsHalfOpenSocket(t *testing.T) {
	oldPing, oldWindow := defaultPingInterval, defaultReadDeadline
	defaultPingInterval = 5 * time.Millisecond
	defaultReadDeadline = 40 * time.Millisecond
	defer func() { defaultPingInterval, defaultReadDeadline = oldPing, oldWindow }()

	dead, fresh := &fakeTransport{}, &fakeTransport{}
	session := newTestSession(t, &fakeAllocator{}, func(context.Context, []byte) error { return nil }, dead, fresh)
	if err := session.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	// Nothing is ever delivered on the first socket: only the watchdog can
	// notice. Poll short values so the reconnect delay is small.
	oldInterval, oldJitter := infoflowReconnectInterval, reconnectJitter
	infoflowReconnectInterval, reconnectJitter = time.Millisecond, func(time.Duration) time.Duration { return 0 }
	defer func() { infoflowReconnectInterval, reconnectJitter = oldInterval, oldJitter }()

	deadline := time.Now().Add(5 * time.Second)
	for !dead.isClosed() {
		if time.Now().After(deadline) {
			t.Fatal("half-open socket was never closed by the watchdog")
		}
		time.Sleep(time.Millisecond)
	}
	waitState(t, session, websocket.StateConnected)
	session.mu.Lock()
	live := session.transport
	session.mu.Unlock()
	if live != fresh {
		t.Fatalf("transport = %v, want the replacement socket", live)
	}
}

// TestConnectorRunReturnsAfterTerminalSession is the B1/B2 Supervisor contract:
// when the watchdog kills a socket and the redials all fail, run returns an
// error naming the cause instead of staying blocked.
func TestConnectorRunReturnsAfterTerminalSession(t *testing.T) {
	oldPing, oldWindow := defaultPingInterval, defaultReadDeadline
	oldInterval, oldBudget, oldJitter := infoflowReconnectInterval, maxReconnectAttempts, reconnectJitter
	restore := func() {
		defaultPingInterval, defaultReadDeadline = oldPing, oldWindow
		infoflowReconnectInterval, maxReconnectAttempts, reconnectJitter = oldInterval, oldBudget, oldJitter
	}
	defer restore()
	defaultPingInterval, defaultReadDeadline = 5*time.Millisecond, 40*time.Millisecond
	infoflowReconnectInterval, maxReconnectAttempts = time.Millisecond, 2
	reconnectJitter = func(time.Duration) time.Duration { return 0 }

	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	first := &fakeTransport{}
	var mu sync.Mutex
	dials := 0
	connector := &wsConnector{
		appKey:    "k",
		appSecret: "s",
		logger:    logger,
		onEvent:   func(context.Context, []byte) error { return nil },
	}
	connector.session = func(context.Context) (infoflowSession, error) {
		session := newAckSession(&fakeAllocator{}, nil, connector.handleFrame)
		session.logger = logger
		session.dialer = func(*http.Client) websocket.Dialer {
			return websocket.DialerFunc(func(_ context.Context, _ string, _ websocket.DialOptions, cb websocket.TransportCallbacks) (websocket.Transport, error) {
				mu.Lock()
				dials++
				index := dials
				mu.Unlock()
				if index > 1 {
					return nil, errors.New("dial refused")
				}
				first.setCallback(cb)
				return first, nil
			})
		}
		return session, nil
	}
	done := make(chan error, 1)
	go func() { done <- connector.run(context.Background()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("run returned nil for a dead connection; the Supervisor would not rebuild with an error")
		}
		if !strings.Contains(err.Error(), "reconnect attempts exhausted") {
			t.Fatalf("err = %v, want the exhausted-budget cause", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run never returned; the Supervisor never learns the connection is gone")
	}
	if !first.isClosed() {
		t.Fatal("watchdog must close the dead transport")
	}
	if n := strings.Count(logs.String(), "silent past read deadline"); n != 1 {
		t.Fatalf("watchdog event not logged exactly once: %s", logs.String())
	}
	if n := strings.Count(logs.String(), "reconnect attempt failed"); n != 2 {
		t.Fatalf("each failed redial must be logged (got %d): %s", n, logs.String())
	}
	if n := strings.Count(logs.String(), "reconnect budget spent"); n != 1 {
		t.Fatalf("budget exhaustion not logged once: %s", logs.String())
	}
}

// TestAckSessionWatchdogLeavesOnInboundFrames proves the watchdog only fires on
// silence: a socket that keeps delivering frames survives past the window.
func TestAckSessionWatchdogLeavesOnInboundFrames(t *testing.T) {
	oldPing, oldWindow := defaultPingInterval, defaultReadDeadline
	defaultPingInterval = 5 * time.Millisecond
	defaultReadDeadline = 60 * time.Millisecond
	defer func() { defaultPingInterval, defaultReadDeadline = oldPing, oldWindow }()

	transport := &fakeTransport{}
	session := newTestSession(t, &fakeAllocator{}, func(context.Context, []byte) error { return nil }, transport)
	if err := session.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	stop := time.Now().Add(250 * time.Millisecond)
	seq := uint64(100)
	for time.Now().Before(stop) {
		transport.push(controlFrame(t, seq, "pong"))
		seq++
		time.Sleep(5 * time.Millisecond)
	}
	if transport.isClosed() || session.State() != websocket.StateConnected {
		t.Fatalf("a socket delivering frames was closed: state=%v closed=%v", session.State(), transport.isClosed())
	}
}

// TestAckSessionBackoffGrowsAndIsBounded pins the backoff shape: every attempt
// waits a bit longer, and the platform's reconnect_interval overrides the base.
func TestAckSessionBackoffGrowsAndIsBounded(t *testing.T) {
	oldInterval, oldJitter := infoflowReconnectInterval, reconnectJitter
	infoflowReconnectInterval = 100 * time.Millisecond
	reconnectJitter = func(time.Duration) time.Duration { return 0 }
	defer func() { infoflowReconnectInterval, reconnectJitter = oldInterval, oldJitter }()

	session := newAckSession(&fakeAllocator{}, nil, func(context.Context, []byte) error { return nil })
	session.logger = discardLogger()
	var previous time.Duration
	for attempt := 1; attempt <= 5; attempt++ {
		delay := session.reconnectDelayLocked(attempt)
		if delay <= previous {
			t.Fatalf("attempt %d delay %v did not grow past %v", attempt, delay, previous)
		}
		previous = delay
	}
	platform := 7 * time.Millisecond
	session.reconnectOverride = &platform
	if got := session.reconnectDelayLocked(1); got != platform {
		t.Fatalf("attempt 1 delay = %v, want the platform reconnect_interval %v", got, platform)
	}
	session.reconnectNonce = 3 * time.Millisecond
	reconnectJitter = func(nonce time.Duration) time.Duration {
		if nonce != 3*time.Millisecond {
			t.Fatalf("jitter window = %v, want the platform reconnect_nonce", nonce)
		}
		return nonce / 2
	}
	if got := session.reconnectDelayLocked(1); got != platform+time.Millisecond+500*time.Microsecond {
		t.Fatalf("delay with jitter = %v", got)
	}
}

// TestUserSendResolvesMessageIDInEveryShape is the W6 guard: the single-chat
// route reads the id the same way the group route does (nested, messageid or
// msgkey), instead of only msgkey.
func TestUserSendResolvesMessageIDInEveryShape(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"nested messageid": {`{"code":"ok","data":{"data":{"messageid":"9001"}}}`, "9001"},
		"flat messageid":   {`{"code":"ok","data":{"messageid":9002}}`, "9002"},
		"flat msgkey":      {`{"code":"ok","data":{"msgkey":"mk-3"}}`, "mk-3"},
		"no id":            {`{"code":"ok","data":{}}`, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/auth/app_access_token" {
					_, _ = w.Write([]byte(`{"code":"ok","data":{"errcode":0,"app_access_token":"tok","expire":7200}}`))
					return
				}
				if r.URL.Path != pathSendSingle {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			client := NewClient(srv.Client(), srv.URL)
			id, err := client.SendUserMessage(context.Background(), "key", "secret", infosdkUserSend{ToUser: "u1", AgentID: "8682", Text: "hi"})
			if err != nil {
				t.Fatalf("send: %v", err)
			}
			if id != tc.want {
				t.Fatalf("id = %q, want %q", id, tc.want)
			}
		})
	}
}

// TestConnectorFramePolicy pins the pre-SDK frame policy end to end through the
// production connector: control ping -> pong only, response frames -> nothing,
// a DATA frame with an unexpected type tag or bad JSON is delivered to the
// adapter (so it logs a drop reason) and acked, a normal event is handled then
// acked.
func TestConnectorFramePolicy(t *testing.T) {
	transport := &fakeTransport{}
	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	var delivered atomic.Int32
	connector := &wsConnector{
		appKey:    "k",
		appSecret: "s",
		logger:    logger,
		onEvent: func(_ context.Context, payload []byte) error {
			delivered.Add(1)
			if len(payload) == 0 {
				t.Fatal("adapter got an empty payload")
			}
			return nil
		},
	}
	var session atomic.Pointer[ackSession]
	connector.session = func(context.Context) (infoflowSession, error) {
		created := newAckSession(&fakeAllocator{}, nil, connector.handleFrame)
		created.logger = logger
		created.dialer = fakeDialer(transport)
		session.Store(created)
		return created, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- connector.run(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if opened := session.Load(); opened != nil && opened.State() == websocket.StateConnected {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("session never connected")
		}
		time.Sleep(time.Millisecond)
	}
	transport.push(controlFrame(t, 31, "ping"))
	transport.push(eventFrame(t, 32, `{"a":6}`))
	transport.push(eventFrame(t, 33, `{`))
	response, err := websocket.EncodeFrame(&websocket.Frame{
		SeqId: 34, Method: int32(websocket.MethodResponse),
		Headers: []*websocket.Header{{Key: "type", Value: "response"}}, Payload: []byte("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	transport.push(response)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
	if pongs := transport.framesOfType(t, "pong"); len(pongs) != 1 || pongs[0].GetSeqId() != 31 {
		t.Fatalf("pongs = %v, want one for seq 31", pongs)
	}
	if seqs := transport.ackSeqIDs(t); len(seqs) != 2 || seqs[0] != 32 || seqs[1] != 33 {
		t.Fatalf("acks = %v, want the event and the bad-JSON DATA frame", seqs)
	}
	if got := delivered.Load(); got != 1 {
		t.Fatalf("adapter deliveries = %d, want only the readable event", got)
	}
	if !strings.Contains(logs.String(), "dropped non-payload frame") {
		t.Fatalf("bad-JSON DATA frame was dropped without a log: %s", logs.String())
	}
}

// TestConnectorPassesUnexpectedTypeTagToAdapter is the W1 guard: a DATA frame
// whose type tag is not "event" still reaches the adapter, so the normaliser
// records why it was dropped instead of it being silently acked.
func TestConnectorPassesUnexpectedTypeTagToAdapter(t *testing.T) {
	transport := &fakeTransport{}
	var got [][]byte
	connector := &wsConnector{
		appKey:    "k",
		appSecret: "s",
		logger:    discardLogger(),
		onEvent: func(_ context.Context, payload []byte) error {
			got = append(got, append([]byte(nil), payload...))
			return nil
		},
	}
	opened, err := connector.openSession(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	session, ok := opened.(*ackSession)
	if !ok {
		t.Fatalf("openSession built %T", opened)
	}
	session.allocator = &fakeAllocator{}
	session.dialer = fakeDialer(transport)
	if err := session.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Disconnect(context.Background()) })
	wire, err := websocket.EncodeFrame(&websocket.Frame{
		SeqId: 41, Method: int32(websocket.MethodData),
		Headers: []*websocket.Header{{Key: "type", Value: "message"}},
		Payload: []byte(`{"Content":"hi"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	transport.push(wire)
	if len(got) != 1 || string(got[0]) != `{"Content":"hi"}` {
		t.Fatalf("adapter deliveries = %q, want the frame payload", got)
	}
	if seqs := transport.ackSeqIDs(t); len(seqs) != 1 || seqs[0] != 41 {
		t.Fatalf("acks = %v, want the handled frame acked", seqs)
	}
}
