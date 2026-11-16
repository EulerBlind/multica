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

	"icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk/bot/websocket"
)

// fakeTransport records writes so the test can assert whether event_ack went
// out and decode it.
type fakeTransport struct {
	mu     sync.Mutex
	writes [][]byte
	closed bool
}

func (f *fakeTransport) Write(_ context.Context, payload []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, append([]byte(nil), payload...))
	return nil
}

func (f *fakeTransport) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeTransport) ackSeqIDs(t *testing.T) []float64 {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var seqs []float64
	for _, wire := range f.writes {
		frame, err := websocket.DecodeFrame(wire)
		if err != nil {
			t.Fatalf("decode written frame: %v", err)
		}
		if len(frame.GetHeaders()) == 0 || frame.GetHeaders()[0].GetValue() != "event_ack" {
			continue
		}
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
	mu    sync.Mutex
	calls int
}

func (a *fakeAllocator) Allocate(context.Context) (websocket.Endpoint, error) {
	a.mu.Lock()
	a.calls++
	a.mu.Unlock()
	return websocket.Endpoint{URL: "wss://probe.invalid/ws?connection_id=x"}, nil
}

// connectWithFake builds an ackSession whose transport is the fake, without
// real networking: the dialer seam is replaced.
func connectWithFake(t *testing.T, transport *fakeTransport, handle func(context.Context, []byte) error) *ackSession {
	t.Helper()
	session := newAckSession(&fakeAllocator{}, nil, handle)
	session.dialer = func(*http.Client) websocket.Dialer {
		return websocket.DialerFunc(func(context.Context, string, websocket.DialOptions, websocket.TransportCallbacks) (websocket.Transport, error) {
			return transport, nil
		})
	}
	if err := session.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Disconnect(context.Background()) })
	return session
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

// TestAckSessionAcksAfterSuccessfulHandling is the B2 guard: a delivered event
// is acked exactly once, with the frame's seqId, AFTER the handler returned.
func TestAckSessionAcksAfterSuccessfulHandling(t *testing.T) {
	transport := &fakeTransport{}
	handled := 0
	session := connectWithFake(t, transport, func(_ context.Context, wire []byte) error {
		payload, ok := infoflowDataPayload(wire)
		if !ok {
			return nil
		}
		handled++
		if string(payload) != `{"a":1}` {
			t.Fatalf("payload = %s", payload)
		}
		if seqs := transport.ackSeqIDs(t); len(seqs) != 0 {
			t.Fatalf("ack written before the handler returned: %v", seqs)
		}
		return nil
	})
	session.dispatch(context.Background(), eventFrame(t, 42, `{"a":1}`))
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
	session := connectWithFake(t, transport, func(context.Context, []byte) error {
		calls++
		return errors.New("db unavailable")
	})
	session.dispatch(context.Background(), eventFrame(t, 7, `{"a":2}`))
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
	session := connectWithFake(t, transport, func(context.Context, []byte) error {
		attempts++
		if attempts == 1 {
			return errors.New("transient")
		}
		return nil
	})
	wire := eventFrame(t, 9, `{"a":3}`)
	session.dispatch(context.Background(), wire)
	session.dispatch(context.Background(), wire)
	if seqs := transport.ackSeqIDs(t); len(seqs) != 1 || seqs[0] != 9 {
		t.Fatalf("acks = %v, want exactly one ack for the retried frame", seqs)
	}
}

// TestConnectorLeavesFailedFrameUnacked is the B2 guard on the production
// wiring (openAckSession → ackSession.dispatch): when the inbound handler fails,
// the frame is never acked; the platform's redelivery of the same frame is acked
// exactly once handling succeeds.
func TestConnectorLeavesFailedFrameUnacked(t *testing.T) {
	transport := &fakeTransport{}
	attempts := 0
	var session *ackSession
	connector := &wsConnector{
		appKey:    "k",
		appSecret: "s",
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
	// Keep the SDK allocator as the seam (fake) and replace only the dial.
	session.allocator = &fakeAllocator{}
	session.dialer = fakeDialer(transport)
	if err := session.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = session.Disconnect(context.Background()) }()
	wire := eventFrame(t, 11, `{"a":4}`)
	// production dispatch = handle (the connector's onEvent → infoflowDataPayload
	// filter → adapter handler), then ack only when handle returned nil.
	session.dispatch(context.Background(), wire)
	if seqs := transport.ackSeqIDs(t); len(seqs) != 0 {
		t.Fatalf("a failed frame must not be acked, got %v", seqs)
	}
	session.dispatch(context.Background(), wire)
	if seqs := transport.ackSeqIDs(t); len(seqs) != 1 || seqs[0] != 11 {
		t.Fatalf("acks = %v, want exactly one ack for seq 11 after the retry", seqs)
	}
	if attempts != 2 {
		t.Fatalf("delivery attempts = %d, want 2", attempts)
	}
}

// fakeDialer replaces the real dialer so the session talks to memory.
func fakeDialer(transport websocket.Transport) func(*http.Client) websocket.Dialer {
	return func(*http.Client) websocket.Dialer {
		return websocket.DialerFunc(func(context.Context, string, websocket.DialOptions, websocket.TransportCallbacks) (websocket.Transport, error) {
			return transport, nil
		})
	}
}

// TestValidateCredentialsRejectsBadSecret is the B1 guard: the install-time
// probe must hit the token endpoint and refuse a rejected credential pair.
func TestValidateCredentialsRejectsBadSecret(t *testing.T) {
	var tokenCalls, sendCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/app_access_token":
			tokenCalls++
			w.WriteHeader(http.StatusUnauthorized)
		case pathSendSingle, pathSendGroup:
			sendCalls++
		}
	}))
	defer srv.Close()
	err := NewClient(srv.Client(), srv.URL).ValidateCredentials(context.Background(), "key", "wrong")
	if !errors.Is(err, ErrCredentialValidation) {
		t.Fatalf("err = %v, want ErrCredentialValidation", err)
	}
	if tokenCalls != 1 {
		t.Fatalf("token calls = %d, want exactly one probe", tokenCalls)
	}
	if sendCalls != 0 {
		t.Fatalf("credential probe must not send messages, send calls = %d", sendCalls)
	}
}

func TestValidateCredentialsRejectsBusinessFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":"ok","data":{"errcode":40001,"errmsg":"invalid app secret"}}`))
	}))
	defer srv.Close()
	err := NewClient(srv.Client(), srv.URL).ValidateCredentials(context.Background(), "key", "wrong")
	if !errors.Is(err, ErrCredentialValidation) {
		t.Fatalf("err = %v, want ErrCredentialValidation", err)
	}
}

func TestValidateCredentialsAcceptsGoodPairAndCachesToken(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/app_access_token" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		calls++
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode token body: %v", err)
		}
		if body["app_key"] != "key" || len(body["app_secret"]) != 32 {
			t.Fatalf("token body = %v, want app_key and an md5 digest", body)
		}
		_, _ = w.Write([]byte(`{"code":"ok","data":{"errcode":0,"errmsg":"ok","app_access_token":"tok","expire":7200}}`))
	}))
	defer srv.Close()
	client := NewClient(srv.Client(), srv.URL)
	if err := client.ValidateCredentials(context.Background(), "key", "secret"); err != nil {
		t.Fatalf("validate: %v", err)
	}
	token, err := client.accessToken(context.Background(), "key", "secret")
	if err != nil || token != "tok" {
		t.Fatalf("token = %q err = %v", token, err)
	}
	if calls != 1 {
		t.Fatalf("token calls = %d, want the probe's token reused", calls)
	}
	if err := client.ValidateCredentials(context.Background(), "", ""); !errors.Is(err, ErrCredentialValidation) {
		t.Fatalf("empty credentials err = %v", err)
	}
}

// TestGroupSendWireKeepsPreSDKFields pins the pre-SDK group body: top-level
// numeric agentid, header keys and an explicit AT atall:false.
func TestGroupSendWireKeepsPreSDKFields(t *testing.T) {
	body, err := groupSendBody(infoflowSendTarget{ChatType: "group", ChatID: "12572761", MentionUserID: "4100104388"}, "8682", "hi", msgTypeMD)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := body.payload()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		AgentID float64 `json:"agentid"`
		Message struct {
			Header map[string]any   `json:"header"`
			Body   []map[string]any `json:"body"`
		} `json:"message"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.AgentID != 8682 {
		t.Fatalf("group agentid = %v, want the numeric app id (pre-SDK behavior)", wire.AgentID)
	}
	for key, want := range map[string]any{"toid": float64(12572761), "totype": "GROUP", "msgtype": "MD", "role": "robot"} {
		if wire.Message.Header[key] != want {
			t.Fatalf("header.%s = %v, want %v", key, wire.Message.Header[key], want)
		}
	}
	if _, ok := wire.Message.Header["clientmsgid"]; !ok {
		t.Fatal("header must carry clientmsgid")
	}
	if len(wire.Message.Body) != 2 {
		t.Fatalf("body = %v, want AT + MD", wire.Message.Body)
	}
	at := wire.Message.Body[0]
	if at["type"] != "AT" || at["atall"] != false {
		t.Fatalf("AT element = %v, want explicit atall:false", at)
	}
	if users, _ := at["atuserids"].([]any); len(users) != 1 || users[0] != "4100104388" {
		t.Fatalf("atuserids = %v", at["atuserids"])
	}
	if wire.Message.Body[1]["type"] != "MD" || wire.Message.Body[1]["content"] != "hi" {
		t.Fatalf("MD element = %v", wire.Message.Body[1])
	}
}

// TestGroupSendWireBodyHasExactKeys freezes the complete key set so a future
// SDK-shaped refactor cannot silently drop agentid/atall again.
func TestGroupSendWireBodyHasExactKeys(t *testing.T) {
	body, err := groupSendBody(infoflowSendTarget{ChatType: "group", ChatID: "123"}, "8682", "hi", msgTypeText)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := body.payload()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(raw); !strings.HasPrefix(got, `{"agentid":8682,"message":{"body":[`) {
		t.Fatalf("group body = %s", got)
	}
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	if len(generic) != 2 || generic["agentid"] != float64(8682) {
		t.Fatalf("group body keys = %v", generic)
	}
}

// TestUserSendWireKeepsAgentID pins the pre-SDK single-chat body, including the
// chat-id fallback for an unset agent id.
func TestUserSendWireKeepsAgentID(t *testing.T) {
	t.Run("configured", func(t *testing.T) {
		raw, err := json.Marshal(infosdkUserSend{ToUser: "u1", AgentID: "8682", Text: "hi"}.payload())
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]any
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatal(err)
		}
		if wire["agentid"] != "8682" || wire["touser"] != "u1" || wire["msgtype"] != "text" {
			t.Fatalf("single-chat body = %s", raw)
		}
		text, _ := wire["text"].(map[string]any)
		if text["content"] != "hi" {
			t.Fatalf("text content = %v", wire["text"])
		}
	})
	// The sender's pre-SDK fallback: no configured agent id ⇒ the chat id.
	raw, err := json.Marshal((&sender{agentID: ""}).p2pBody("chat-42", "u1", "hi").payload())
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if wire["agentid"] != "chat-42" {
		t.Fatalf("unset agent id must fall back to the chat id, body = %s", raw)
	}
}
