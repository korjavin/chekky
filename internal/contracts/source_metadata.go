package contracts

import "encoding/json"

// SourceMetadata is a private, immutable capture snapshot, deliberately outside
// Source: it must never enter blob journal fingerprints or inference inputs.
// A missing row means historical unknown, not permission to enrich it later.
type SourceMetadata struct {
	SenderKind    string         `json:"sender_kind"` // user, chat, unknown
	SenderUserID  *int64         `json:"sender_user_id"`
	SenderName    *string        `json:"sender_name"`
	RawFrom       *UserSnapshot  `json:"raw_from"`
	SenderChat    *ChatSnapshot  `json:"sender_chat"`
	ForwardOrigin *ForwardOrigin `json:"forward_origin"`
}

// Pointer fields preserve absent/null values without manufacturing zero IDs or
// empty profile fields. Only this provenance subset of Telegram User is retained.
type UserSnapshot struct {
	ID        *int64  `json:"id"`
	IsBot     bool    `json:"is_bot,omitempty"`
	FirstName *string `json:"first_name"`
	LastName  *string `json:"last_name"`
	Username  *string `json:"username"`
}

type ChatSnapshot struct {
	ID       *int64  `json:"id"`
	Type     string  `json:"type"`
	Title    *string `json:"title"`
	Username *string `json:"username"`
}

// ForwardOrigin is the typed MessageOrigin union's provenance subset. Type is
// user, hidden_user, chat, channel, or unknown; Date is original Unix seconds,
// independent of Source.ReceivedAt (message.date) and any receipt printed date.
// Unknown future variants retain only their date, never untyped/raw content.
type ForwardOrigin struct {
	Type            string        `json:"type"`
	Date            *int64        `json:"date"`
	SenderUser      *UserSnapshot `json:"sender_user,omitempty"`
	SenderUserName  *string       `json:"sender_user_name,omitempty"`
	SenderChat      *ChatSnapshot `json:"sender_chat,omitempty"`
	Chat            *ChatSnapshot `json:"chat,omitempty"`
	MessageID       *int64        `json:"message_id,omitempty"`
	AuthorSignature *string       `json:"author_signature,omitempty"`
}

// Decode the discriminator first: a future variant may reuse field names with
// different types. Its opaque payload must not prevent saving the attachment.
func (f *ForwardOrigin) UnmarshalJSON(data []byte) error {
	var header struct {
		Type json.RawMessage `json:"type"`
		Date json.RawMessage `json:"date"`
	}
	*f = ForwardOrigin{Type: "unknown"}
	if err := json.Unmarshal(data, &header); err != nil {
		return nil // metadata shape must not poison an otherwise usable batch
	}
	var date *int64
	if err := json.Unmarshal(header.Date, &date); err != nil {
		date = nil // future date representations are explicitly unknown
	}
	f.Date = date
	var kind string
	if err := json.Unmarshal(header.Type, &kind); err != nil {
		return nil
	}
	switch kind {
	case "user", "hidden_user", "chat", "channel":
		type plain ForwardOrigin
		var decoded plain
		if err := json.Unmarshal(data, &decoded); err != nil {
			return nil // changed known-variant shape also stays explicitly unknown
		}
		origin := ForwardOrigin(decoded)
		*f = *CaptureSourceMetadata(nil, nil, &origin).ForwardOrigin
	}
	return nil
}

// CaptureSourceMetadata projects only the current union variant. sender_chat
// takes precedence over Telegram's compatibility fake from user. No lookups.
func CaptureSourceMetadata(from *UserSnapshot, chat *ChatSnapshot, origin *ForwardOrigin) SourceMetadata {
	m := SourceMetadata{SenderKind: "unknown", RawFrom: from, SenderChat: chat}
	if chat != nil {
		m.SenderKind, m.SenderName = "chat", chat.Title
	} else if from != nil {
		if from.ID != nil && *from.ID > 0 {
			m.SenderKind, m.SenderUserID = "user", from.ID
		}
		if from.FirstName != nil {
			name := *from.FirstName
			if from.LastName != nil && *from.LastName != "" {
				name += " " + *from.LastName
			}
			m.SenderName = &name
		}
	}
	if origin != nil {
		f := &ForwardOrigin{Type: origin.Type, Date: origin.Date}
		switch origin.Type {
		case "user":
			f.SenderUser = origin.SenderUser
		case "hidden_user":
			f.SenderUserName = origin.SenderUserName
		case "chat":
			f.SenderChat, f.AuthorSignature = origin.SenderChat, origin.AuthorSignature
		case "channel":
			f.Chat, f.MessageID, f.AuthorSignature = origin.Chat, origin.MessageID, origin.AuthorSignature
		default:
			f.Type = "unknown"
		}
		m.ForwardOrigin = f
	}
	return m
}
