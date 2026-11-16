package infoflow

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	infosdk "icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk"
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
// SDK's cached access token and retry once with a fresh one.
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
// AppKey plus the SDK's shared token cache (the SDK owns fetching, caching and
// refreshing app_access_token). It is safe for concurrent use.
type Client struct {
	httpClient *http.Client
	apiBase    string
	gateway    string

	newSDK sdkClientFactory
	// validationProbeUser is a synthetic recipient for the install-time
	// credential check; the SDK rejects it locally, so only the token request
	// leaves the process.
	validationProbeUser string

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
		clients:             make(map[string]*infosdk.Client),
		validationProbeUser: "",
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

// SendGroupMessage posts one group message through the SDK and returns the
// platform message id as the adapter's string form.
func (c *Client) SendGroupMessage(ctx context.Context, appKey, appSecret string, req infosdkGroupSend) (string, error) {
	client, err := c.sdk(appKey, appSecret)
	if err != nil {
		return "", err
	}
	result, err := client.Bot.IM.Message.SendGroupMessage(ctx, req.request())
	if err != nil {
		return "", classifySDKError(err)
	}
	if result.MessageID == 0 {
		return "", nil
	}
	return strconv.FormatInt(result.MessageID, 10), nil
}

// SendUserMessage posts one single-chat message through the SDK and returns the
// platform message key as the adapter's string form.
func (c *Client) SendUserMessage(ctx context.Context, appKey, appSecret string, req infosdkUserSend) (string, error) {
	client, err := c.sdk(appKey, appSecret)
	if err != nil {
		return "", err
	}
	result, err := client.Bot.IM.Message.SendUserMessage(ctx, req.request())
	if err != nil {
		return "", classifySDKError(err)
	}
	if result.InvalidUser != "" {
		return "", fmt.Errorf("infoflow: 1:1 send rejected recipient %q", result.InvalidUser)
	}
	if result.MessageKey == 0 {
		return "", nil
	}
	return strconv.FormatInt(result.MessageKey, 10), nil
}

// GroupMemberListRaw posts /robot/group/memberList through the SDK transport
// and returns the raw response envelope for the group-identity resolver.
func (c *Client) GroupMemberListRaw(ctx context.Context, appKey, appSecret, groupID string) ([]byte, error) {
	client, err := c.sdk(appKey, appSecret)
	if err != nil {
		return nil, err
	}
	result, err := client.Bot.IM.Group.Members(ctx, infosdkGroupMembers{GroupID: groupID}.request())
	if err != nil {
		return nil, classifySDKError(err)
	}
	return result.RawJSON(), nil
}

// ValidateCredentials proves an AppKey/AppSecret pair through the SDK by
// fetching one access token. It is the install-time check, so an auth failure
// keeps the ErrCredentialValidation classification the install service relies
// on. The token lands in the SDK's cache and the first send reuses it.
func (c *Client) ValidateCredentials(ctx context.Context, appKey, appSecret string) error {
	client, err := c.sdk(appKey, appSecret)
	if err != nil {
		return err
	}
	// The probe is validated locally by the SDK (blank recipient ⇒ ConfigError
	// before any HTTP call), so the only call it can make is the app token
	// request. Whatever that returns, a token was minted: an AuthError is the
	// only outcome that proves the credentials were rejected.
	if _, err := client.Bot.IM.Message.SendToUser(ctx, c.validationProbeUser, ""); err != nil {
		var authErr *infosdk.AuthError
		if errors.As(err, &authErr) {
			return fmt.Errorf("%w: %v", ErrCredentialValidation, authErr)
		}
	}
	return nil
}

// Invalidate drops the SDK client for appKey so the next call re-authenticates
// from scratch. It is the adapter's escape hatch after a 401 the SDK could not
// refresh.
func (c *Client) Invalidate(appKey string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.clients {
		if strings.HasPrefix(key, appKey+"\x00") {
			delete(c.clients, key)
		}
	}
}
