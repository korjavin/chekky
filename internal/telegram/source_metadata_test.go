package telegram

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
		{name: "future_origin_date_shape", extra: `"forward_origin":{"type":"future_variant","date":{"future":"date"}}`, origin: &contracts.ForwardOrigin{Type: "unknown"}},
		{name: "known_origin_new_field_shape", extra: `"forward_origin":{"type":"user","date":1700000000,"sender_user":{"id":42,"first_name":"Original"},"chat":"new shape"}`, origin: &contracts.ForwardOrigin{Type: "unknown", Date: date}},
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

func TestForwardOriginShapeChangesDoNotPoisonUpdatesBatch(t *testing.T) {
	// Exercise the real HTTP client decoder: a single bad origin used to reject
	// the entire batch before ingress could discard an unauthorized message.
	origins := []string{
		`{"type":"future","date":"new date"}`,
		`{"type":"future","date":1.5}`,
		`{"type":"future","date":{"new":"date"}}`,
		`{"type":"user","date":1700000000,"sender_user":{"id":42},"message_id":{"new":"shape"}}`,
		`{"type":"channel","date":"new date","chat":{"id":-2,"type":"channel"},"message_id":3}`,
		`{"type":{"new":"shape"},"date":1}`,
	}
	for n, origin := range origins {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/bot123:synthetic/getUpdates" {
					t.Error("unexpected request")
				}
				fmt.Fprintf(w, `{"ok":true,"result":[{"update_id":100,"message":{"message_id":10,"date":1793650000,"chat":{"id":-999,"type":"supergroup"},"from":{"id":42,"first_name":"Unauthorized"},"forward_origin":%s,%s}},{"update_id":101,"message":{"message_id":11,"date":1793650000,"chat":{"id":-100123,"type":"supergroup"},"forward_origin":%s,%s}}]}`, origin, photoFixture, origin, photoFixture)
			}))
			defer server.Close()
			client := NewClient("123:synthetic")
			client.baseURL = server.URL
			ctx := context.Background()
			updates, err := client.Updates(ctx, 0)
			if err != nil || len(updates) != 2 {
				t.Fatal("origin shape poisoned batch", err)
			}
			p, db := testPoller(t, t.TempDir())
			for i, update := range updates {
				offset := int64(0)
				if i > 0 {
					offset = updates[i-1].UpdateID + 1
				}
				if err := p.Ingress.Accept(ctx, offset, update); err != nil {
					t.Fatal(err)
				}
			}
			sources, err := db.Sources(ctx)
			if err != nil || len(sources) != 1 || sources[0].Key.ChatID != -100123 {
				t.Fatal("batch failed allowlist/capture")
			}
			metadata, err := db.SourceMetadata(ctx, sources[0].ID)
			if err != nil || metadata.ForwardOrigin == nil || metadata.ForwardOrigin.Type != "unknown" {
				t.Fatal("bad origin not explicitly unknown", err)
			}
			if n == 3 || n == 5 {
				wantDate := int64(1700000000)
				if n == 5 {
					wantDate = 1
				}
				if metadata.ForwardOrigin.Date == nil || *metadata.ForwardOrigin.Date != wantDate {
					t.Fatal("known int64 date lost")
				}
			} else if metadata.ForwardOrigin.Date != nil {
				t.Fatal("future date fabricated")
			}
			if offset, _ := db.TelegramOffset(ctx); offset != 102 {
				t.Fatal("batch did not advance")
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
