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

// infoflowSessionPollInterval is how often the connector samples the SDK
// session state for a terminal disconnect.
const infoflowSessionPollInterval = 5 * time.Second

// wsConnector runs ONE InfoFlow long connection.
//
// Ownership split:
//   - the SDK owns endpoint allocation, dialing, the frame codec, heartbeat and
//     in-session reconnect (ackSession in ws_ack.go);
//   - the adapter owns the ACK point: it decodes each DATA frame, hands the raw
//     JSON payload to onEvent, and writes event_ack only AFTER it returned nil
//     — the pre-SDK "process, then ack" order. A failed delivery is not acked,
//     so the platform keeps it for redelivery (at-least-once). The SDK's own
//     Session is not used because it acks before the handler runs.
//
// The run ends when ctx is cancelled (lease loss, credential/config change,
// shutdown) or the session reaches a terminal Disconnected state (connect
// failure, or a socket that keeps dropping inside reconnectionGrace);
// engine.Supervisor then rebuilds the channel with backoff.
type wsConnector struct {
	httpClient *http.Client
	gateway    string
	appKey     string
	appSecret  string

	appID   string
	onEvent func(ctx context.Context, raw []byte) error
	logger  *slog.Logger
	session sessionFactory
}

// sessionFactory opens the SDK WebSocket session; a field so tests can drive
// the connector without a live gateway.
type sessionFactory func(ctx context.Context) (infoflowSession, error)

// infoflowSession is the slice of the SDK session the connector drives. The
// production implementation is ackSession; tests inject fakes.
type infoflowSession interface {
	Connect(ctx context.Context) error
	WaitRegistration(ctx context.Context) error
	Disconnect(ctx context.Context) error
	State() websocket.State
}

// ackWriter is the post-processing ack hook a session may provide.
type ackWriter interface {
	ack(ctx context.Context, wire []byte) error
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
	return newAckSession(allocator, c.httpClient, func(ctx context.Context, wire []byte) error {
		payload, ok := infoflowDataPayload(wire)
		if !ok {
			// Control/response/malformed frames never reach the adapter; they
			// count as handled so ackSession acks them like the pre-SDK loop.
			return nil
		}
		return c.onEvent(ctx, payload)
	}), nil
}

// run opens the SDK session once and blocks until ctx is cancelled. It returns
// nil when the shutdown was requested by ctx; a connect failure or an SDK
// session that gives up on its own is returned so the Supervisor logs it and
// backs off before rebuilding the channel.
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
	frames := make(chan []byte, infoflowFrameQueue)
	c.installFrameSink(session, frames)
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
	ack, _ := session.(ackWriter)
	ticker := time.NewTicker(infoflowSessionPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			disconnectCtx, cancelDisconnect := context.WithTimeout(context.WithoutCancel(ctx), infoflowRegistrationWait)
			_ = session.Disconnect(disconnectCtx)
			cancelDisconnect()
			return nil
		case <-ticker.C:
			if session.State() == websocket.StateDisconnected {
				// The session gave up for good: hand the rebuild to the
				// Supervisor instead of spinning here.
				return errors.New("infoflow: websocket session disconnected after reconnects")
			}
		case wire := <-frames:
			payload, ackable := infoflowDataPayload(wire)
			if !ackable {
				// Control frames, non-event DATA frames and malformed bodies
				// never reach the adapter (pre-SDK behavior: no delivery, no
				// ack).
				continue
			}
			if err := c.onEvent(ctx, payload); err != nil {
				// Pre-SDK semantics: no ack on failure, so the platform
				// redelivers the message (at-least-once).
				c.logger.WarnContext(ctx, "infoflow: inbound handling failed; frame left unacked",
					"installation_id", c.appID, "error", err)
				continue
			}
			if ack == nil {
				continue
			}
			if err := ack.ack(ctx, wire); err != nil {
				if errors.Is(err, errAckNoTransport) {
					// No live socket: the platform redelivers this frame after
					// reconnect, exactly like the pre-SDK loop.
					continue
				}
				return fmt.Errorf("infoflow: write event ack: %w", err)
			}
		}
	}
}

// installFrameSink routes a session's frames into the adapter queue. Sessions
// expose frames through sinkSession (production) or an injected closure.
func (c *wsConnector) installFrameSink(session infoflowSession, frames chan<- []byte) {
	sink := func(wire []byte) {
		select {
		case frames <- wire:
		default:
			// Queue full: leave the frame unacked so the platform redelivers it
			// instead of silently dropping it.
			c.logger.WarnContext(context.Background(), "infoflow: inbound queue full, frame left unacked", "installation_id", c.appID)
		}
	}
	if setter, ok := session.(interface{ onFrame(func([]byte)) }); ok {
		setter.onFrame(sink)
	}
}

// infoflowFrameQueue bounds the adapter's unacked in-flight window. A full
// queue leaves the frame unacked (redelivery) rather than dropping it.
const infoflowFrameQueue = 64

// infoflowDataPayload decodes one canonical frame and returns the JSON payload
// of an event DATA frame. Non-event frames (control, response, ack echoes) yield
// ok=false.
func infoflowDataPayload(wire []byte) (json.RawMessage, bool) {
	frame, err := websocket.DecodeFrame(wire)
	if err != nil || frame.GetMethod() != int32(websocket.MethodData) {
		return nil, false
	}
	for _, header := range frame.GetHeaders() {
		if header.GetKey() == "type" && header.GetValue() != "event" {
			return nil, false
		}
	}
	payload, err := parseFramePayload(frame.GetPayload())
	if err != nil {
		return nil, false
	}
	return payload, true
}

// parseFramePayload decodes one canonical DATA frame and returns its JSON
// payload. Control frames, non-event DATA frames and malformed bodies yield an
// error; the caller skips them without acking (the pre-SDK loop did the same).
func parseFramePayload(payload []byte) (json.RawMessage, error) {
	if len(payload) == 0 {
		return nil, errors.New("infoflow: frame has no payload")
	}
	copyPayload := append(json.RawMessage(nil), payload...)
	var probe any
	if err := json.Unmarshal(copyPayload, &probe); err != nil {
		return nil, err
	}
	return copyPayload, nil
}

// runWithGateway runs the connector like run, with the SDK endpoint gateway
// overridden to gateway (tests only).
func (c *wsConnector) runWithGateway(ctx context.Context, gateway string) error {
	c.gateway = gateway
	c.withDefaults()
	return c.run(ctx)
}
