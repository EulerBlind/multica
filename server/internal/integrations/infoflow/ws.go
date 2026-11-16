package infoflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk/bot/websocket"
)

// infoflowRegistrationWait bounds the wait for the SDK's asynchronous callback
// registration.
const infoflowRegistrationWait = 10 * time.Second

// infoflowSessionPollInterval is how often the connector samples the session
// state for a terminal disconnect.
const infoflowSessionPollInterval = 5 * time.Second

// wsConnector runs ONE InfoFlow long connection.
//
// Ownership split (pre-SDK shape, 584da84c7/ws.go):
//   - ackSession owns the socket: keepalive (ping every ping_interval, pong on
//     the gateway's ping, read watchdog), in-session reconnect with jitter and
//     a bound, and the ACK point;
//   - the adapter handler owns the event lifecycle: it sees every DATA frame,
//     answers control pings and ACKs an event only after handling returned nil
//     (at-least-once — a failed frame is left unacked for redelivery);
//   - engine.Supervisor owns the channel: run returns nil on ctx cancellation
//     and an error on a terminal disconnect, so it backs off and rebuilds.
type wsConnector struct {
	httpClient *http.Client
	gateway    string
	appKey     string
	appSecret  string

	appID   string
	onEvent func(ctx context.Context, raw []byte) error
	logger  *slog.Logger
	session sessionFactory
	// pong writes one control pong on the live socket (wired by ackSession).
	pong func(ctx context.Context, wire []byte) error
}

// sessionFactory opens the session; a field so tests can drive the connector
// without a live gateway.
type sessionFactory func(ctx context.Context) (infoflowSession, error)

// infoflowSession is the slice of the session the connector drives.
// Production is ackSession; tests inject fakes.
type infoflowSession interface {
	Connect(ctx context.Context) error
	WaitRegistration(ctx context.Context) error
	Disconnect(ctx context.Context) error
	State() websocket.State
}

// terminalReporter exposes why a session went terminal.
type terminalReporter interface {
	TerminalError() error
}

func (c *wsConnector) withDefaults() {
	if c.httpClient == nil {
		c.httpClient = http.DefaultClient
	}
	if c.gateway == "" {
		c.gateway = defaultWSGateway
	}
	if c.logger == nil {
		c.logger = slog.Default()
	}
}

// openSession builds the session for run: an injected factory wins (tests),
// otherwise the adapter's ack-after-handling session.
func (c *wsConnector) openSession(ctx context.Context) (infoflowSession, error) {
	if c.session != nil {
		return c.session(ctx)
	}
	return c.openAckSession(ctx)
}

// openAckSession builds the adapter's session on the SDK's Phase-1 allocator,
// dialer and frame codec. The SDK Session itself is not used: it acks queued
// frames before the handler runs (N109 B2, reproduced by probe-n110), which
// would regress inbound delivery from at-least-once to at-most-once.
func (c *wsConnector) openAckSession(ctx context.Context) (infoflowSession, error) {
	if c.onEvent == nil {
		return nil, errors.New("infoflow: inbound event handler not configured")
	}
	allocator, err := websocket.NewEndpointAllocator(websocket.EndpointOptions{
		AppKey:     c.appKey,
		AppSecret:  c.appSecret,
		Gateway:    c.gateway,
		HTTPClient: c.httpClient,
	})
	if err != nil {
		return nil, err
	}
	session := newAckSession(allocator, c.httpClient, func(ctx context.Context, wire []byte) error {
		return c.handleFrame(ctx, wire)
	})
	session.logger = c.logger
	c.pong = session.write
	return session, nil
}

// run opens the session once and blocks until ctx is cancelled. It returns nil
// when the shutdown was requested by ctx; a connect failure or a session that
// went terminal (reconnect budget spent, dead endpoint) is returned so the
// Supervisor logs it and backs off before rebuilding the channel.
func (c *wsConnector) run(ctx context.Context) error {
	c.withDefaults()
	if c.onEvent == nil {
		return errors.New("infoflow: inbound event handler not configured")
	}
	session, err := c.openSession(ctx)
	if err != nil {
		// SDK and allocator errors are secret-safe: they never carry the
		// one-shot endpoint URL.
		return fmt.Errorf("infoflow: open sdk websocket session: %w", err)
	}
	if err := session.Connect(ctx); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil
		}
		return fmt.Errorf("infoflow: sdk websocket connect failed: %w", err)
	}
	// Without AutoRegister the session is already ready; the call keeps the
	// contract explicit if registration is enabled later.
	waitCtx, cancelWait := context.WithTimeout(ctx, infoflowRegistrationWait)
	waitErr := session.WaitRegistration(waitCtx)
	cancelWait()
	if waitErr != nil && ctx.Err() == nil {
		c.logger.WarnContext(ctx, "infoflow: callback registration did not complete", "error", waitErr)
	}
	c.logger.InfoContext(ctx, "infoflow: sdk websocket session established", "installation_id", c.appID)
	// A session that goes terminal signals Done; the 5s poll stays as a safety
	// net for injected sessions that do not expose one. Either way the run
	// returns so the Supervisor rebuilds the channel.
	done := terminalSignal(session)
	ticker := time.NewTicker(infoflowSessionPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			disconnectCtx, cancelDisconnect := context.WithTimeout(context.WithoutCancel(ctx), infoflowRegistrationWait)
			_ = session.Disconnect(disconnectCtx)
			cancelDisconnect()
			return nil
		case <-done:
		case <-ticker.C:
			if session.State() != websocket.StateDisconnected {
				continue
			}
		}
		if reporter, ok := session.(terminalReporter); ok {
			if reason := reporter.TerminalError(); reason != nil {
				return fmt.Errorf("infoflow: websocket session terminal: %w", reason)
			}
		}
		return errors.New("infoflow: websocket session disconnected after reconnects")
	}
}

// terminalSignal returns the session's ended channel, or a channel that never
// closes when the session does not expose one.
func terminalSignal(session infoflowSession) <-chan struct{} {
	if signaler, ok := session.(interface{ Done() <-chan struct{} }); ok {
		return signaler.Done()
	}
	return make(chan struct{})
}

// handleFrame applies the pre-SDK frame policy to one inbound wire frame:
// control ping -> pong (no ack); DATA event -> adapter, ack only on success;
// everything else -> delivered to the adapter for normalisation so a dropped
// frame is logged with its reason (never silently acked).
func (c *wsConnector) handleFrame(ctx context.Context, wire []byte) error {
	frame, err := websocket.DecodeFrame(wire)
	if err != nil {
		c.logger.WarnContext(ctx, "infoflow: malformed proto frame", "installation_id", c.appID, "error", err)
		return nil
	}
	if websocket.Method(frame.GetMethod()) == websocket.MethodControl &&
		headerValue(frame.GetHeaders(), "type") == "ping" {
		if err := c.writePong(ctx, frame.GetSeqId()); err != nil {
			c.logger.WarnContext(ctx, "infoflow: write pong failed", "installation_id", c.appID, "error", err)
		}
		return nil
	}
	if frame.GetMethod() != int32(websocket.MethodData) {
		// Response/request frames carry no event: nothing to deliver, nothing
		// to ack (the pre-SDK loop ignored them too).
		return nil
	}
	if kind := headerValue(frame.GetHeaders(), "type"); kind == "event_ack" || kind == "heartbeat" {
		// Our own ack / lifecycle echoes: DATA frames, but nothing to deliver
		// or ack (the pre-SDK loop ignored them as well).
		return nil
	}
	payload, ok := infoflowDataPayload(wire)
	if !ok {
		// Only a DATA frame whose JSON body cannot be read lands here (a
		// non-event type tag is delivered below so normalisation names the
		// reason). The pre-SDK loop logged and ACKed exactly this case.
		c.logger.InfoContext(ctx, "infoflow: dropped non-payload frame", "installation_id", c.appID, "seq_id", frame.GetSeqId())
		return nil
	}
	return c.onEvent(ctx, payload)
}

// writePong is installed by the session so the adapter can answer a control
// ping. A connector used with an injected session simply has no write path.
func (c *wsConnector) writePong(ctx context.Context, seq uint64) error {
	if c.pong == nil {
		return nil
	}
	return c.pong(ctx, pongFor(seq))
}

// headerValue returns the value of key in a frame's headers.
func headerValue(headers []*websocket.Header, key string) string {
	for _, header := range headers {
		if header.GetKey() == key {
			return header.GetValue()
		}
	}
	return ""
}

// infoflowDataPayload decodes one canonical frame and returns the JSON payload
// of a DATA frame. Non-DATA frames and unreadable bodies yield ok=false; a
// different type tag is still delivered so the adapter's normaliser records why
// it was dropped (the pre-SDK loop had the same behaviour).
func infoflowDataPayload(wire []byte) ([]byte, bool) {
	frame, err := websocket.DecodeFrame(wire)
	if err != nil || frame.GetMethod() != int32(websocket.MethodData) {
		return nil, false
	}
	payload, err := parseFramePayload(frame.GetPayload())
	if err != nil {
		return nil, false
	}
	return payload, true
}

// parseFramePayload returns the frame payload as JSON after checking it is one
// complete JSON value; an empty or malformed payload is an error.
func parseFramePayload(payload []byte) ([]byte, error) {
	if len(payload) == 0 {
		return nil, errors.New("infoflow: frame has no payload")
	}
	if !json.Valid(payload) {
		return nil, errors.New("infoflow: frame payload is not JSON")
	}
	return append([]byte(nil), payload...), nil
}

// runWithGateway runs the connector like run, with the endpoint gateway
// overridden to gateway (tests only).
func (c *wsConnector) runWithGateway(ctx context.Context, gateway string) error {
	c.gateway = gateway
	c.withDefaults()
	return c.run(ctx)
}
