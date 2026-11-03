package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/notifications"
)

// Synthetic fixtures follow the current official methods/types cited in
// output.go. Never use credentials, private receipt fixtures or live Telegram.
type outputGate func(int64) bool

func (f outputGate) Allows(id int64) bool { return f(id) }

var outputAllowed = outputGate(func(id int64) bool { return id == -100 })

func outputAction(kind notifications.ActionKind) notifications.Action {
	a := notifications.Action{Kind: kind, ChatID: -100, ChatType: "supergroup", MessageID: 22, SourceID: "source", ResultID: "result"}
	if kind == notifications.Reply {
		a.Text = "Удалось прочитать часть данных: позиций: 2."
	} else {
		a.Emoji = notifications.StoredEmoji
	}
	return notifications.NewAction(a)
}

func outputClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := NewClient("123:synthetic-output-secret")
	c.baseURL = server.URL
	return c
}

func chatOK(w http.ResponseWriter) {
	io.WriteString(w, `{"ok":true,"result":{"id":-100,"type":"supergroup"}}`)
}

func TestOutputQuotesActualSourceWithPlainTextAndExactReactions(t *testing.T) {
	for _, kind := range []notifications.ActionKind{notifications.Reply, notifications.Reaction} {
		t.Run(string(kind), func(t *testing.T) {
			calls := 0
			client := outputClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
					t.Error("wrong request format")
				}
				if r.URL.Path == "/bot123:synthetic-output-secret/getChat" {
					chatOK(w)
					return
				}
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if string(body["chat_id"]) != "-100" {
					t.Error("wrong chat")
				}
				if kind == notifications.Reply {
					if !strings.HasSuffix(r.URL.Path, "/sendMessage") {
						t.Error("wrong method")
					}
					if body["parse_mode"] != nil || body["entities"] != nil || body["reply_markup"] != nil {
						t.Error("unexpected formatting/entities")
					}
					var reply struct {
						MessageID int64 `json:"message_id"`
						Allow     bool  `json:"allow_sending_without_reply"`
					}
					if err := json.Unmarshal(body["reply_parameters"], &reply); err != nil || reply.MessageID != 22 || reply.Allow {
						t.Error("reply did not require actual source")
					}
					var preview struct {
						Disabled bool `json:"is_disabled"`
					}
					json.Unmarshal(body["link_preview_options"], &preview)
					if !preview.Disabled {
						t.Error("link previews enabled")
					}
					io.WriteString(w, `{"ok":true,"result":{"message_id":99,"date":1793651000,"chat":{"id":-100,"type":"supergroup"}}}`)
				} else {
					if !strings.HasSuffix(r.URL.Path, "/setMessageReaction") || string(body["message_id"]) != "22" {
						t.Error("wrong reaction target")
					}
					var reactions []notifications.ReactionType
					json.Unmarshal(body["reaction"], &reactions)
					if len(reactions) != 1 || reactions[0].Type != "emoji" || reactions[0].Emoji != "✍" {
						t.Error("not exact standard emoji")
					}
					io.WriteString(w, `{"ok":true,"result":true}`)
				}
			})
			action := outputAction(kind)
			if kind == notifications.Reply {
				// A failing second album member must quote itself, never the
				// shared reaction target or a successfully captured sibling.
				source := notifications.NewSourceSnapshot(notifications.SourceInput{ID: "failed-member", ChatID: -100, ChatType: "supergroup", MessageID: 22, AlbumID: "album", Capture: notifications.CaptureFailed, Kind: notifications.Photo})
				action = notifications.Plan(source, notifications.ResultSnapshot{}, nil)[0]
			}
			got := NewSender(client).Send(context.Background(), action, outputAllowed)
			if got.Status != OutputSent || calls != 2 {
				t.Fatalf("outcome %+v calls %d", got, calls)
			}
			if kind == notifications.Reply && (got.MessageID != 99 || got.SentAt.Unix() != 1793651000) {
				t.Fatal("sent message identity/timestamp lost")
			}
		})
	}
}

func TestOutputRequiresCurrentGateBeforeEveryNetworkCall(t *testing.T) {
	for _, kind := range []notifications.ActionKind{notifications.Reply, notifications.Reaction} {
		t.Run(string(kind), func(t *testing.T) {
			var permitted atomic.Bool
			permitted.Store(true)
			calls := 0
			client := outputClient(t, func(w http.ResponseWriter, r *http.Request) { calls++; permitted.Store(false); chatOK(w) })
			gate := outputGate(func(id int64) bool { return id == -100 && permitted.Load() })
			got := NewSender(client).Send(context.Background(), outputAction(kind), gate)
			if got.Status != OutputRejected || got.Code != "unauthorized" || calls != 1 {
				t.Fatalf("revoked gate bypassed: %+v calls=%d", got, calls)
			}
			got = NewSender(client).Send(context.Background(), outputAction(kind), gate)
			if got.Status != OutputRejected || calls != 1 {
				t.Fatal("revoked gate contacted network")
			}
		})
	}
}

func TestOutputDeniesInvalidOrUnauthorizedTargets(t *testing.T) {
	calls := 0
	client := outputClient(t, func(w http.ResponseWriter, r *http.Request) { calls++; chatOK(w) })
	for _, tc := range []struct {
		name   string
		change func(*notifications.Action)
		gate   Gate
	}{
		{"nil gate", nil, nil},
		{"denied", nil, outputGate(func(int64) bool { return false })},
		{"positive private", func(a *notifications.Action) { a.ChatID = 100; a.ChatType = "private" }, outputGate(func(int64) bool { return true })},
		{"channel", func(a *notifications.Action) { a.ChatType = "channel" }, outputAllowed},
		{"wrong group", func(a *notifications.Action) { a.ChatID = -200 }, outputAllowed},
		{"missing source message", func(a *notifications.Action) { a.MessageID = 0 }, outputAllowed},
		{"injected plain text", func(a *notifications.Action) { a.Text = "[mention](tg://user?id=1)" }, outputAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := outputAction(notifications.Reply)
			if tc.change != nil {
				tc.change(&a)
				a = notifications.NewAction(a)
			}
			got := NewSender(client).Send(context.Background(), a, tc.gate)
			if got.Status != OutputRejected || calls != 0 {
				t.Fatalf("unexpected send %+v calls=%d", got, calls)
			}
		})
	}
	// Even authorized queued metadata cannot assert the current chat type/id.
	for _, chat := range []string{`{"id":-100,"type":"channel"}`, `{"id":100,"type":"private"}`, `{"id":-200,"type":"group"}`, `{}`} {
		n := 0
		c := outputClient(t, func(w http.ResponseWriter, r *http.Request) { n++; fmt.Fprintf(w, `{"ok":true,"result":%s}`, chat) })
		if got := NewSender(c).Send(context.Background(), outputAction(notifications.Reply), outputAllowed); got.Status != OutputRejected || n != 1 {
			t.Fatal("current chat metadata bypassed")
		}
	}
}

func TestOutputReactionAvailabilityAndClearing(t *testing.T) {
	for _, tc := range []struct {
		name, field, emoji string
		want               OutputStatus
	}{
		{"omitted means all", "", notifications.StoredEmoji, OutputSent},
		{"empty means none", `,"available_reactions":[]`, notifications.StoredEmoji, OutputRejected},
		{"exact standard", `,"available_reactions":[{"type":"emoji","emoji":"✍"}]`, notifications.StoredEmoji, OutputSent},
		{"thumb", `,"available_reactions":[{"type":"emoji","emoji":"👍"}]`, notifications.ExtractedEmoji, OutputSent},
		{"unavailable", `,"available_reactions":[{"type":"emoji","emoji":"👍"}]`, notifications.StoredEmoji, OutputRejected},
		{"custom not standard", `,"available_reactions":[{"type":"custom_emoji","custom_emoji_id":"synthetic","emoji":"✍"}]`, notifications.StoredEmoji, OutputRejected},
		{"variation selector differs", `,"available_reactions":[{"type":"emoji","emoji":"✍️"}]`, notifications.StoredEmoji, OutputRejected},
		{"clear even when restricted", `,"available_reactions":[]`, "", OutputSent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := outputClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if strings.HasSuffix(r.URL.Path, "/getChat") {
					fmt.Fprintf(w, `{"ok":true,"result":{"id":-100,"type":"supergroup"%s}}`, tc.field)
					return
				}
				var body struct {
					Reaction []notifications.ReactionType `json:"reaction"`
				}
				json.NewDecoder(r.Body).Decode(&body)
				if tc.emoji == "" && len(body.Reaction) != 0 {
					t.Error("clear did not send empty array")
				}
				io.WriteString(w, `{"ok":true,"result":true}`)
			})
			a := outputAction(notifications.Reaction)
			a.Emoji = tc.emoji
			a = notifications.NewAction(a)
			got := NewSender(c).Send(context.Background(), a, outputAllowed)
			wantCalls := 2
			if tc.want == OutputRejected {
				wantCalls = 1
			}
			if got.Status != tc.want || calls != wantCalls {
				t.Fatalf("outcome %+v calls=%d", got, calls)
			}
		})
	}
}

func TestOutputErrorClassificationNoRetriesOrRawErrors(t *testing.T) {
	for _, tc := range []struct {
		name           string
		status         int
		body           string
		text, reaction OutputStatus
		delay          time.Duration
	}{
		{"rate limited", 429, `{"ok":false,"error_code":429,"description":"private-output-error","parameters":{"retry_after":7}}`, OutputRetryable, OutputRetryable, 7 * time.Second},
		{"envelope rate limited", 200, `{"ok":false,"error_code":429,"parameters":{"retry_after":99999}}`, OutputRetryable, OutputRetryable, 300 * time.Second},
		{"bad request", 400, `{"ok":false,"error_code":400,"description":"private-output-error"}`, OutputRejected, OutputRejected, 0},
		{"auth", 401, `{"ok":false,"error_code":401,"description":"private-output-error"}`, OutputRejected, OutputRejected, 0},
		{"forbidden", 403, `{"ok":false,"error_code":403}`, OutputRejected, OutputRejected, 0},
		{"server error", 500, `{"ok":false,"error_code":500,"description":"private-output-error"}`, OutputAmbiguous, OutputRetryable, 0},
		{"invalid JSON", 200, `{"ok":true,"result":`, OutputAmbiguous, OutputRetryable, 0},
		{"null result", 200, `{"ok":true,"result":null}`, OutputAmbiguous, OutputRetryable, 0},
	} {
		for _, kind := range []notifications.ActionKind{notifications.Reply, notifications.Reaction} {
			t.Run(tc.name+string(kind), func(t *testing.T) {
				calls := 0
				c := outputClient(t, func(w http.ResponseWriter, r *http.Request) {
					calls++
					if strings.HasSuffix(r.URL.Path, "/getChat") {
						chatOK(w)
						return
					}
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.body)
				})
				got := NewSender(c).Send(context.Background(), outputAction(kind), outputAllowed)
				want := tc.text
				if kind == notifications.Reaction {
					want = tc.reaction
				}
				if got.Status != want || got.RetryAfter != tc.delay || calls != 2 {
					t.Fatalf("got %+v calls=%d want %s", got, calls, want)
				}
				out := fmt.Sprint(got)
				if strings.Contains(out, "synthetic-output-secret") || strings.Contains(out, "private-output-error") || strings.Contains(out, "http") {
					t.Fatal("private transport information leaked")
				}
			})
		}
	}
}

func TestOutputTimeoutIsAmbiguousOnlyAfterTextAttempt(t *testing.T) {
	for _, at := range []string{"getChat", "sendMessage", "setMessageReaction"} {
		t.Run(at, func(t *testing.T) {
			var calls atomic.Int64
			c := outputClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if strings.HasSuffix(r.URL.Path, "/"+at) {
					io.Copy(io.Discard, r.Body)
					select {
					case <-r.Context().Done():
					case <-time.After(time.Second):
						t.Error("HTTP request did not cancel")
					}
					return
				}
				chatOK(w)
			})
			c.http.Timeout = 40 * time.Millisecond
			kind := notifications.Reply
			if at == "setMessageReaction" {
				kind = notifications.Reaction
			}
			got := NewSender(c).Send(context.Background(), outputAction(kind), outputAllowed)
			want := OutputRetryable
			wantCalls := 2
			if at == "sendMessage" {
				want = OutputAmbiguous
			}
			if at == "getChat" {
				wantCalls = 1
			}
			if got.Status != want || calls.Load() != int64(wantCalls) {
				t.Fatalf("got %+v calls=%d", got, calls.Load())
			}
		})
	}
}

func TestOutputMissingSourceQuoteFailsWithoutFallback(t *testing.T) {
	calls := 0
	c := outputClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if strings.HasSuffix(r.URL.Path, "/getChat") {
			chatOK(w)
			return
		}
		w.WriteHeader(400)
		io.WriteString(w, `{"ok":false,"error_code":400,"description":"Bad Request: message to be replied not found"}`)
	})
	got := NewSender(c).Send(context.Background(), outputAction(notifications.Reply), outputAllowed)
	if got.Status != OutputRejected || calls != 2 {
		t.Fatal("missing source caused unquoted fallback/retry")
	}
}

func TestOutputRedirectDefenseAndMalformedSuccess(t *testing.T) {
	outCalls := 0
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { outCalls++ }))
	defer outside.Close()
	c := outputClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getChat") {
			chatOK(w)
			return
		}
		http.Redirect(w, r, outside.URL, 302)
	})
	if got := NewSender(c).Send(context.Background(), outputAction(notifications.Reply), outputAllowed); got.Status != OutputAmbiguous || outCalls != 0 {
		t.Fatal("redirect followed or unsafe resend permitted")
	}
	for _, body := range []string{`{"message_id":0,"chat":{"id":-100,"type":"supergroup"}}`, `{"message_id":99,"chat":{"id":-200,"type":"supergroup"}}`, `{"message_id":99,"chat":{"id":-100,"type":"private"}}`} {
		c := outputClient(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/getChat") {
				chatOK(w)
				return
			}
			fmt.Fprintf(w, `{"ok":true,"result":%s}`, body)
		})
		if got := NewSender(c).Send(context.Background(), outputAction(notifications.Reply), outputAllowed); got.Status != OutputAmbiguous {
			t.Fatalf("invalid success classified %+v", got)
		}
	}
}
