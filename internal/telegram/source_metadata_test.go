package telegram

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/storage"
)

func metadataPtr[T any](v T) *T { return &v }

// Entirely synthetic fixtures, verified against the primary contracts:
// https://core.telegram.org/bots/api#message (from may be a compatibility fake)
// https://core.telegram.org/bots/api#user and #chat (optional profile fields)
// https://core.telegram.org/bots/api#messageorigin and its four variants.
// No real identities, private receipts, lookups, or Telegram network calls.
func TestSourceMetadataCaptureUnionAndMessageDate(t *testing.T) {
	user := &contracts.UserSnapshot{ID: metadataPtr(int64(9007199254740993)), FirstName: metadataPtr("Synthetic"), LastName: metadataPtr("Person"), Username: metadataPtr("synthetic_profile")}
	chat := &contracts.ChatSnapshot{ID: metadataPtr(int64(-9007199254740993)), Type: "channel", Title: metadataPtr("Synthetic channel"), Username: metadataPtr("synthetic_channel")}
	date := metadataPtr(int64(1700000000))
	for _, tc := range []struct {
		name, extra string
		from        *contracts.UserSnapshot
		chat        *contracts.ChatSnapshot
		origin      *contracts.ForwardOrigin
	}{
		{name: "user", extra: `"from":{"id":9007199254740993,"is_bot":false,"first_name":"Synthetic","last_name":"Person","username":"synthetic_profile","language_code":"ignored"}`, from: user},
		{name: "missing", extra: `"from":null`},
		{name: "nullable", extra: `"from":{"id":null,"first_name":null,"last_name":"","username":null}`, from: &contracts.UserSnapshot{LastName: metadataPtr("")}},
		{name: "chat_over_fake_user", extra: `"from":{"id":1087968824,"first_name":"Synthetic compatibility"},"sender_chat":{"id":-9007199254740993,"type":"channel","title":"Synthetic channel","username":"synthetic_channel"}`, from: &contracts.UserSnapshot{ID: metadataPtr(int64(1087968824)), FirstName: metadataPtr("Synthetic compatibility")}, chat: chat},
		{name: "anonymous_admin", extra: `"sender_chat":{"id":-100123,"type":"supergroup","title":"Synthetic group"}`, chat: &contracts.ChatSnapshot{ID: metadataPtr(int64(-100123)), Type: "supergroup", Title: metadataPtr("Synthetic group")}},
		{name: "forward_user", extra: `"from":{"id":12,"first_name":"Submitter"},"forward_origin":{"type":"user","date":1700000000,"sender_user":{"id":9007199254740993,"first_name":"Synthetic","last_name":"Person","username":"synthetic_profile"}}`, from: &contracts.UserSnapshot{ID: metadataPtr(int64(12)), FirstName: metadataPtr("Submitter")}, origin: &contracts.ForwardOrigin{Type: "user", Date: date, SenderUser: user}},
		{name: "forward_hidden", extra: `"forward_origin":{"type":"hidden_user","date":1700000000,"sender_user_name":"Synthetic hidden"}`, origin: &contracts.ForwardOrigin{Type: "hidden_user", Date: date, SenderUserName: metadataPtr("Synthetic hidden")}},
		{name: "forward_chat", extra: `"forward_origin":{"type":"chat","date":1700000000,"sender_chat":{"id":-9007199254740993,"type":"channel","title":"Synthetic channel","username":"synthetic_channel"},"author_signature":"Synthetic signature"}`, origin: &contracts.ForwardOrigin{Type: "chat", Date: date, SenderChat: chat, AuthorSignature: metadataPtr("Synthetic signature")}},
		{name: "forward_channel", extra: `"forward_origin":{"type":"channel","date":1700000000,"chat":{"id":-9007199254740993,"type":"channel","title":"Synthetic channel","username":"synthetic_channel"},"message_id":9007199254740995,"author_signature":""}`, origin: &contracts.ForwardOrigin{Type: "channel", Date: date, Chat: chat, MessageID: metadataPtr(int64(9007199254740995)), AuthorSignature: metadataPtr("")}},
		{name: "future_origin", extra: `"forward_origin":{"type":"future_variant","date":1700000000,"sender_user":"opaque future value","sender_chat":123,"private_payload":"must never persist"}`, origin: &contracts.ForwardOrigin{Type: "unknown", Date: date}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			p, db := testPoller(t, dir)
			u := fixtureUpdate(t, 100, 10, tc.extra+","+photoFixture)
			// The historic Telegram timestamp is deliberately far before capture.
			if err := p.Ingress.Accept(ctx, 0, u); err != nil {
				t.Fatal(err)
			}
			source, err := db.SourceByKey(ctx, contracts.SourceKey{ChatID: -100123, MessageID: 10})
			if err != nil {
				t.Fatal(err)
			}
			if !source.ReceivedAt.Equal(time.Unix(1793650000, 0).UTC()) {
				t.Fatal("message.date changed")
			}
			got, err := db.SourceMetadata(ctx, source.ID)
			want := contracts.CaptureSourceMetadata(tc.from, tc.chat, tc.origin)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("capture differs: got %#v want %#v err %v", got, want, err)
			}
			// Check concrete semantics independently of projection.
			if tc.chat != nil && (got.SenderKind != "chat" || got.SenderUserID != nil) {
				t.Fatal("fake from became actual actor")
			}
			if tc.name == "user" && (got.SenderUserID == nil || *got.SenderUserID != 9007199254740993 || *got.SenderName != "Synthetic Person") {
				t.Fatal("user identity/name lost precision")
			}
			if tc.name == "forward_hidden" && (got.SenderUserID != nil || got.ForwardOrigin.SenderUser != nil) {
				t.Fatal("hidden identity invented")
			}
			body, err := json.Marshal(got)
			if err != nil || strings.Contains(string(body), "must never persist") || strings.Contains(string(body), "language_code") {
				t.Fatal("opaque/profile extras retained")
			}
			// Crash after source/inbox/metadata commit, before blob download.
			db.Close()
			p, db = testPoller(t, dir)
			got, err = db.SourceMetadata(ctx, source.ID)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatal("snapshot not durable")
			}
			p.API = stubAPI{original: func(context.Context, string, string, *int64) ([]byte, error) {
				return []byte("synthetic-original"), nil
			}}
			var logs bytes.Buffer
			p.Operator = &logs
			if err := p.CapturePending(ctx); err != nil {
				t.Fatal(err)
			}
			stored, err := p.Blobs.VerifiedSource(ctx, source.Key)
			if err != nil || !stored.ReceivedAt.Equal(source.ReceivedAt) {
				t.Fatal("capture changed message.date")
			}
			got, err = db.SourceMetadata(ctx, source.ID)
			if err != nil || !reflect.DeepEqual(got, want) || logs.Len() != 0 {
				t.Fatal("capture changed/exposed metadata")
			}
			body, _ = json.Marshal(stored)
			if strings.Contains(string(body), "Synthetic") || strings.Contains(string(body), "sender_") {
				t.Fatal("metadata leaked into Source/journal input")
			}
		})
	}
}

func TestIngressSenderIdempotenceAndIdentityConflict(t *testing.T) {
	ctx := context.Background()
	p, db := testPoller(t, t.TempDir())
	u := fixtureUpdate(t, 100, 10, `"from":{"id":9007199254740993,"first_name":"Original","last_name":"Name","username":"original_profile"},`+photoFixture)
	if err := p.Ingress.Accept(ctx, 0, u); err != nil {
		t.Fatal(err)
	}
	source, _ := db.SourceByKey(ctx, contracts.SourceKey{ChatID: -100123, MessageID: 10})
	original, _ := db.SourceMetadata(ctx, source.ID)
	u.Message.From.FirstName, u.Message.From.LastName, u.Message.From.Username = metadataPtr("Changed"), nil, metadataPtr("changed_profile")
	if err := p.Ingress.Accept(ctx, 101, u); err != nil {
		t.Fatal(err)
	}
	got, _ := db.SourceMetadata(ctx, source.ID)
	if !reflect.DeepEqual(got, original) {
		t.Fatal("duplicate replaced original snapshot")
	}
	u.Message.From.ID = metadataPtr(int64(9007199254740995))
	if err := p.Ingress.Accept(ctx, 101, u); !errors.Is(err, storage.ErrTelegramIntentConflict) {
		t.Fatal("changed actor silently accepted", err)
	}
	if offset, _ := db.TelegramOffset(ctx); offset != 101 {
		t.Fatal("conflict advanced cursor")
	}
}

func TestIgnoredUpdatesRetainNoSenderContent(t *testing.T) {
	ctx := context.Background()
	p, db := testPoller(t, t.TempDir())
	for n, extra := range []string{photoFixture, `"text":"unsupported"`, `"document":{"file_id":"x","file_unique_id":"x","mime_type":"text/plain"}`} {
		u := fixtureUpdate(t, int64(n), int64(10+n), `"from":{"id":42,"first_name":"Never retain"},"forward_origin":{"type":"hidden_user","date":1,"sender_user_name":"Never retain"},`+extra)
		if n == 0 {
			u.Message.Chat.ID = -999
		}
		if err := p.Ingress.Accept(ctx, int64(n), u); err != nil {
			t.Fatal(err)
		}
	}
	sources, err := db.Sources(ctx)
	if err != nil || len(sources) != 0 {
		t.Fatal("ignored input persisted")
	}
	if _, err := db.SourceMetadata(ctx, 1); err != sql.ErrNoRows {
		t.Fatal("ignored metadata persisted", err)
	}
	if offset, _ := db.TelegramOffset(ctx); offset != 3 {
		t.Fatal("ignored cursor not advanced")
	}
}
