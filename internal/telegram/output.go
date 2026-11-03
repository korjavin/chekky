package telegram

import (
	"context"
	"errors"
	"time"

	"github.com/korjavin/chekky/internal/notifications"
)

// OutputStatus is an operator-only delivery outcome, never receipt data.
type OutputStatus string

const (
	OutputSent      OutputStatus = "sent"
	OutputRetryable OutputStatus = "retryable"
	OutputRejected  OutputStatus = "rejected"
	OutputAmbiguous OutputStatus = "ambiguous"
)

// OutputOutcome contains only bounded local diagnostic codes. A text request
// with an uncertain response is ambiguous, including transport timeout, 5xx,
// cancellation after starting the call, and malformed success. Never blindly
// resend it. RetryAfter is advisory for .7; Sender never retries or writes a
// ledger. Reaction retries are idempotent and cannot change source/result data.
type OutputOutcome struct {
	Status     OutputStatus
	Code       string
	RetryAfter time.Duration
	MessageID  int64
}

// Sender uses Client's fixed hosted endpoint, redacted errors, bounded reads,
// timeout and no-redirect policy. NewSender does not accept an output URL.
// Send(ctx, action, CURRENT Gate) performs at most one getChat plus one output
// call; it checks authorization immediately before EACH network call, including
// a current group/type check from getChat before output. Gate implementations
// must safely reflect revocation (including concurrent configuration changes).
// Snapshot chat metadata never substitutes for current Gate authorization.
type Sender struct{ client *Client }

func NewSender(client *Client) *Sender { return &Sender{client: client} }

// Telegram fixtures/contracts verified against the official Bot API:
// https://core.telegram.org/bots/api#sendmessage (Message result, no parse_mode)
// https://core.telegram.org/bots/api#replyparameters (must retain source reply)
// https://core.telegram.org/bots/api#setmessagereaction (one emoji/empty clear;
// albums target the first non-deleted message)
// https://core.telegram.org/bots/api#reactiontypeemoji (exact ✍ and 👍)
// https://core.telegram.org/bots/api#chatfullinfo (omitted reactions means all)
// https://core.telegram.org/bots/api#making-requests and #responseparameters
// (ok/error_code, retry_after). No raw description is propagated.
func (s *Sender) Send(ctx context.Context, action notifications.Action, gate Gate) OutputOutcome {
	if s == nil || s.client == nil || !action.Valid() {
		return OutputOutcome{Status: OutputRejected, Code: "invalid_action"}
	}
	if ctx.Err() != nil {
		return OutputOutcome{Status: OutputRetryable, Code: "cancelled_before_output"}
	}
	var chat struct {
		ID                 int64                        `json:"id"`
		Type               string                       `json:"type"`
		AvailableReactions []notifications.ReactionType `json:"available_reactions"`
	}
	if !allowed(gate, action.ChatID, action.ChatType) {
		return OutputOutcome{Status: OutputRejected, Code: "unauthorized"}
	}
	err := s.client.call(ctx, "getChat", struct {
		ChatID int64 `json:"chat_id"`
	}{action.ChatID}, &chat)
	if err != nil {
		return outputFailure(err, false, false)
	}
	if chat.ID != action.ChatID || chat.ID >= 0 || (chat.Type != "group" && chat.Type != "supergroup") {
		return OutputOutcome{Status: OutputRejected, Code: "chat_mismatch"}
	}
	if action.Kind == notifications.Reaction && action.Emoji != "" && chat.AvailableReactions != nil {
		permitted := false
		for _, reaction := range chat.AvailableReactions {
			if reaction.Type == "emoji" && reaction.Emoji == action.Emoji {
				permitted = true
				break
			}
		}
		if !permitted {
			return OutputOutcome{Status: OutputRejected, Code: "reaction_unavailable"}
		}
	}
	if ctx.Err() != nil {
		return OutputOutcome{Status: OutputRetryable, Code: "cancelled_before_output"}
	}
	if action.Kind == notifications.Reply {
		request := struct {
			ChatID int64  `json:"chat_id"`
			Text   string `json:"text"`
			Reply  struct {
				MessageID         int64 `json:"message_id"`
				AllowWithoutReply bool  `json:"allow_sending_without_reply"`
			} `json:"reply_parameters"`
			LinkPreview struct {
				Disabled bool `json:"is_disabled"`
			} `json:"link_preview_options"`
		}{ChatID: action.ChatID, Text: action.Text}
		request.Reply.MessageID = action.MessageID
		request.LinkPreview.Disabled = true
		var sent Message
		if !allowed(gate, chat.ID, chat.Type) {
			return OutputOutcome{Status: OutputRejected, Code: "unauthorized"}
		}
		err = s.client.call(ctx, "sendMessage", request, &sent)
		if err != nil {
			return outputFailure(err, true, false)
		}
		if sent.MessageID <= 0 || sent.Chat.ID != chat.ID || sent.Chat.Type != chat.Type {
			return OutputOutcome{Status: OutputAmbiguous, Code: "invalid_output_response"}
		}
		return OutputOutcome{Status: OutputSent, Code: "sent", MessageID: sent.MessageID}
	}
	request := struct {
		ChatID    int64                        `json:"chat_id"`
		MessageID int64                        `json:"message_id"`
		Reaction  []notifications.ReactionType `json:"reaction"`
	}{ChatID: action.ChatID, MessageID: action.MessageID, Reaction: []notifications.ReactionType{}}
	if action.Emoji != "" {
		request.Reaction = append(request.Reaction, notifications.ReactionType{Type: "emoji", Emoji: action.Emoji})
	}
	var success bool
	if !allowed(gate, chat.ID, chat.Type) {
		return OutputOutcome{Status: OutputRejected, Code: "unauthorized"}
	}
	err = s.client.call(ctx, "setMessageReaction", request, &success)
	if err != nil {
		return outputFailure(err, true, true)
	}
	if !success {
		return OutputOutcome{Status: OutputRetryable, Code: "invalid_output_response"}
	}
	return OutputOutcome{Status: OutputSent, Code: "sent"}
}

func outputFailure(err error, attempted, reaction bool) OutputOutcome {
	if errors.Is(err, ErrAuth) || errors.Is(err, ErrConflict) {
		return OutputOutcome{Status: OutputRejected, Code: "api_authorization_or_conflict"}
	}
	var api *apiError
	if errors.As(err, &api) {
		if api.code == 429 {
			return OutputOutcome{Status: OutputRetryable, Code: "rate_limited", RetryAfter: api.retryAfter}
		}
		if api.code >= 400 && api.code < 500 {
			return OutputOutcome{Status: OutputRejected, Code: "api_rejected"}
		}
	}
	if attempted && !reaction {
		return OutputOutcome{Status: OutputAmbiguous, Code: "text_delivery_unknown"}
	}
	return OutputOutcome{Status: OutputRetryable, Code: "output_unavailable"}
}
