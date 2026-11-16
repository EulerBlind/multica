package infoflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk/bot/im"
)

// infoflowMaxTextRunes bounds ONE outbound text element. The live group-send
// API rejects an oversized payload with errcode 40061 "message text length
// exceed limit" (and 40060 for the whole body); probing the gateway bracketed
// the rejection between 2048 and 2500 characters, so this stays comfortably
// below it. Message text is split on rune boundaries at or under this size.
const infoflowMaxTextRunes = 1500

// infoflowDefaultChunkDelay spaces consecutive batches so the group shows them
// in order; it is a var so tests can zero it out.
var infoflowDefaultChunkDelay = 120 * time.Millisecond

// infoflowSendTarget is the resolved destination for a reply.
type infoflowSendTarget struct {
	ChatType string
	ChatID   string
	SenderID string
	// MentionUserID is the InfoFlow user id to @ mention ahead of a group reply
	// (the person who asked). Empty means a plain group message with no AT.
	MentionUserID string
}

// sender posts replies for one installation.
type sender struct {
	client    *Client
	appKey    string
	appSecret string
	agentID   string
}

// sendText delivers one bounded plain-text message, refreshing the access token
// once on a 401. Permission failures are returned wrapped in
// ErrPermissionNotGranted so the caller can classify them.
//
// Text longer than infoflowMaxTextRunes is split into ordered batches and sent
// sequentially; every batch must succeed or the whole send fails. The @ mention
// rides on the FIRST batch only, so the recipient is notified once (see
// sendChunked).
func (s *sender) sendText(ctx context.Context, target infoflowSendTarget, text string) (string, error) {
	ids, _, err := s.sendChunked(ctx, target, text)
	if err != nil {
		return "", err
	}
	if len(ids) == 0 {
		return "", nil
	}
	return ids[0], nil
}

// sendChunked delivers text as one or more ordered batches and returns each
// batch's id plus an outcome (msgtype used, batches delivered). It is the single
// place length limits are handled: an oversized single request would otherwise
// be rejected outright (errcode 40061) and the reply would silently vanish.
//
// For a GROUP target the body is first normalized for InfoFlow (tables/task
// lists) and, when it still contains markdown, sent as header msgtype=MD with an
// MD element. Markdown send failures fall back to re-sending the SAME content as
// plain TEXT so a rendering mismatch never drops the reply body. The AT mention
// (when present) rides the first batch only.
//
// Delivery accounting (guards the N53 duplicate-send defect):
//   - a batch is DELIVERED only when the gateway returns a success response we
//     can read a message id from; those ids are what we report;
//   - an explicit rejection (40061 length, 40000 permission/param, ...) means
//     NOT delivered ⇒ eligible for re-send;
//   - an UNKNOWN outcome (transport timeout/reset) is also treated as NOT
//     delivered ⇒ re-sent. That is deliberately at-least-once: a duplicate is
//     preferable to a silently missing part of the reply.
//   - the markdown→TEXT fallback re-sends only the un-acked batches
//     (batches[firstFailedIndex:]); already-acked batches are never re-sent.
func (s *sender) sendChunked(ctx context.Context, target infoflowSendTarget, text string) ([]string, infoflowSendOutcome, error) {
	if text == "" {
		return nil, infoflowSendOutcome{}, nil
	}
	// Group replies are normalized once; p2p keeps its raw text (unchanged this
	// round — the single-chat send path is still gated by D1).
	body := text
	useMD := false
	if target.ChatType == "group" {
		body = normalizeForInfoflow(text)
		useMD = containsMarkdown(body)
	}
	msgType := msgTypeText
	if useMD {
		msgType = msgTypeMD
	}
	// The AT element is the only @. Do not also write "@name" into the body:
	// the client renders the AT as the display name, and a text prefix of the
	// account id shows up beside it.
	batches := splitTextChunks(body, infoflowMaxTextRunes)
	ids := make([]string, 0, len(batches))
	for i, batch := range batches {
		batchTarget := target
		if i > 0 {
			batchTarget.MentionUserID = ""
		}
		id, err := s.sendOnce(ctx, batchTarget, batch, msgType)
		if err != nil {
			// Markdown was rejected (bad msgtype, unsupported element, or the
			// gateway refusing MD): re-send THE SAME content as plain TEXT so the
			// reply body is not lost. Only if the TEXT retry also fails does the
			// caller fall back to a visible notice.
			//
			// batches[0:i] were already acked, so the retry starts at the FIRST
			// FAILED batch (batches[i:]) and never re-sends an accepted one — the
			// N53 defect was re-sending from index 0 and duplicating the first
			// batch. The AT is re-attached only when the first batch itself failed
			// (i == 0).
			if msgType == msgTypeMD {
				retryIDs, retryErr := s.sendBatchesAsText(ctx, target, batches[i:], i == 0)
				delivered := append(append([]string(nil), ids...), retryIDs...)
				outcome := infoflowSendOutcome{MsgType: msgTypeText, DeliveredBatches: len(delivered)}
				if retryErr != nil {
					return delivered, outcome, fmt.Errorf("post infoflow reply as markup failed then text retry failed: %w", retryErr)
				}
				return delivered, outcome, nil
			}
			return ids, infoflowSendOutcome{MsgType: msgType, DeliveredBatches: len(ids)}, err
		}
		ids = append(ids, id)
		if i < len(batches)-1 && infoflowDefaultChunkDelay > 0 {
			select {
			case <-ctx.Done():
				return ids, infoflowSendOutcome{MsgType: msgType, DeliveredBatches: len(ids)}, ctx.Err()
			case <-time.After(infoflowDefaultChunkDelay):
			}
		}
	}
	return ids, infoflowSendOutcome{MsgType: msgType, DeliveredBatches: len(ids)}, nil
}

// sendBatchesAsText re-sends a batch list as plain TEXT (the markdown fallback).
// The caller passes ONLY the batches that were not yet acked. attachMention
// decides whether the first element of this sequence keeps the AT: it is true
// only when the sequence starts at the reply's very first batch (the original
// first batch was never delivered); otherwise the AT already landed on an
// earlier batch and must not repeat.
func (s *sender) sendBatchesAsText(ctx context.Context, target infoflowSendTarget, batches []string, attachMention bool) ([]string, error) {
	ids := make([]string, 0, len(batches))
	for i, batch := range batches {
		batchTarget := target
		if i > 0 || !attachMention {
			batchTarget.MentionUserID = ""
		}
		id, err := s.sendOnce(ctx, batchTarget, batch, msgTypeText)
		if err != nil {
			return ids, err
		}
		ids = append(ids, id)
		if i < len(batches)-1 && infoflowDefaultChunkDelay > 0 {
			select {
			case <-ctx.Done():
				return ids, ctx.Err()
			case <-time.After(infoflowDefaultChunkDelay):
			}
		}
	}
	return ids, nil
}

// sendTextOnly posts text as plain TEXT (no markdown detection, no
// normalization, no chunking). The failure fallback uses it so a markdown
// rejection cannot repeat: the notice always goes out as TEXT.
func (s *sender) sendTextOnly(ctx context.Context, target infoflowSendTarget, text string) (string, error) {
	if text == "" {
		return "", nil
	}
	return s.sendOnce(ctx, target, text, msgTypeText)
}

// p2pBody assembles the pre-SDK 1:1 body shape: the recipient, the configured
// agent id (or the chat id when none is configured) and the text.
func (s *sender) p2pBody(chatID, senderID, text string) infosdkUserSend {
	agent := s.agentID
	if agent == "" {
		agent = chatID
	}
	return infosdkUserSend{ToUser: senderID, AgentID: agent, Text: text}
}

// sendOnce posts exactly one message (no chunking) and returns its id.
func (s *sender) sendOnce(ctx context.Context, target infoflowSendTarget, text string, msgType infoflowMsgType) (string, error) {
	if target.ChatType == "p2p" {
		if target.SenderID == "" {
			return "", errors.New("infoflow: 1:1 send missing recipient")
		}
		return s.postUser(ctx, s.p2pBody(target.ChatID, target.SenderID, text))
	}
	body, err := groupSendBody(target, s.agentID, text, msgType)
	if err != nil {
		return "", err
	}
	return s.postGroup(ctx, body)
}

// postGroup sends one assembled group body through the SDK transport, retrying
// once with a fresh access token after a 401 (the SDK does not retry
// authentication failures on its own).
func (s *sender) postGroup(ctx context.Context, body infosdkGroupSend) (string, error) {
	var id string
	err := s.withTokenRetry(ctx, func() error {
		var sendErr error
		id, sendErr = s.client.SendGroupMessage(ctx, s.appKey, s.appSecret, body)
		return sendErr
	})
	return id, err
}

// postUser sends one 1:1 text through the SDK with the same 401 retry.
func (s *sender) postUser(ctx context.Context, body infosdkUserSend) (string, error) {
	var id string
	err := s.withTokenRetry(ctx, func() error {
		var sendErr error
		id, sendErr = s.client.SendUserMessage(ctx, s.appKey, s.appSecret, body)
		return sendErr
	})
	return id, err
}

// withTokenRetry runs one send and, on a 401, drops the SDK's cached token for
// this AppKey and runs it once more.
func (s *sender) withTokenRetry(ctx context.Context, send func() error) error {
	err := send()
	if errors.Is(err, ErrUnauthorized) {
		s.client.Invalidate(s.appKey)
		err = send()
	}
	return err
}

// splitTextChunks splits text into ordered chunks of at most maxRunes runes,
// preferring a line break and then a space so a chunk rarely cuts mid-word. It
// never returns an empty chunk for non-empty input.
func splitTextChunks(text string, maxRunes int) []string {
	if maxRunes <= 0 {
		maxRunes = infoflowMaxTextRunes
	}
	if utf8.RuneCountInString(text) <= maxRunes {
		return []string{text}
	}
	var chunks []string
	remaining := text
	for utf8.RuneCountInString(remaining) > maxRunes {
		cut := runeCutIndex(remaining, maxRunes)
		chunk := remaining[:cut]
		if trimmed := strings.TrimRight(chunk, "\n"); trimmed != "" {
			chunk = trimmed
		}
		chunks = append(chunks, chunk)
		remaining = strings.TrimLeft(remaining[cut:], "\n")
	}
	if remaining != "" {
		chunks = append(chunks, remaining)
	}
	return chunks
}

// runeCutIndex returns the byte index at which to cut s so the head holds at
// most maxRunes runes, backing off to the last line break (preferred) or space
// within the window when one is reasonably close to the end.
func runeCutIndex(s string, maxRunes int) int {
	limit := len(s)
	count := 0
	for i := range s {
		if count == maxRunes {
			limit = i
			break
		}
		count++
	}
	window := s[:limit]
	if idx := strings.LastIndex(window, "\n"); idx > limit/2 {
		return idx + 1
	}
	if idx := strings.LastIndex(window, " "); idx > limit/2 {
		return idx + 1
	}
	return limit
}

// atElement is the "@asker" element that precedes a group reply body. atall is
// always false (the reply never broadcasts) and atuserids carries the asker's
// account id.
func atElement(mention string) im.GroupBody {
	return im.GroupBody{Type: "AT", AtAll: false, AtUserIDs: atUserIDsForMention(mention, nil)}
}

// infoflowMsgType is the element/header type a batch is sent as. The InfoFlow
// group send distinguishes plain text (TEXT) from markdown (MD); the header
// msgtype MUST match the body element type (see the SDK's SendGroupMessage doc:
// a body containing MD requires header msgtype=MD).
type infoflowMsgType string

const (
	msgTypeText infoflowMsgType = "TEXT"
	msgTypeMD   infoflowMsgType = "MD"
)

// infoflowSendOutcome reports how many batches were delivered and whether the
// body went out as markdown or plain text. It exists so the outbound layer can
// log partial delivery (R30) and the msgtype actually used.
type infoflowSendOutcome struct {
	MsgType          infoflowMsgType
	DeliveredBatches int
}
