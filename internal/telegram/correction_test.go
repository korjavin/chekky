package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func humanUpdate(t *testing.T, id, author, date int64, extra string) Update {
	t.Helper()
	u := fixtureUpdate(t, id, id, fmt.Sprintf(`"from":{"id":%d,"is_bot":false,"first_name":"Synthetic"},%s`, author, extra))
	if date > 0 {
		u.Message.Date = date
	}
	return u
}

func intake(t *testing.T, i *Ingress, u Update) {
	t.Helper()
	offset, err := i.Store.TelegramOffset(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err = i.Accept(context.Background(), offset, u); err != nil {
		t.Fatal(err)
	}
	if offset, err = i.Store.TelegramOffset(context.Background()); err != nil || offset != u.UpdateID+1 {
		t.Fatal("cursor not committed", err)
	}
}

func TestHumanCorrectionRoutingNextMessageSlots(t *testing.T) {
	for _, tc := range []struct {
		name       string
		delta      int64
		before     string
		other      bool
		resolution string
	}{
		{"zero", 0, "", false, "next"}, {"inclusive", 600, "", false, "next"}, {"expired", 601, "", false, "expired"}, {"negative", -1, "", false, "expired"},
		{"other cannot consume", 1, `"text":"other chatter"`, true, "next"},
		{"own nontext consumes", 1, `"sticker":{"file_id":"synthetic"}`, false, "unresolved"},
		{"own chatter consumes", 1, `"text":"спасибо"`, false, "unresolved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, db := testPoller(t, t.TempDir())
			i := p.Ingress
			u := humanUpdate(t, 100, 42, 1793650000, photoFixture)
			intake(t, i, u)
			lastEvent := int64(1)
			if tc.before != "" {
				author := int64(42)
				if tc.other {
					author = 43
				}
				intake(t, i, humanUpdate(t, 101, author, u.Message.Date, tc.before))
				if tc.other || tc.before == `"text":"спасибо"` {
					lastEvent++
				}
			}
			text := humanUpdate(t, 102, 42, u.Message.Date+tc.delta, `"text":"сумма 23,40"`)
			text.Message.Date = u.Message.Date + tc.delta
			intake(t, i, text)
			e, err := db.CorrectionEvent(context.Background(), lastEvent)
			if err != nil || e.Resolution != tc.resolution {
				t.Fatalf("resolution=%s want=%s err=%v", e.Resolution, tc.resolution, err)
			}
			if e.Resolution == "next" && (e.SourceID == nil || e.Message.AuthorUserID != 42 || !e.Message.Date.Equal(uTime(text))) {
				t.Fatal("lost human/time/source")
			}
		})
	}
}

func TestLatestIndependentSourcesAndAlbumAmbiguity(t *testing.T) {
	p, db := testPoller(t, t.TempDir())
	ctx := context.Background()
	for _, u := range []Update{
		humanUpdate(t, 100, 42, 0, photoFixture), humanUpdate(t, 101, 43, 0, photoFixture), humanUpdate(t, 102, 42, 0, photoFixture),
		humanUpdate(t, 103, 43, 0, `"text":"сумма 2"`), humanUpdate(t, 104, 42, 0, `"text":"сумма 3"`),
		humanUpdate(t, 105, 42, 0, `"media_group_id":"multi",`+photoFixture), humanUpdate(t, 106, 42, 0, `"media_group_id":"multi",`+photoFixture), humanUpdate(t, 107, 42, 0, `"text":"сумма 4"`),
	} {
		intake(t, p.Ingress, u)
	}
	for n, want := range []int64{101, 102, 0} {
		e, err := db.CorrectionEvent(ctx, int64(n+1))
		if err != nil {
			t.Fatal(err)
		}
		if want == 0 {
			if e.SourceID != nil || e.Resolution != "ambiguous" {
				t.Fatal("album guessed")
			}
			continue
		}
		s, err := db.Source(ctx, *e.SourceID)
		if err != nil || s.Key.MessageID != want {
			t.Fatal("sender/latest isolation", err)
		}
	}
}

func TestPrivateBotServiceAndRevokedMessagesNeverPersist(t *testing.T) {
	p, db := testPoller(t, t.TempDir())
	ctx := context.Background()
	updates := []Update{
		fixtureUpdate(t, 100, 100, `"from":{"id":77,"is_bot":true},"text":"private"`),
		fixtureUpdate(t, 101, 101, `"from":{"id":77,"is_bot":true},`+photoFixture),
		humanUpdate(t, 102, 42, 0, `"new_chat_members":[{"id":43}],"text":"private"`),
		humanUpdate(t, 103, 42, 0, `"text":"private"`), humanUpdate(t, 104, 42, 0, `"text":"private"`),
		fixtureUpdate(t, 105, 105, `"from":{"id":1087968824,"is_bot":false},"sender_chat":{"id":-100123,"type":"supergroup"},"text":"fake human"`),
	}
	updates[3].Message.Chat.Type = "private"
	updates[4].Message.Chat.ID = -999
	for _, u := range updates {
		intake(t, p.Ingress, u)
	}
	if sources, err := db.Sources(ctx); err != nil || len(sources) != 0 {
		t.Fatal("ignored private source persisted")
	}
	if _, err := db.CorrectionEvent(ctx, 1); err == nil {
		t.Fatal("ignored private text persisted")
	}
	if out, err := db.DueCorrectionOutputs(ctx, 100); err != nil || len(out) != 0 {
		t.Fatal("ignored update created output")
	}
}

func TestImmediateReplyShapeAndAuthenticatedBotIdentity(t *testing.T) {
	// Official Message/getMe shapes: https://core.telegram.org/bots/api#message
	// and #getme. reply_to_message cannot recursively select another source.
	p, db := testPoller(t, t.TempDir())
	p.Ingress.BotUserID = 777
	intake(t, p.Ingress, humanUpdate(t, 100, 42, 0, photoFixture))
	var u Update
	if err := json.Unmarshal([]byte(`{"update_id":101,"message":{"message_id":101,"date":1793650001,"chat":{"id":-100123,"type":"supergroup"},"from":{"id":43,"is_bot":false},"text":"сумма 23,40","reply_to_message":{"message_id":900,"chat":{"id":-100123,"type":"supergroup"},"from":{"id":777,"is_bot":true},"reply_to_message":{"message_id":100,"photo":[]}}}}`), &u); err != nil {
		t.Fatal(err)
	}
	intake(t, p.Ingress, u)
	e, err := db.CorrectionEvent(context.Background(), 1)
	if err != nil || e.SourceID != nil || e.Resolution != "invalid_reply" {
		t.Fatal("nested/unknown reply guessed", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot123:synthetic/getMe" {
			t.Error("wrong identity endpoint")
		}
		io.WriteString(w, `{"ok":true,"result":{"id":777,"is_bot":true,"first_name":"Synthetic","username":"untrusted_name"}}`)
	}))
	defer server.Close()
	c := NewClient("123:synthetic")
	c.baseURL = server.URL
	if id, err := c.BotUserID(context.Background()); err != nil || id != 777 {
		t.Fatal("numeric getMe identity", err)
	}
}

func TestSenderChatCompatibilityBotRetainsCaptureWithoutHumanSlot(t *testing.T) {
	// Telegram sender_chat messages use compatibility fake bot users; they are
	// source provenance, never actual humans. Official #message / #user contract.
	for _, botID := range []int64{1087968824, 136817688} {
		t.Run(fmt.Sprint(botID), func(t *testing.T) {
			p, db := testPoller(t, t.TempDir())
			ctx := context.Background()
			u := fixtureUpdate(t, 100, 100, fmt.Sprintf(`"from":{"id":%d,"is_bot":true},"sender_chat":{"id":-100123,"type":"supergroup"},%s`, botID, photoFixture))
			intake(t, p.Ingress, u)
			sources, err := db.Sources(ctx)
			if err != nil || len(sources) != 1 {
				t.Fatal("sender_chat original lost", err)
			}
			metadata, err := db.SourceMetadata(ctx, sources[0].ID)
			if err != nil || metadata.SenderKind != "chat" || metadata.SenderUserID != nil || metadata.RawFrom == nil || !metadata.RawFrom.IsBot {
				t.Fatal("sender_chat provenance changed", err)
			}
			intake(t, p.Ingress, humanUpdate(t, 101, botID, 0, `"text":"сумма 2"`))
			event, err := db.CorrectionEvent(ctx, 1)
			if err != nil || event.SourceID != nil || event.Resolution != "unresolved" {
				t.Fatal("compatibility fake armed human slot", err)
			}
		})
	}
}

func uTime(u Update) time.Time { return time.Unix(u.Message.Date, 0).UTC() }
