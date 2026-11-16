package infoflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk/bot/im"
)

// This file owns the EXACT JSON bodies the adapter posts. The SDK's typed send
// APIs silently drop wire keys the pre-SDK adapter sent (a top-level agentid on
// both routes, an explicit atall:false on the AT element), so the bodies are
// assembled here, byte-for-byte like the pre-SDK buildSendBody/groupEnvelope,
// and sent through the SDK transport (auth, retry-free POST, error typing).
// sdk_wire_test.go pins the resulting JSON so a future change cannot alter it.

// infosdkGroupSend is one group send in the adapter's wire shape.
type infosdkGroupSend struct {
	AgentID string
	ToID    int64
	MsgType infoflowMsgType
	Body    []im.GroupBody
}

// infosdkUserSend is one 1:1 send in the adapter's wire shape.
type infosdkUserSend struct {
	ToUser  string
	AgentID string
	Text    string
}

// groupPayload renders the pre-SDK group envelope:
// {agentid, message:{header:{toid,totype,msgtype,clientmsgid,role}, body:[...]}}.
// agentid is a JSON number (the pre-SDK code converted it with ParseInt and
// rejected non-numeric values), and the AT element carries atall:false.
func (s infosdkGroupSend) payload() (map[string]any, error) {
	agentID, err := strconv.ParseInt(strings.TrimSpace(s.AgentID), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("infoflow: agent id %q is not numeric: %w", s.AgentID, err)
	}

	if s.ToID <= 0 {
		return nil, errors.New("infoflow: group id must be positive")
	}
	body := make([]any, 0, len(s.Body))
	for _, element := range s.Body {
		event, err := groupElementBody(element)
		if err != nil {
			return nil, err
		}
		body = append(body, event)
	}
	return map[string]any{
		"agentid": agentID,
		"message": map[string]any{
			"header": map[string]any{
				"toid":        s.ToID,
				"totype":      "GROUP",
				"msgtype":     string(s.MsgType),
				"clientmsgid": time.Now().UnixMilli(),
				"role":        "robot",
			},
			"body": body,
		},
	}, nil
}

// groupElementBody renders one body element in the pre-SDK key set: the AT
// element always carries atall (explicit false when only users are named), the
// TEXT/MD element carries exactly type+content.
func groupElementBody(element im.GroupBody) (map[string]any, error) {
	switch element.Type {
	case "AT":
		users := element.AtUserIDs
		if users == nil {
			users = []string{}
		}
		out := map[string]any{"type": "AT", "atall": element.AtAll, "atuserids": users}
		if len(element.AtAgentIDs) > 0 {
			out["atagentids"] = element.AtAgentIDs
		}
		return out, nil
	case "TEXT", "MD":
		return map[string]any{"type": element.Type, "content": element.Content}, nil
	default:
		return nil, fmt.Errorf("infoflow: unsupported group body element %q", element.Type)
	}
}

// userPayload renders the pre-SDK 1:1 body:
// {touser, msgtype:"text", agentid, text:{content}}. agentid falls back to the
// chat id exactly like the pre-SDK buildSendBody did.
func (s infosdkUserSend) payload() map[string]any {
	agent := s.AgentID
	return map[string]any{
		"touser":  s.ToUser,
		"msgtype": "text",
		"agentid": agent,
		"text":    map[string]any{"content": s.Text},
	}
}

// marshalBody encodes a rendered body exactly as it goes on the wire.
func marshalBody(payload map[string]any) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("infoflow: marshal send body: %w", err)
	}
	return raw, nil
}

// infosdkGroupMembers is the member-list request in the adapter's wire shape.
type infosdkGroupMembers struct {
	GroupID string
}

// parse returns the numeric group id. A non-numeric id is an explicit error so
// the resolver logs it instead of silently treating the group as "no members"
// (pre-SDK behavior accepted only numeric ids too).
func (r infosdkGroupMembers) parse() (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(r.GroupID), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("infoflow: group id %q is not numeric: %w", r.GroupID, err)
	}
	return id, nil
}

// groupSendBody is the SDK-free assembly shared by production and tests: it
// resolves the destination and returns the wire request the SDK will marshal.
func groupSendBody(target infoflowSendTarget, agentID, text string, msgType infoflowMsgType) (infosdkGroupSend, error) {
	if target.ChatID == "" {
		return infosdkGroupSend{}, errors.New("infoflow: group send missing group id")
	}
	toID, err := strconv.ParseInt(target.ChatID, 10, 64)
	if err != nil {
		return infosdkGroupSend{}, fmt.Errorf("infoflow: group id %q is not numeric: %w", target.ChatID, err)
	}
	if agentID != "" {
		if _, err := strconv.ParseInt(agentID, 10, 64); err != nil {
			return infosdkGroupSend{}, fmt.Errorf("infoflow: agent id %q is not numeric: %w", agentID, err)
		}
	}
	if msgType == "" {
		msgType = msgTypeText
	}
	// Address the reply to the person who asked: an AT element ahead of the text
	// (a plain TEXT-only body when there is no mention target, so a legacy
	// binding never regresses into a broken send). atElement sets atall:false:
	// a named-user AT with atall omitted is not the pre-SDK wire (N109 W2).
	body := []im.GroupBody{}
	if mention := strings.TrimSpace(target.MentionUserID); mention != "" {
		body = append(body, atElement(mention))
	}
	// The element type follows the header msgtype: a body containing a markdown
	// element requires msgtype=MD (the gateway rejects a mismatch).
	body = append(body, im.GroupBody{Type: string(msgType), Content: text})
	return infosdkGroupSend{AgentID: agentID, ToID: toID, MsgType: msgType, Body: body}, nil
}
