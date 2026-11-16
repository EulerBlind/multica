package infoflow

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk/bot/im"
)

// This file is the only place the adapter's send targets meet the SDK's typed
// request structs. The adapter keeps its own body assembly (AT element first,
// markdown/text element second) because that is the shape the live gateway
// accepts; the SDK then owns validation, auth and transport. The wire keys the
// SDK can express are mapped field by field, and sdk_wire_test.go pins the
// resulting JSON body so a future SDK change cannot silently alter it.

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

func (s infosdkGroupSend) request() im.SendGroupMessageRequest {
	return im.SendGroupMessageRequest{GroupID: s.ToID, Type: string(s.MsgType), Body: s.Body}
}

func (s infosdkUserSend) request() im.SendUserMessageRequest {
	return im.SendUserMessageRequest{ToUser: s.ToUser, Type: "text", Text: s.Text}
}

// infosdkGroupMembers is the member-list request in the adapter's wire shape.
type infosdkGroupMembers struct {
	GroupID string
}

// request converts the numeric group id; a non-numeric id is passed as 0 so the
// SDK rejects it with a ConfigError instead of the adapter guessing.
func (r infosdkGroupMembers) request() im.MemberListRequest {
	id, _ := strconv.ParseInt(strings.TrimSpace(r.GroupID), 10, 64)
	return im.MemberListRequest{GroupID: id}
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
	// binding never regresses into a broken send).
	body := []im.GroupBody{}
	if mention := strings.TrimSpace(target.MentionUserID); mention != "" {
		body = append(body, atElement(mention))
	}
	// The element type follows the header msgtype: a body containing a markdown
	// element requires msgtype=MD (the gateway rejects a mismatch).
	body = append(body, im.GroupBody{Type: string(msgType), Content: text})
	return infosdkGroupSend{AgentID: agentID, ToID: toID, MsgType: msgType, Body: body}, nil
}

// userRequestPayload renders the exact JSON object the SDK posts for a 1:1 text.
func userRequestPayload(send infosdkUserSend) map[string]any {
	return map[string]any{
		"touser":  send.ToUser,
		"msgtype": "text",
		"text":    map[string]any{"content": send.Text},
	}
}
