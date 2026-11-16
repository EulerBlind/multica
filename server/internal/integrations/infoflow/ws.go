package infoflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	infosdk "icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk"
	"icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk/bot/events"
	"icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk/bot/websocket"
)

// infoflowEventRoute is the SDK dispatcher route every inbound event lands on;
// the adapter does its own normalization, so one wildcard handler is enough.
const infoflowEventRoute = "*"

// infoflowRegistrationWait bounds the wait for the SDK's asynchronous callback
// registration.
const infoflowRegistrationWait = 10 * time.Second

// infoflowSessionPollInterval is how often the connector samples the SDK
// session state for a terminal disconnect.
const infoflowSessionPollInterval = 5 * time.Second

// wsConnector runs ONE InfoFlow long connection through the SDK.
//
// Reconnect ownership: within a session the SDK owns reconnect (endpoint
// refetch, dial, heartbeat, ACK, backoff). The channel run only ends when ctx is
// cancelled — on a lease loss, a credential/config change, or shutdown — and
// engine.Supervisor then rebuilds the channel with backoff. That matches the
// pre-SDK adapter, where run() looped on the socket and only the Supervisor
// re-dialled.
type wsConnector struct {
	httpClient *http.Client
	gateway    string
	appKey     string
	appSecret  string

	newSDK  sdkClientFactory
	appID   string
	onEvent func(ctx context.Context, raw []byte) error
	logger  *slog.Logger
	session sessionFactory
}

// sessionFactory opens the SDK WebSocket session; a field so tests can drive
// the connector without a live gateway.
type sessionFactory func(ctx context.Context) (infoflowSession, error)

// infoflowSession is the slice of *websocket.Session the connector drives.
type infoflowSession interface {
	Connect(ctx context.Context) error
	WaitRegistration(ctx context.Context) error
	Disconnect(ctx context.Context) error
	State() websocket.State
}

func (c *wsConnector) withDefaults() {
	if c.httpClient == nil {
		c.httpClient = http.DefaultClient
	}
	if c.gateway == "" {
		c.gateway = defaultWSGateway
	}
	if c.newSDK == nil {
		httpClient := c.httpClient
		c.newSDK = func(appKey, appSecret string) (*infosdk.Client, error) {
			return infosdk.NewClient(infosdk.Config{AppKey: appKey, AppSecret: appSecret, HTTPClient: httpClient})
		}
	}
	if c.logger == nil {
		c.logger = slog.Default()
	}
}

// sdkClient builds the SDK facade for this connector's credentials.
func (c *wsConnector) sdkClient() (*infosdk.Client, error) {
	return c.newSDK(c.appKey, c.appSecret)
}

// openSession builds the SDK session with the adapter's explicit lifecycle
// switch: AutoRegister is OFF because the pre-SDK adapter never called
// /imRobot/updateReCallUrl, and turning it on would change the application
// callback mode for every deployment sharing the AppKey. AutoAck stays at the
// SDK default (ack after the event is handed to a handler), matching the
// pre-SDK "dispatch then ack" order.
func (c *wsConnector) openSession(ctx context.Context) (infoflowSession, error) {
	client, err := c.sdkClient()
	if err != nil {
		return nil, err
	}
	if c.onEvent == nil {
		return nil, errors.New("infoflow: inbound event handler not configured")
	}
	if err := client.Bot.Events.On(infoflowEventRoute, c.eventHandler(client)); err != nil {
		return nil, fmt.Errorf("infoflow: register sdk event handler: %w", err)
	}
	autoRegister := false
	return client.Bot.WebSocket.NewSession(websocket.SessionOptions{
		Gateway: c.gateway,
		HTTPClient: func() *http.Client {
			if c.httpClient == nil {
				return nil
			}
			return c.httpClient
		}(),
		AutoRegister: &autoRegister,
	})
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
	if c.session == nil {
		c.session = c.openSession
	}
	session, err := c.session(ctx)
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
		c.logger.WarnContext(ctx, "infoflow: sdk callback registration did not complete", "error", waitErr)
	}
	c.logger.InfoContext(ctx, "infoflow: sdk websocket session established", "installation_id", c.appID)
	for {
		select {
		case <-ctx.Done():
			disconnectCtx, cancelDisconnect := context.WithTimeout(context.WithoutCancel(ctx), infoflowRegistrationWait)
			_ = session.Disconnect(disconnectCtx)
			cancelDisconnect()
			return nil
		case <-time.After(infoflowSessionPollInterval):
		}
		if session.State() == websocket.StateDisconnected {
			// The SDK exhausted its own reconnect budget and gave up: the
			// connection is fatally broken, so hand the rebuild to the
			// Supervisor instead of spinning here.
			return errors.New("infoflow: sdk websocket session disconnected after reconnects")
		}
	}
}

// parseFramePayload decodes a JSON event payload. It returns an error only for
// an empty or non-JSON payload; both are dropped by the caller without
// disturbing the SDK session.
func parseFramePayload(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, errors.New("infoflow: event has no payload")
	}
	copyPayload := append(json.RawMessage(nil), raw...)
	var probe any
	if err := json.Unmarshal(copyPayload, &probe); err != nil {
		return nil, err
	}
	return copyPayload, nil
}

// eventHandler is the SDK dispatcher handler: it forwards the event's raw
// payload (the same bytes inbound.go has always parsed) and drops empty ones.
func (c *wsConnector) eventHandler(*infosdk.Client) events.Handler {
	return func(handlerCtx context.Context, event events.Event) error {
		raw := event.RawPayload()
		if len(raw) == 0 || c.onEvent == nil {
			return nil
		}
		return c.onEvent(handlerCtx, json.RawMessage(raw))
	}
}

// runWithGateway runs the connector like run, with the SDK endpoint gateway
// overridden to gateway (tests only).
func (c *wsConnector) runWithGateway(ctx context.Context, gateway string) error {
	c.gateway = gateway
	if c.session == nil {
		c.session = c.openSession
	}
	return c.run(ctx)
}
