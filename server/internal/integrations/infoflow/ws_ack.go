package infoflow

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net/http"
	"sync"
	"time"

	"icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk/bot/websocket"
)

// Keepalive and reconnect policy, ported from the pre-SDK connector
// (584da84c7/ws.go): a ping every ping_interval (55s default), a read deadline
// refreshed by every inbound frame, and a pong answer to the gateway's ping. A
// half-open socket (NAT/LB silently dropping traffic) therefore trips the
// watchdog inside one read window, the session leaves Connected, and run
// returns so engine.Supervisor rebuilds the channel.
const (
	// infoflowPingInterval is the default upstream ping cadence; the platform's
	// client_config.ping_interval wins when the endpoint sends one.
	infoflowPingInterval = 55 * time.Second
	// infoflowReadDeadline is how long the socket may stay completely silent
	// (pongs included) before it is declared dead.
	infoflowReadDeadline = 90 * time.Second
	// infoflowWriteTimeout bounds one ping/pong/ack write.
	infoflowWriteTimeout = 10 * time.Second
	// infoflowMaxReconnectAttempts bounds in-session redials. With the 120s
	// default and doubling backoff (120+240+480+960+1920s, plus jitter) the
	// budget lasts ~62 minutes; after that the Supervisor owns the rebuild.
	infoflowMaxReconnectAttempts = 5
	// infoflowReconnectJitterRatio spreads reconnects when the platform sends
	// no reconnect_nonce, so installations that dropped together do not redial
	// in the same instant.
	infoflowReconnectJitterRatio = 0.2
	// infoflowStartupGrace is how long the FIRST socket must hold before a loss
	// is redialled in place. A first connection that dies inside the window is
	// terminal: the endpoint cannot sustain a connection, so the Supervisor
	// (with its own backoff and logs) takes over.
	infoflowStartupGrace = 60 * time.Second
)

// Tunables as vars so tests can shorten them.
var (
	infoflowReconnectInterval = 120 * time.Second
	defaultPingInterval       = infoflowPingInterval
	defaultReadDeadline       = infoflowReadDeadline
	defaultStartupGrace       = infoflowStartupGrace
	maxReconnectAttempts      = infoflowMaxReconnectAttempts
	// reconnectJitter returns a delay in [0, window]; window is the platform's
	// reconnect_nonce, else a fixed fraction of the base interval.
	reconnectJitter = func(nonce time.Duration) time.Duration {
		window := nonce
		if window <= 0 {
			window = time.Duration(float64(infoflowReconnectInterval) * infoflowReconnectJitterRatio)
		}
		if window <= 0 {
			return 0
		}
		return time.Duration(rand.Int63n(int64(window) + 1)) //nolint:gosec // jitter only
	}
)

// infoflowSessionOpenTimeout bounds Phase 1 + Phase 2 of one attempt so a hung
// dial cannot keep the run from observing cancellation.
const infoflowSessionOpenTimeout = 30 * time.Second

// errReconnectExhausted is returned by run when the in-session redial budget
// ran out; the Supervisor is expected to back off and rebuild.
var errReconnectExhausted = errors.New("infoflow: websocket reconnect attempts exhausted")

// endpointAllocator is the SDK Phase-1 seam: one single-use URL per attempt.
type endpointAllocator interface {
	Allocate(context.Context) (websocket.Endpoint, error)
}

// ackSession is the adapter's long-connection session built on the SDK's
// Phase-1 allocator, dialer and frame codec.
//
// The SDK's Session cannot be used: it writes event_ack as soon as a frame is
// queued, before the handler runs, and exposes no post-handler hook. Everything
// the Session used to provide is therefore owned here: keepalive (ping + read
// watchdog + pong), bounded in-session reconnect with jitter and logs, and the
// ACK point (ack only after handle returned nil).
//
// State machine, mutated only under mu:
//
//	Disconnected --Connect()--> Connecting --dial ok--> Connected
//	Connected --any loss--> Reconnecting (socket detached, loss signalled to the owner)
//	Reconnecting --first socket held < startupGrace--> Disconnected (terminal)
//	Reconnecting --attempt consumed--> dial, Connected is NOT success yet
//	Connected --held startupGrace without a loss--> attempts reset, owner parks
//	Connected --lost inside startupGrace--> one more attempt consumed
//	Reconnecting --attempts > budget--> Disconnected (terminal)
//	any --Disconnect()--> Disconnected (terminal)
//
// Every non-Connected state is visible through State(); run polls it and
// returns, so the Supervisor always learns the connection is gone.
type ackSession struct {
	allocator endpointAllocator
	dialer    func(*http.Client) websocket.Dialer
	http      *http.Client
	handle    func(ctx context.Context, wire []byte) error
	logger    *slog.Logger

	readWindowFor func(ping time.Duration) time.Duration
	writeTimeout  time.Duration

	mu        sync.Mutex
	transport websocket.Transport
	// terminalErr is why the session went terminal; run reads it after State()
	// turns Disconnected so the Supervisor sees the cause.
	terminalErr error
	generation  uint64
	linkedOnce  bool
	// held is how long the last socket that died had been up, and socketDied
	// marks a loss the owner has not judged yet. A failed dial does not touch
	// them, so the owner only ever judges real socket deaths.
	held       time.Duration
	socketDied bool
	// attempts counts consumed redial attempts: one is consumed whenever a
	// redial fails to dial or its socket dies inside startupGrace. Only a
	// redialled socket that then survives the whole grace resets it, so a
	// gateway that completes the handshake and drops at once cannot keep the
	// budget from being spent.
	attempts int
	// redialled is set once any redial succeeded, so a later loss (even a
	// short-lived one) is a recovery in progress, not a bad first connect.
	redialled bool
	window    time.Duration
	state     websocket.State
	// connectedAt is when the live socket was established; it measures the
	// hold that decides whether a redial counts as a recovery. lastInbound is
	// refreshed by every inbound frame and drives the read watchdog.
	connectedAt time.Time
	lastInbound time.Time
	// reconnectOverride / reconnectNonce / reconnectBudget come from the
	// endpoint's client_config (reconnect_interval / reconnect_nonce /
	// reconnect_count; the platform's values win when present).
	reconnectOverride *time.Duration
	reconnectNonce    time.Duration
	reconnectBudget   *int

	// ended is closed once the session goes terminal (any non-Connected state
	// after Connect returned nil); run waits on it instead of polling.
	ended   chan struct{}
	endOnce sync.Once

	// ownerRunning is true while the single reconnect owner goroutine runs. The
	// owner lives across repeated losses and only exits on Disconnect/terminal;
	// every loss is handed to it through lossCh, so a socket that dies in the
	// gap after the owner published Connected can never strand the session in
	// Reconnecting with nobody driving it.
	ownerRunning bool
	// lossCh carries one wake-up per loss (buffered, so lost never blocks).
	lossCh chan struct{}
	// teardown is closed once by terminate/Disconnect to cut a stability wait.
	teardown     chan struct{}
	teardownOnce sync.Once

	// stop ends the keepalive of the current socket; nil when idle.
	stop chan struct{}
	// cancelDial cancels a pending reconnect wait or in-flight dial.
	cancelDial context.CancelFunc
}

func newAckSession(allocator endpointAllocator, httpClient *http.Client, handle func(context.Context, []byte) error) *ackSession {
	return &ackSession{
		allocator: allocator,
		http:      httpClient,
		dialer:    websocket.NewCoderDialer,
		handle:    handle,
		logger:    slog.Default(),
		// Pre-SDK semantics: the read deadline is fixed and only a frame
		// restarts it, whatever cadence the platform sets for pings. The
		// window must outlast one ping interval, or a healthy idle socket
		// would be closed right before its ping.
		readWindowFor: func(ping time.Duration) time.Duration {
			if defaultReadDeadline > ping {
				return defaultReadDeadline
			}
			return ping + defaultReadDeadline
		},
		writeTimeout: infoflowWriteTimeout,
		state:        websocket.StateDisconnected,
		ended:        make(chan struct{}),
		teardown:     make(chan struct{}),
		lossCh:       make(chan struct{}, 1),
	}
}

// Connect performs Phase 1 + Phase 2 of the first attempt.
func (s *ackSession) Connect(ctx context.Context) error {
	s.mu.Lock()
	if s.state != websocket.StateDisconnected || s.linkedOnce {
		s.mu.Unlock()
		return errors.New("infoflow: websocket session already opened")
	}
	s.state = websocket.StateConnecting
	s.mu.Unlock()
	// Bound Phase 1 + Phase 2, but never beyond the caller's own deadline.
	dialCtx, cancel := context.WithTimeout(ctx, infoflowSessionOpenTimeout)
	defer cancel()
	if err := s.establish(dialCtx, true); err != nil {
		s.terminate(nil)
		return err
	}
	return nil
}

// establish allocates an endpoint, dials it, starts its keepalive and only then
// publishes Connected. Callbacks are wired before Dial returns, so no frame can
// race the state assignment.
func (s *ackSession) establish(ctx context.Context, first bool) error {
	endpoint, err := s.allocator.Allocate(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	generation := s.generation
	s.mu.Unlock()

	var once sync.Once
	onLoss := func() {
		once.Do(func() { s.lost(generation, first) })
	}
	callbacks := websocket.TransportCallbacks{
		OnMessage: func(wire []byte) { s.received(generation, wire) },
		OnClose:   onLoss,
		OnError:   onLoss,
	}
	transport, err := s.dialer(s.http).Dial(ctx, endpoint.URL, websocket.DialOptions{CompressionDisabled: true}, callbacks)
	if err != nil {
		return err
	}
	ping := defaultPingInterval
	if endpoint.Config.PingInterval != nil && *endpoint.Config.PingInterval > 0 {
		ping = *endpoint.Config.PingInterval
	}
	s.mu.Lock()
	s.transport = transport
	s.connectedAt = time.Now()
	s.lastInbound = s.connectedAt
	s.window = s.readWindowFor(ping)
	s.reconnectOverride = endpoint.Config.ReconnectInterval
	s.reconnectBudget = endpoint.Config.ReconnectCount
	s.reconnectNonce = 0
	if endpoint.Config.ReconnectNonce != nil {
		s.reconnectNonce = *endpoint.Config.ReconnectNonce
	}
	s.state = websocket.StateConnected
	stop := make(chan struct{})
	s.stop = stop
	s.mu.Unlock()
	go s.keepalive(transport, ping, stop)
	return nil
}

// keepalive pings every ping interval and closes the transport once it has been
// silent for a full read window (the pre-SDK read deadline). Closing is what
// turns a half-open socket into an OnClose, i.e. into a rebuild.
func (s *ackSession) keepalive(transport websocket.Transport, ping time.Duration, stop <-chan struct{}) {
	ticker := time.NewTicker(ping)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			lastSeen, window, live := s.liveness(transport)
			if !live {
				return
			}
			if silent := time.Since(lastSeen); silent >= window {
				s.logger.Warn("infoflow: websocket silent past read deadline; closing dead connection",
					"silent_for", silent.String())
				// The read loop of a half-open socket never errors, so the
				// loss is reported here rather than waiting for OnClose.
				s.dropTransport(transport)
				return
			}
			if err := s.writeOn(transport, pingFrame()); err != nil {
				s.logger.Warn("infoflow: websocket ping write failed", "error", err)
				s.dropTransport(transport)
				return
			}
		}
	}
}

// liveness reports the last inbound time and the read window of transport, and
// whether transport is still the session's live socket.
func (s *ackSession) liveness(transport websocket.Transport) (time.Time, time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	window := s.window
	if window <= 0 {
		window = defaultReadDeadline
	}
	live := s.transport == transport && s.state == websocket.StateConnected
	return s.lastInbound, window, live
}

// dropTransport closes transport and handles its loss. Safe to call from the
// keepalive, the read loop and Disconnect: the first transition wins.
func (s *ackSession) dropTransport(transport websocket.Transport) {
	s.mu.Lock()
	gen := s.generation
	_ = transport.Close()
	s.mu.Unlock()
	s.lost(gen, false)
	s.closeIfIdle(transport)
}

// closeIfIdle releases transport once the session no longer uses it.
func (s *ackSession) closeIfIdle(transport websocket.Transport) {
	s.mu.Lock()
	idle := s.transport != transport
	s.mu.Unlock()
	if idle {
		_ = transport.Close()
	}
}

// received routes one inbound frame from the socket of generation gen.
func (s *ackSession) received(gen uint64, wire []byte) {
	s.mu.Lock()
	if gen != s.generation || s.state != websocket.StateConnected || s.transport == nil {
		s.mu.Unlock()
		return
	}
	transport := s.transport
	s.lastInbound = time.Now()
	s.mu.Unlock()
	// Our own ack and lifecycle echoes are DATA frames with a non-event type:
	// nothing to deliver, nothing to ack.
	if frame, err := websocket.DecodeFrame(wire); err == nil && frame.GetMethod() == int32(websocket.MethodData) {
		if kind := headerValue(frame.GetHeaders(), "type"); kind == "event_ack" || kind == "heartbeat" {
			return
		}
	}
	s.handleFrame(transport, wire)
}

// handleFrame dispatches one frame: DATA events go through the adapter (which
// acks after success), a control ping gets a pong, anything else is ignored.
func (s *ackSession) handleFrame(transport websocket.Transport, wire []byte) {
	ctx := context.Background()
	frame, err := websocket.DecodeFrame(wire)
	if err != nil {
		s.logger.Warn("infoflow: malformed proto frame", "error", err)
		return
	}
	if frame.GetMethod() == int32(websocket.MethodControl) && headerValue(frame.GetHeaders(), "type") == "ping" {
		if err := s.writeOn(transport, pongFor(frame.GetSeqId())); err != nil {
			s.logger.Warn("infoflow: write pong failed", "seq_id", frame.GetSeqId(), "error", err)
		}
		return
	}
	if frame.GetMethod() != int32(websocket.MethodData) {
		return
	}
	if err := s.handle(ctx, wire); err != nil {
		// Pre-SDK semantics: no ack on failure, so the platform redelivers the
		// message (at-least-once).
		s.logger.Warn("infoflow: inbound handling failed; frame left unacked", "seq_id", frame.GetSeqId(), "error", err)
		return
	}
	ack, err := ackFor(frame.GetSeqId(), frame.GetLogId())
	if err != nil {
		s.logger.Warn("infoflow: encode event ack failed", "seq_id", frame.GetSeqId(), "error", err)
		return
	}
	if err := s.writeOn(transport, ack); err != nil {
		// The ack did not reach the peer: the frame will be redelivered, and the
		// socket is gone — hand the rebuild to the session's loss path instead
		// of waiting for a read error that may never come.
		s.logger.Warn("infoflow: write event ack failed; dropping the socket", "seq_id", frame.GetSeqId(), "error", err)
		s.dropTransport(transport)
	}
}

// writeOn writes one frame on transport with the session write timeout.
func (s *ackSession) writeOn(transport websocket.Transport, wire []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), s.writeTimeout)
	defer cancel()
	return transport.Write(ctx, wire)
}

// lost records the end of the socket of generation gen exactly once. While the
// owner is running the loss is only signalled to it; otherwise the loss starts
// the owner. The owner is never replaced, so the session is never left in
// Reconnecting with nobody driving it.
func (s *ackSession) lost(gen uint64, first bool) {
	s.mu.Lock()
	if gen != s.generation || s.state != websocket.StateConnected {
		s.mu.Unlock()
		return
	}
	transport := s.transport
	held := time.Since(s.connectedAt)
	owner := !s.ownerRunning
	s.detachLocked()
	s.linkedOnce = true
	s.redialled = s.redialled || !first
	s.state = websocket.StateReconnecting
	// attempts is NOT reset here: only a redialled socket that then holds
	// startupGrace refunds the round (N113-1). Clearing it on every loss lets a
	// gateway that accepts and drops keep the budget unreachable.
	s.socketDied = true
	s.held = held
	s.ownerRunning = true
	s.mu.Unlock()
	s.logger.Warn("infoflow: websocket connection lost; reconnecting", "held_for", held.String())
	if transport != nil {
		_ = transport.Close()
	}
	if owner {
		go s.reconnect()
		return
	}
	select {
	case s.lossCh <- struct{}{}:
	default:
	}
}

// end signals that the session left Connected for good.
func (s *ackSession) end() {
	s.endOnce.Do(func() { close(s.ended) })
}

// Done is closed once the session is terminal.
func (s *ackSession) Done() <-chan struct{} { return s.ended }

// detachLocked stops the current socket's keepalive and invalidates its
// generation. Caller holds mu; the transport itself is closed by the caller.
func (s *ackSession) detachLocked() {
	if s.stop != nil {
		close(s.stop)
		s.stop = nil
	}
	s.transport = nil
	s.generation++
}

// reconnect is the session's single reconnect owner. It starts at the first
// loss and keeps running until the session goes terminal or is disconnected.
//
// Every round spends one attempt on a dial. The round's attempts are refunded
// only once an established socket has held startupGrace without a loss, so a
// gateway that completes the handshake and drops at once keeps spending
// attempts until the budget is exhausted; the session then goes terminal and
// run returns errReconnectExhausted for the Supervisor. A first socket that
// dies inside the grace is terminal straight away: the endpoint cannot hold a
// connection at all.
func (s *ackSession) reconnect() {
	for {
		s.mu.Lock()
		if s.state == websocket.StateConnected {
			// The redialled socket held its grace: refund the round and park
			// until the next loss starts a new one.
			used := s.attempts
			s.attempts = 0
			s.ownerRunning = false
			s.mu.Unlock()
			s.logger.Info("infoflow: websocket redial held the startup grace", "attempts_used", used)
			return
		}
		if s.state != websocket.StateReconnecting {
			s.ownerRunning = false
			s.mu.Unlock()
			return
		}
		if s.socketDied {
			s.socketDied = false
			held, redialled := s.held, s.redialled
			s.mu.Unlock()
			if !redialled && held < defaultStartupGrace {
				s.logger.Warn("infoflow: websocket dropped inside the startup grace; handing to supervisor",
					"held_for", held.String())
				s.terminate(fmt.Errorf("infoflow: websocket dropped %s after connect", held.Round(time.Millisecond)))
				return
			}
		} else {
			s.mu.Unlock()
		}
		dialled, keep := s.dialNext()
		if !keep {
			return
		}
		if !dialled {
			continue
		}
		if !s.waitStable(s.openedAt().Add(defaultStartupGrace)) {
			// A loss inside the grace, or a shutdown: the next iteration
			// judges the dead socket (or returns once the session went
			// terminal).
			continue
		}
	}
}

// dialNext spends one attempt on a dial. dialled reports the outcome and keep
// reports whether the owner should go on (false once the session stopped
// redialling).
func (s *ackSession) dialNext() (dialled, keep bool) {
	s.mu.Lock()
	if s.state != websocket.StateReconnecting {
		s.ownerRunning = false
		s.mu.Unlock()
		return false, false
	}
	s.attempts++
	attempt, budget := s.attempts, s.reconnectBudgetLocked()
	delay := s.reconnectDelayLocked(attempt)
	if attempt > budget {
		s.mu.Unlock()
		s.logger.Error("infoflow: websocket reconnect budget spent", "attempts", attempt-1, "max", budget)
		s.terminate(errReconnectExhausted)
		return false, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancelDial = cancel
	s.mu.Unlock()
	timer := time.NewTimer(delay)
	select {
	case <-ctx.Done():
		timer.Stop()
		return false, false
	case <-timer.C:
	}
	dialCtx, cancelTimeout := context.WithTimeout(ctx, infoflowSessionOpenTimeout)
	err := s.establish(dialCtx, false)
	cancelTimeout()
	cancel()
	s.mu.Lock()
	s.cancelDial = nil
	state := s.state
	s.mu.Unlock()
	if err == nil {
		return true, true
	}
	if state != websocket.StateReconnecting {
		s.mu.Lock()
		s.ownerRunning = false
		s.mu.Unlock()
		return false, false
	}
	s.logger.Warn("infoflow: websocket reconnect attempt failed",
		"attempt", attempt, "max", budget, "retry_in", delay.String(), "error", err)
	return false, true
}

// waitStable waits until deadline for the socket opened last to keep holding.
// It reports whether the session is still Connected on that same socket when
// the grace runs out; a loss inside the window, teardown or a terminal session
// report false.
func (s *ackSession) waitStable(deadline time.Time) bool {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-s.lossCh:
	case <-s.teardownCh():
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state == websocket.StateConnected && !s.socketDied
}

// openedAt is when the live socket was established.
func (s *ackSession) openedAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connectedAt
}

// teardownCh is closed by terminate so a stability wait cannot outlive it.
func (s *ackSession) teardownCh() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.teardown
}

// reconnectBudgetLocked is the redial budget in force. Caller holds mu.
func (s *ackSession) reconnectBudgetLocked() int {
	if s.reconnectBudget != nil && *s.reconnectBudget >= 0 {
		return *s.reconnectBudget
	}
	return maxReconnectAttempts
}

// reconnectDelayLocked is the wait before attempt N: the platform's
// reconnect_interval (else the adapter default) doubled per attempt, plus a
// jitter window (the platform's reconnect_nonce, else a fixed ratio).
func (s *ackSession) reconnectDelayLocked(attempt int) time.Duration {
	base := infoflowReconnectInterval
	if s.reconnectOverride != nil && *s.reconnectOverride > 0 {
		base = *s.reconnectOverride
	}
	delay := base
	for i := 1; i < attempt; i++ {
		if delay > time.Duration(1<<62) {
			break
		}
		delay *= 2
	}
	return delay + reconnectJitter(s.reconnectNonce)
}

// terminate makes the session terminal. Idempotent.
func (s *ackSession) terminate(reason error) {
	s.mu.Lock()
	transport := s.transport
	s.detachLocked()
	s.state = websocket.StateDisconnected
	if reason != nil {
		s.terminalErr = reason
	}
	cancel := s.cancelDial
	s.cancelDial = nil
	s.mu.Unlock()
	s.end()
	s.teardownOnce.Do(func() { close(s.teardown) })
	if cancel != nil {
		cancel()
	}
	if transport != nil {
		_ = transport.Close()
	}
}

// WaitRegistration is a no-op: the adapter never enables SDK AutoRegister.
func (s *ackSession) WaitRegistration(context.Context) error { return nil }

// Disconnect stops keepalive and reconnects and closes the socket.
func (s *ackSession) Disconnect(context.Context) error {
	s.mu.Lock()
	transport := s.transport
	s.detachLocked()
	s.state = websocket.StateDisconnected
	cancel := s.cancelDial
	s.cancelDial = nil
	s.mu.Unlock()
	s.end()
	s.teardownOnce.Do(func() { close(s.teardown) })
	if cancel != nil {
		cancel()
	}
	if transport != nil {
		return transport.Close()
	}
	return nil
}

// TerminalError returns why the session went terminal, if it did.
func (s *ackSession) TerminalError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.terminalErr
}

// State reports the visible session state.
func (s *ackSession) State() websocket.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// pingFrame is the pre-SDK liveness probe: a control frame of type ping.
func pingFrame() []byte {
	wire, _ := websocket.EncodeFrame(&websocket.Frame{
		SeqId:   1,
		Method:  int32(websocket.MethodControl),
		Headers: []*websocket.Header{{Key: "type", Value: "ping"}},
		Payload: []byte("{}"),
	})
	return wire
}

// pongFor answers a control ping carrying seq.
func pongFor(seq uint64) []byte {
	wire, _ := websocket.EncodeFrame(&websocket.Frame{
		SeqId:   seq,
		Method:  int32(websocket.MethodControl),
		Headers: []*websocket.Header{{Key: "type", Value: "pong"}},
		Payload: []byte("{}"),
	})
	return wire
}

// ackFor builds the pre-SDK event_ack frame for a data frame.
func ackFor(seq uint64, logID string) ([]byte, error) {
	payload, err := websocket.EncodePayload(map[string]any{
		"ackSeqId": seq, "code": 0, "message": "ok",
	})
	if err != nil {
		return nil, fmt.Errorf("infoflow: encode event ack: %w", err)
	}
	return websocket.EncodeFrame(&websocket.Frame{
		SeqId:   1,
		LogId:   logID,
		Method:  int32(websocket.MethodData),
		Headers: []*websocket.Header{{Key: "type", Value: "event_ack"}},
		Payload: payload,
	})
}
