package infoflow

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // the platform protocol requires an MD5 secret digest
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	infosdk "icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk"
	"icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk/bot/im"
)

// InfoFlow robot send paths, kept as named constants because the tests and
// operational logs refer to them by route.
const (
	pathSendGroup       = "/robot/msg/groupmsgsend"
	pathSendSingle      = "/app/message/send"
	pathGroupMemberList = "/robot/group/memberList"
)

// defaultAPIBase is the InfoFlow OpenAPI host. The mainland cloud is the only
// region the robot send APIs expose, so unlike Feishu there is no
// per-installation region split.
const defaultAPIBase = "https://api.im.baidu.com/api/v1"

// defaultWSGateway is the InfoFlow WebSocket gateway used for the two-phase
// endpoint fetch. The SDK reads the same default.
const defaultWSGateway = "infoflow-open-gateway.baidu.com"

// InfoFlow business error codes the adapter classifies. They arrive inside a
// HTTP 200 envelope as data.errcode, so transport-level retry logic must not
// treat them as success or as a transient network fault.
const (
	// errCodeAPINotAllowed is returned when the application has not been granted
	// the API (observed for POST /app/message/send: 40000 "Api not allowed").
	errCodeAPINotAllowed = 40000
	// errCodeGroupNotFollow is returned when the robot is not a member of the
	// target group (40001 "group not follow").
	errCodeGroupNotFollow = 40001
	// errCodeBodyTooLong / errCodeTextTooLong are the two length rejections the
	// group-send API returns for an oversized message (observed against the
	// live gateway): 40060 "message body length exceed limit" (whole request /
	// body array) and 40061 "message text length exceed limit" (the text run).
	// Both are non-retryable for the SAME payload and must be classified so the
	// outbound path can chunk instead of silently dropping.
	errCodeBodyTooLong = 40060
	errCodeTextTooLong = 40061
)

// ErrPermissionNotGranted marks a business error caused by a missing
// application permission (currently the single-chat send API). Callers surface
// it as a configuration/permission problem instead of retrying, because a retry
// cannot succeed until an operator grants the API in the InfoFlow admin
// console.
var ErrPermissionNotGranted = errors.New("infoflow: application permission not granted")

// ErrUnauthorized is returned on HTTP 401 so the outbound sender can drop the
// cached access token and retry once with a fresh one.
var ErrUnauthorized = errors.New("infoflow: unauthorized (access token expired or invalid)")

// ErrMessageTooLong marks a business rejection caused by an oversized message
// body. The sender chunks text well below the observed limit, so this should be
// rare, but a caller that still sees it must not treat the message as
// undeliverable silently.
var ErrMessageTooLong = errors.New("infoflow: message exceeds the platform length limit")

// classifySDKError maps the SDK's typed errors onto the sentinels the outbound
// path already understands (*BusinessError codes for permission/length, 401 for
// a token that the SDK could not refresh). The original error stays wrapped so
// messages and %w chains are preserved.
func classifySDKError(err error) error {
	if err == nil {
		return nil
	}
	var httpErr *infosdk.HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}
	var bizErr *infosdk.BusinessError
	if errors.As(err, &bizErr) {
		code, convErr := strconv.Atoi(strings.TrimSpace(bizErr.Code))
		if convErr == nil {
			switch code {
			case errCodeAPINotAllowed:
				// 40000 covers several distinct business failures. Only the
				// explicit "Api not allowed" text means the application lacks
				// the permission; "lack param" is a request-shape bug.
				if bizErr.Message == "Api not allowed" {
					return fmt.Errorf("%w: %v", ErrPermissionNotGranted, err)
				}
			case errCodeBodyTooLong, errCodeTextTooLong:
				return fmt.Errorf("%w: %v", ErrMessageTooLong, err)
			}
		}
	}
	return err
}

// IsPermissionNotGranted reports whether err is (or wraps) a missing-API
// permission failure, so the outbound path can classify it as "permission not
// opened" instead of a crash or a retry storm.
func IsPermissionNotGranted(err error) bool {
	return errors.Is(err, ErrPermissionNotGranted)
}

// IsMessageTooLong reports whether err is (or wraps) a length rejection, so the
// outbound path can name the cause instead of hiding it behind a generic error.
func IsMessageTooLong(err error) bool {
	return errors.Is(err, ErrMessageTooLong)
}

// sdkClientFactory builds an SDK client for one (AppKey, AppSecret) pair. It is
// a field so tests can inject a client pointed at a fake gateway.
type sdkClientFactory func(appKey, appSecret string) (*infosdk.Client, error)

// Client is the adapter's handle on the InfoFlow Go SDK: one SDK client per
// AppKey, plus the adapter's own app_access_token cache used by sends and the
// install-time probe. Group member listing still goes through the SDK client,
// which keeps its own token manager (two caches, one token request extra worst
// case — see N111 S4 rationale in implementation.html).
// It is safe for concurrent use.
type Client struct {
	httpClient *http.Client
	apiBase    string
	gateway    string

	newSDK sdkClientFactory

	// tokenMu guards tokens: the per-AppKey app_access_token cache. The SDK
	// cannot be handed an externally minted token and does not expose its own
	// transport, so the adapter mirrors the pre-SDK token cache.
	tokenMu sync.Mutex
	tokens  map[string]cachedToken

	mu      sync.Mutex
	clients map[string]*infosdk.Client
}

// NewClient builds a Client. A nil httpClient uses http.DefaultClient; an empty
// baseURL uses the InfoFlow mainland host.
func NewClient(httpClient *http.Client, baseURL string) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if baseURL == "" {
		baseURL = defaultAPIBase
	}
	baseURL = strings.TrimRight(baseURL, "/")
	return &Client{
		httpClient: httpClient,
		apiBase:    baseURL,
		gateway:    defaultWSGateway,
		newSDK: func(appKey, appSecret string) (*infosdk.Client, error) {
			return infosdk.NewClient(infosdk.Config{
				AppKey:     appKey,
				AppSecret:  appSecret,
				BaseURL:    baseURL,
				HTTPClient: httpClient,
			})
		},
		clients: make(map[string]*infosdk.Client),
		tokens:  make(map[string]cachedToken),
	}
}

// sdk returns the cached SDK client for the credentials, building it on first
// use. The SDK validates non-empty credentials itself.
func (c *Client) sdk(appKey, appSecret string) (*infosdk.Client, error) {
	if appKey == "" || appSecret == "" {
		return nil, errors.New("infoflow: app key and secret are required")
	}
	key := appKey + "\x00" + appSecret
	c.mu.Lock()
	defer c.mu.Unlock()
	if client, ok := c.clients[key]; ok {
		return client, nil
	}
	client, err := c.newSDK(appKey, appSecret)
	if err != nil {
		return nil, fmt.Errorf("infoflow: build sdk client: %w", err)
	}
	c.clients[key] = client
	return client, nil
}

// SendGroupMessage posts one group message and returns the platform message id.
// The body is rendered by sdk_wire.go in the pre-SDK wire shape (top-level
// agentid, AT atall); the SDK's typed SendGroupMessage would drop those keys,
// so the adapter keeps the HTTP edge (see postAuthenticated).
func (c *Client) SendGroupMessage(ctx context.Context, appKey, appSecret string, req infosdkGroupSend) (string, error) {
	payload, err := req.payload()
	if err != nil {
		return "", err
	}
	raw, err := c.postAuthenticated(ctx, appKey, appSecret, pathSendGroup, payload)
	if err != nil {
		return "", err
	}
	return messageIDFromRaw(raw), nil
}

// SendUserMessage posts one single-chat message and returns the platform
// message key. The body keeps the pre-SDK top-level agentid.
func (c *Client) SendUserMessage(ctx context.Context, appKey, appSecret string, req infosdkUserSend) (string, error) {
	payload := req.payload()
	if strings.TrimSpace(req.ToUser) == "" {
		return "", errors.New("infoflow: 1:1 send missing recipient")
	}
	raw, err := c.postAuthenticated(ctx, appKey, appSecret, pathSendSingle, payload)
	if err != nil {
		return "", err
	}
	var resp struct {
		Data struct {
			MessageID   any    `json:"messageid"`
			MessageKey  any    `json:"msgkey"`
			InvalidUser string `json:"invaliduser"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("infoflow: decode single send response: %w", err)
	}
	if resp.Data.InvalidUser != "" {
		return "", fmt.Errorf("infoflow: 1:1 send rejected recipient %q", resp.Data.InvalidUser)
	}
	// Same three-shape compatibility as the group route (W6): a response that
	// carries only messageid, only msgkey, or nests them under data.data all
	// yield the id, and a missing id is an empty string rather than an error.
	return messageIDFromRaw(raw), nil
}

// postAuthenticated posts one adapter-owned body with a cached app token and
// the pre-SDK JSON shape. The SDK's typed send APIs cannot express the
// adapter's wire keys (top-level agentid, atall) and its HTTP transport is not
// exported to external callers, so the adapter keeps the HTTP edge.
func (c *Client) postAuthenticated(ctx context.Context, appKey, appSecret, path string, payload map[string]any) (json.RawMessage, error) {
	token, err := c.accessToken(ctx, appKey, appSecret)
	if err != nil {
		return nil, err
	}
	body, err := marshalBody(payload)
	if err != nil {
		return nil, err
	}
	raw, status, err := c.postJSON(ctx, path, token, body)
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized {
		// Drop the stale token only; the SDK client cache is unrelated.
		c.tokenMu.Lock()
		delete(c.tokens, appKey)
		c.tokenMu.Unlock()
		return nil, fmt.Errorf("%w: %s returned 401", ErrUnauthorized, path)
	}
	if status < 200 || status > 299 {
		return nil, fmt.Errorf("infoflow: %s returned HTTP %d", path, status)
	}
	if err := classifySendStatus(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// postJSON sends one JSON body with the bearer token and returns the raw body
// and HTTP status. A non-2xx status is returned to the caller, never retried.
func (c *Client) postJSON(ctx context.Context, path, token string, body []byte) (json.RawMessage, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase+path, bytes.NewReader(body))
	if err != nil {
		return nil, 0, fmt.Errorf("infoflow: build %s request: %w", path, err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if token != "" {
		// The live gateway has always used the "Bearer-" prefix (no space).
		req.Header.Set("Authorization", "Bearer-"+token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("infoflow: %s request: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("infoflow: read %s response: %w", path, err)
	}
	return raw, resp.StatusCode, nil
}

// classifySendStatus maps a business envelope returned with HTTP 200 onto the
// adapter's sentinels: a non-zero data.errcode (40000 "Api not allowed", 40060,
// 40061) is a send failure, never a success.
func classifySendStatus(raw []byte) error {
	var envelope struct {
		Data struct {
			RawCode json.RawMessage `json:"errcode"`
			ErrMsg  string          `json:"errmsg"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || len(envelope.Data.RawCode) == 0 {
		return nil
	}
	var code int
	if err := json.Unmarshal(envelope.Data.RawCode, &code); err != nil {
		var text string
		if err := json.Unmarshal(envelope.Data.RawCode, &text); err != nil {
			return nil
		}
		parsed, convErr := strconv.Atoi(strings.TrimSpace(text))
		if convErr != nil {
			return nil
		}
		code = parsed
	}
	if code == 0 {
		return nil
	}
	switch code {
	case errCodeAPINotAllowed:
		if envelope.Data.ErrMsg == "Api not allowed" {
			return fmt.Errorf("%w: InfoFlow business request failed (code %d)", ErrPermissionNotGranted, code)
		}
	case errCodeBodyTooLong, errCodeTextTooLong:
		return fmt.Errorf("%w: InfoFlow business request failed (code %d)", ErrMessageTooLong, code)
	}
	return fmt.Errorf("infoflow: send rejected (errcode=%d errmsg=%q)", code, envelope.Data.ErrMsg)
}

// messageIDFromRaw extracts the platform message id from either the nested
// (data.data.messageid) or flat (data.messageid / data.msgkey) response shape,
// exactly like the pre-SDK messageIDFromSendResponse: a missing id is an empty
// string, never an error.
func messageIDFromRaw(raw []byte) string {
	var resp struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.Data == nil {
		return ""
	}
	if nested, ok := resp.Data["data"].(map[string]any); ok {
		if id, ok := nested["messageid"]; ok && id != nil {
			return fmt.Sprint(id)
		}
	}
	if id, ok := resp.Data["messageid"]; ok && id != nil {
		return fmt.Sprint(id)
	}
	if id, ok := resp.Data["msgkey"]; ok && id != nil {
		return fmt.Sprint(id)
	}
	return ""
}

// GroupMemberListRaw posts /robot/group/memberList through the SDK transport
// and returns the raw response envelope for the group-identity resolver.
func (c *Client) GroupMemberListRaw(ctx context.Context, appKey, appSecret, groupID string) ([]byte, error) {
	client, err := c.sdk(appKey, appSecret)
	if err != nil {
		return nil, err
	}
	members := infosdkGroupMembers{GroupID: groupID}
	id, err := members.parse()
	if err != nil {
		return nil, err
	}
	result, err := client.Bot.IM.Group.Members(ctx, im.MemberListRequest{GroupID: id})
	if err != nil {
		return nil, classifySDKError(err)
	}
	return result.RawJSON(), nil
}

// ValidateCredentials proves an AppKey/AppSecret pair by fetching one
// app_access_token. The SDK does not expose its token manager, and its send
// APIs validate the message before authenticating, so the probe is the same
// minimal token POST the pre-SDK AccessToken made. It is the install-time
// check: a rejected pair MUST fail here, otherwise an unusable install is
// written as active.
func (c *Client) ValidateCredentials(ctx context.Context, appKey, appSecret string) error {
	if strings.TrimSpace(appKey) == "" || strings.TrimSpace(appSecret) == "" {
		return fmt.Errorf("%w: app key and secret are required", ErrCredentialValidation)
	}
	c.tokenMu.Lock()
	delete(c.tokens, appKey)
	c.tokenMu.Unlock()
	if _, err := c.accessToken(ctx, appKey, appSecret); err != nil {
		return fmt.Errorf("%w: %v", ErrCredentialValidation, err)
	}
	return nil
}

// cachedToken is one app_access_token and its refresh deadline.
type cachedToken struct {
	token     string
	expiresAt time.Time
}

// accessToken returns the cached token or mints one from
// /auth/app_access_token ({app_key, app_secret: md5hex(secret)}). Any non-ok
// envelope, missing token or 401 is an error.
func (c *Client) accessToken(ctx context.Context, appKey, appSecret string) (string, error) {
	if appKey == "" || appSecret == "" {
		return "", errors.New("infoflow: app key and secret are required")
	}
	c.tokenMu.Lock()
	entry, ok := c.tokens[appKey]
	c.tokenMu.Unlock()
	if ok && time.Now().Before(entry.expiresAt) {
		return entry.token, nil
	}
	digest := md5.Sum([]byte(appSecret)) //nolint:gosec // platform protocol
	body, err := json.Marshal(map[string]string{
		"app_key":    appKey,
		"app_secret": hex.EncodeToString(digest[:]),
	})
	if err != nil {
		return "", fmt.Errorf("infoflow: marshal token request: %w", err)
	}
	raw, status, err := c.postJSON(ctx, "/auth/app_access_token", "", body)
	if err != nil {
		return "", err
	}
	if status == http.StatusUnauthorized {
		return "", fmt.Errorf("%w: token request returned 401", ErrUnauthorized)
	}
	if status < 200 || status > 299 {
		return "", fmt.Errorf("infoflow: token request returned HTTP %d", status)
	}
	var parsed tokenResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("infoflow: decode token response: %w", err)
	}
	if parsed.Code != "" && parsed.Code != "ok" {
		return "", fmt.Errorf("infoflow: token request rejected (code=%s msg=%q)", parsed.Code, parsed.Msg)
	}
	if parsed.Data.ErrCode != nil && *parsed.Data.ErrCode != 0 {
		return "", fmt.Errorf("infoflow: token request rejected (errcode=%d errmsg=%q)", *parsed.Data.ErrCode, parsed.Data.ErrMsg)
	}
	if strings.TrimSpace(parsed.Data.AppAccessToken) == "" || parsed.Data.Expire <= 0 {
		return "", errors.New("infoflow: token response is missing app_access_token")
	}
	// Refresh a minute early so no send races the expiry boundary.
	c.tokenMu.Lock()
	c.tokens[appKey] = cachedToken{
		token:     parsed.Data.AppAccessToken,
		expiresAt: time.Now().Add(time.Duration(parsed.Data.Expire)*time.Second - time.Minute),
	}
	c.tokenMu.Unlock()
	return parsed.Data.AppAccessToken, nil
}

// tokenResponse is the app_access_token envelope the platform returns.
type tokenResponse struct {
	Code string `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		ErrCode        *int   `json:"errcode"`
		ErrMsg         string `json:"errmsg"`
		AppAccessToken string `json:"app_access_token"`
		Expire         int64  `json:"expire"`
	} `json:"data"`
}

// Invalidate drops the cached access token for appKey; it is the adapter's
// escape hatch after a 401.
func (c *Client) Invalidate(appKey string) {
	c.tokenMu.Lock()
	delete(c.tokens, appKey)
	c.tokenMu.Unlock()
}
