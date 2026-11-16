package infoflow

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk/bot/websocket"
)

// errAckNoTransport means the session has no live socket right now (still
// connecting, or the current connection was replaced). The frame stays unacked
// so the platform redelivers it.
var errAckNoTransport = errors.New("infoflow: websocket transport is not connected")

// infoflowAckWriteTimeout bounds one event_ack write.
const infoflowAckWriteTimeout = 10 * time.Second

// infoflowReconnectInterval is the pause before re-dialling after the socket
// drops (the SDK's heartbeat/reconnect default is 120s). A var so tests can
// shorten it.
var infoflowReconnectInterval = 120 * time.Second

// reconnectionGrace is how long a freshly dialled socket must survive before a
// loss counts as transient. A loss inside the window is terminal, so an
// endlessly dropping endpoint reaches engine.Supervisor instead of keeping one
// run spinning on reconnects forever. A var so tests can shorten it.
var reconnectionGrace = 60 * time.Second

// endpointAllocator is the SDK Phase-1 seam: one single-use URL per attempt.
type endpointAllocator interface {
	Allocate(context.Context) (websocket.Endpoint, error)
}

// ackSession is the adapter's long-connection session built on the SDK's own
// Phase-1 allocator, dialer and frame codec.
//
// The SDK's Session cannot be used for this: it writes event_ack as soon as the
// frame is queued, before the handler runs, and exposes no post-handler hook or
// frame sequence (probe-n110: a handler that returns an error still produces
// event_ack; only AutoAck on/off is configurable). Keeping the SDK's wire
// protocol and dialer while owning the ack point restores the pre-SDK
// at-least-once contract: a frame is acked only after handleFrame returned nil,
// and reconnect refetches the endpoint like the SDK does.
type ackSession struct {
	allocator endpointAllocator
	dialer    func(*http.Client) websocket.Dialer
	http      *http.Client
	handle    func(ctx context.Context, wire []byte) error

	mu          sync.Mutex
	transport   websocket.Transport
	cancel      context.CancelFunc
	state       websocket.State
	connectedAt time.Time
}

func newAckSession(allocator endpointAllocator, httpClient *http.Client, handle func(context.Context, []byte) error) *ackSession {
	return &ackSession{
		allocator: allocator,
		http:      httpClient,
		dialer:    websocket.NewCoderDialer,
		handle:    handle,
		state:     websocket.StateDisconnected,
	}
}

// Connect performs one Phase-1 allocation and Phase-2 dial.
func (s *ackSession) Connect(ctx context.Context) error {
	s.mu.Lock()
	s.state = websocket.StateConnecting
	s.mu.Unlock()
	transport, err := s.dialOnce(ctx)
	if err != nil {
		s.setState(websocket.StateDisconnected)
		return err
	}
	s.mu.Lock()
	s.transport = transport
	s.connectedAt = time.Now()
	s.state = websocket.StateConnected
	s.mu.Unlock()
	return nil
}

// dialOnce allocates a fresh endpoint and dials it, wiring inbound frames into
// handle and scheduling a reconnect on a transport loss. A transport that dies
// within reconnectionGrace after it was dialled means the endpoint cannot
// sustain a connection: the session goes terminal (Disconnected) instead of
// redialling forever, which hands the rebuild to engine.Supervisor with its
// backoff — the pre-SDK ownership split.
func (s *ackSession) dialOnce(ctx context.Context) (websocket.Transport, error) {
	endpoint, err := s.allocator.Allocate(ctx)
	if err != nil {
		return nil, err
	}
	var once sync.Once
	onLoss := func() {
		once.Do(func() {
			s.mu.Lock()
			if s.state == websocket.StateConnected && time.Since(s.connectedAt) < reconnectionGrace {
				s.state = websocket.StateDisconnected
				s.mu.Unlock()
				return
			}
			if s.state == websocket.StateConnected {
				s.state = websocket.StateReconnecting
			}
			s.mu.Unlock()
			go s.reconnect()
		})
	}
	callbacks := websocket.TransportCallbacks{
		OnMessage: func(wire []byte) {
			if s.State() != websocket.StateConnected {
				// The socket dropped: the platform redelivers after the
				// reconnect, so nothing is handled or acked here.
				return
			}
			s.dispatch(ctx, wire)
		},
		OnClose: onLoss,
		OnError: onLoss,
	}
	return s.dialer(s.http).Dial(ctx, endpoint.URL, websocket.DialOptions{CompressionDisabled: true}, callbacks)
}

// reconnect re-dials until it succeeds or the session is disconnected for good.
func (s *ackSession) reconnect() {
	for {
		s.mu.Lock()
		if s.state != websocket.StateReconnecting {
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		select {
		case <-time.After(infoflowReconnectInterval):
		}
		ctx, cancel := context.WithTimeout(context.Background(), infoflowRegistrationWait)
		transport, err := s.dialOnce(ctx)
		cancel()
		if err != nil {
			continue
		}
		s.mu.Lock()
		if s.state != websocket.StateReconnecting {
			// Disconnect raced the re-dial: release the fresh socket.
			s.mu.Unlock()
			_ = transport.Close()
			return
		}
		s.transport = transport
		s.connectedAt = time.Now()
		s.state = websocket.StateConnected
		s.mu.Unlock()
		return
	}
}

// dispatch delivers one frame to the adapter and acks only on success.
func (s *ackSession) dispatch(ctx context.Context, wire []byte) {
	if err := s.handle(ctx, wire); err != nil {
		return
	}
	_ = s.ack(ctx, wire)
}

// ack writes event_ack{ackSeqId} for wire on the live transport.
func (s *ackSession) ack(ctx context.Context, wire []byte) error {
	ack, err := ackFor(wire)
	if err != nil {
		return err
	}
	s.mu.Lock()
	transport := s.transport
	s.mu.Unlock()
	if transport == nil {
		return errAckNoTransport
	}
	writeCtx, cancel := context.WithTimeout(ctx, infoflowAckWriteTimeout)
	defer cancel()
	return transport.Write(writeCtx, ack)
}

// WaitRegistration is a no-op: the adapter never enables SDK AutoRegister.
func (s *ackSession) WaitRegistration(context.Context) error { return nil }

// Disconnect stops reconnects and closes the socket. The listen loop has no
// timers or goroutines of its own, so a cancelled run leaves nothing behind
// (the SDK Session, by contrast, keeps three goroutines with no Close()).
func (s *ackSession) Disconnect(context.Context) error {
	s.mu.Lock()
	transport, cancel := s.transport, s.cancel
	s.transport, s.cancel = nil, nil
	s.state = websocket.StateDisconnected
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if transport != nil {
		return transport.Close()
	}
	return nil
}

// State reports the visible session state.
func (s *ackSession) State() websocket.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *ackSession) setState(state websocket.State) {
	s.mu.Lock()
	s.state = state
	s.mu.Unlock()
}

// ackFor builds the pre-SDK event_ack frame for a data frame.
func ackFor(wire []byte) ([]byte, error) {
	frame, err := websocket.DecodeFrame(wire)
	if err != nil {
		return nil, fmt.Errorf("infoflow: decode ack target: %w", err)
	}
	payload, err := websocket.EncodePayload(map[string]any{
		"ackSeqId": frame.GetSeqId(), "code": 0, "message": "ok",
	})
	if err != nil {
		return nil, fmt.Errorf("infoflow: encode event ack: %w", err)
	}
	return websocket.EncodeFrame(&websocket.Frame{
		SeqId:   1,
		LogId:   frame.GetLogId(),
		Method:  int32(websocket.MethodData),
		Headers: []*websocket.Header{{Key: "type", Value: "event_ack"}},
		Payload: payload,
	})
}
