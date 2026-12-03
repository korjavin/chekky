package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/currency"
	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/notifications"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

func TestCurrencyPolicyThroughCommittedJobAndSnapshot(t *testing.T) {
	for _, raw := range []string{"null", `"€"`, `"EUR"`, `"USD"`, `"GBP"`} {
		t.Run(raw, func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			h.fixture = fixtureWithReceipt(t, h.fixture, `{"complete":false,"merchant":null,"date":null,"total":"12.3000","currency":`+raw+`,"rows":[]}`)
			s := h.saved(1, "")
			must(t, h.r.Reconcile(ctx))
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			record, err := h.r.Store.JobReceiptResult(ctx, h.job(s, storage.ExtractionJob).ID)
			must(t, err)
			want := currency.Effective{Code: "EUR", Provenance: currency.Defaulted}
			if raw != "null" && raw != `"€"` {
				must(t, json.Unmarshal([]byte(raw), &want.Code))
				want.Provenance = currency.Extracted
			}
			if record.Summary.EffectiveCurrency == nil || *record.Summary.EffectiveCurrency != want {
				t.Fatal("job lost effective currency provenance")
			}
			if want.Provenance == currency.Defaulted && record.Result.Headers.Currency != nil {
				t.Fatal("fallback changed extraction evidence")
			}
			if raw == `"€"` && len(record.Result.RejectedHeaders) != 1 {
				t.Fatal("currency quarantine lost")
			}
			must(t, h.r.PlanOutput(ctx))
			texts := h.texts()
			if len(texts) != 1 {
				t.Fatal("missing useful total reply")
			}
			var payload intentPayload
			must(t, json.Unmarshal(texts[0].Intent.Payload, &payload))
			wantText := "Сумма 12,3000 " + want.Code
			if want.Provenance == currency.Defaulted {
				wantText += " (по умолчанию)"
			}
			if !strings.Contains(payload.Action.Text, wantText) || (strings.Contains(payload.Action.Text, "по умолчанию") != (want.Provenance == currency.Defaulted)) || utf8.RuneCountInString(payload.Action.Text) > notifications.MaxTextRunes || !payload.Action.Valid() {
				t.Fatal("wrong or unbounded formatted currency")
			}
		})
	}
}

func TestCurrencyWordingUpgradeNeverResendsHistoricalText(t *testing.T) {
	// Literal output of the pre-fallback origin/main formatter for
	// receipt-synthetic.json. Pin spacing and part order independently of the
	// current planner and its legacy-identity compatibility replacement.
	const legacyText = "Удалось прочитать часть данных: позиций: 1, сумма 1,200 (валюта неизвестна), похоже: продукты, магазин: Synthetic Shop, дата 2026-11-02."
	for _, album := range []string{"", "album"} {
		for _, state := range []storage.DeliveryState{storage.DeliveryPending, storage.DeliveryAttempted, storage.DeliverySent, storage.DeliveryAmbiguous, storage.DeliveryFailed} {
			t.Run(album+"/"+string(state), func(t *testing.T) {
				h := setup(t)
				ctx := context.Background()
				s := h.saved(1, album)
				must(t, h.r.Reconcile(ctx))
				must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
				rid := h.job(s, storage.ExtractionJob).ResultAttemptID
				if rid == nil {
					t.Fatal("completed extraction result missing")
				}
				// Both single-source and album replies used this payload shape.
				// Seed it directly, without invoking the current planner.
				a := notifications.NewAction(notifications.Action{Kind: notifications.Reply,
					ChatID: s.Key.ChatID, ChatType: "group", MessageID: s.Key.MessageID,
					SourceID: sourceID(s.ID), ResultID: sourceID(*rid), Text: legacyText})
				p := intentPayload{Action: a}
				body, err := json.Marshal(p)
				must(t, err)
				old, err := h.r.Store.EnsureNotification(ctx, storage.NotificationIntent{StableKey: stable(p), SourceID: s.ID, ResultAttemptID: rid, ChatID: a.ChatID, MessageID: a.MessageID, Kind: storage.TextNotification, Payload: body})
				must(t, err)
				if state != storage.DeliveryPending {
					attempt, err := h.r.Store.MarkAttempted(ctx, old.ID, h.r.now(), h.r.now().Add(outputWindow))
					must(t, err)
					if state != storage.DeliveryAttempted {
						reason := storage.DeliveryReasonSent
						if state == storage.DeliveryAmbiguous {
							reason = storage.DeliveryReasonUnknown
						}
						if state == storage.DeliveryFailed {
							reason = storage.DeliveryReasonUnavailable
						}
						must(t, h.r.Store.RecordOutcome(ctx, attempt, storage.DeliveryOutcome{State: state, Reason: reason, NextAt: h.r.now().Add(time.Minute)}, h.r.now()))
					}
				}
				before, err := h.r.Store.Notification(ctx, old.ID)
				must(t, err)
				h.restart()
				h.advance(time.Hour)
				sent := 0
				h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
					if a.Kind == notifications.Reply {
						sent++
						if !strings.Contains(a.Text, "EUR (по умолчанию)") {
							t.Error("obsolete queued text sent")
						}
					}
					return telegram.OutputOutcome{Status: telegram.OutputSent}
				})
				must(t, h.r.PlanOutput(ctx))
				must(t, h.r.Deliver(ctx))
				h.restart()
				h.advance(time.Hour)
				must(t, h.r.Deliver(ctx))
				want := 0
				if state == storage.DeliveryPending {
					want = 1
				}
				if sent != want || h.providerCalls.Load() != 1 || len(h.texts()) != 0 {
					t.Fatal("upgrade duplicated text or reran provider")
				}
				after, err := h.r.Store.Notification(ctx, old.ID)
				must(t, err)
				if state != storage.DeliveryPending && !reflect.DeepEqual(before, after) {
					t.Fatal("historical attempt/outcome changed")
				}
			})
		}
	}
}

func TestTextSuppressedAfterPreflight429AndReactionRetries(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.saved(1, "")
	must(t, h.r.Reconcile(ctx))
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	must(t, h.r.PlanOutput(ctx))
	texts := h.texts()
	if len(texts) != 1 {
		t.Fatal("missing text")
	}
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	calls := 0
	http.DefaultTransport = tripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if !strings.HasSuffix(req.URL.Path, "getChat") {
			t.Error("unexpected send after failed preflight")
		}
		return response(429, []byte(`{"ok":false,"error_code":429,"parameters":{"retry_after":10}}`)), nil
	})
	h.r.Sender = telegram.NewSender(telegram.NewClient("123:synthetic"))
	must(t, h.r.Deliver(ctx))
	n, err := h.r.Store.Notification(ctx, texts[0].ID)
	must(t, err)
	if n.State != storage.DeliveryFailed || n.AttemptedAt == nil || !n.NextAt.Equal(h.r.now().Add(10*time.Second).Truncate(time.Microsecond)) {
		t.Fatal("preflight outcome not recorded")
	}
	h.restart()
	h.advance(11 * time.Second)
	must(t, h.r.PlanOutput(ctx))
	must(t, h.r.Deliver(ctx))
	if calls != 3 || len(h.texts()) != 0 {
		t.Fatal("attempted text retried or reaction retry lost")
	}
}

func TestAttemptedAndAmbiguousTextNeverRepeated(t *testing.T) {
	for _, afterSend := range []bool{false, true} {
		t.Run(fmt.Sprint(afterSend), func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			h.saved(1, "")
			must(t, h.r.Reconcile(ctx))
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			must(t, h.r.PlanOutput(ctx))
			n := h.texts()[0]
			if afterSend {
				h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
					if a.Kind == notifications.Reply {
						return telegram.OutputOutcome{Status: telegram.OutputAmbiguous}
					}
					return telegram.OutputOutcome{Status: telegram.OutputSent}
				})
				must(t, h.r.Deliver(ctx))
			} else {
				_, err := h.r.Store.MarkAttempted(ctx, n.ID, h.r.now(), h.r.now().Add(outputWindow))
				must(t, err)
			}
			h.restart()
			h.advance(time.Hour)
			h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
				if a.Kind == notifications.Reply {
					t.Error("attempted/ambiguous text repeated")
				}
				return telegram.OutputOutcome{Status: telegram.OutputSent}
			})
			must(t, h.r.PlanOutput(ctx))
			must(t, h.r.Deliver(ctx))
			if len(h.texts()) != 0 {
				t.Fatal("attempted text reopened")
			}
		})
	}
}

func TestLateAlbumClearsAndDebouncesWithoutStaleReassertion(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	s1 := h.saved(10, "album")
	must(t, h.r.Reconcile(ctx))
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	var sent []notifications.Action
	h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
		sent = append(sent, a)
		return telegram.OutputOutcome{Status: telegram.OutputSent}
	})
	must(t, h.r.PlanOutput(ctx))
	must(t, h.r.Deliver(ctx))
	for _, a := range sent {
		if a.Kind == notifications.Reaction && a.Emoji != "" {
			t.Fatal("album escaped quiet debounce")
		}
	}
	h.advance(albumQuiet)
	must(t, h.r.Deliver(ctx))
	if sent[len(sent)-1].Emoji != notifications.ExtractedEmoji {
		t.Fatal("single useful album not aggregated")
	}
	// A late PENDING member immediately invalidates the old aggregate; clear
	// before its capture/extraction finishes, without inventing an album source.
	s2 := h.accept(20, "album", h.data, "")
	before := len(sent)
	must(t, h.r.PlanOutput(ctx))
	must(t, h.r.Deliver(ctx))
	if len(sent) != before+1 || sent[len(sent)-1].Emoji != "" || sent[len(sent)-1].MessageID != 10 {
		t.Fatal("late member failed to clear prior aggregate")
	}
	h.capture(s2, h.data)
	must(t, h.r.Reconcile(ctx))
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	must(t, h.r.PlanOutput(ctx))
	// Restart with queued reactions; the same state must survive its renewed
	// quiet period instead of being marked obsolete and lost.
	h.restart()
	must(t, h.r.Deliver(ctx))
	before = len(sent)
	h.advance(albumQuiet)
	must(t, h.r.Deliver(ctx))
	if len(sent) != before+1 || sent[len(sent)-1].Emoji != notifications.ExtractedEmoji || sent[len(sent)-1].MessageID != 10 {
		t.Fatal("aggregate not recovered after restart/debounce")
	}
	replies := map[int64]int{}
	for _, a := range sent {
		if a.Kind == notifications.Reply {
			replies[a.MessageID]++
		}
	}
	if replies[10] != 1 || replies[20] != 1 {
		t.Fatal("album replies not per source")
	}
	w, err := h.r.Store.SourceWork(ctx, s1.ID)
	must(t, err)
	if w.Source.ID != s1.ID {
		t.Fatal("source identity changed")
	}
	// A failed provider attempt for a later member is quiet and cannot yield 👍.
	h.provider = func(*http.Request) (*http.Response, error) {
		return response(503, []byte(`{"error":{"type":"overloaded_error"}}`)), nil
	}
	h.saved(30, "album")
	must(t, h.r.Reconcile(ctx))
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	must(t, h.r.PlanOutput(ctx))
	must(t, h.r.Deliver(ctx))
	h.advance(albumQuiet)
	before = len(sent)
	must(t, h.r.Deliver(ctx))
	if len(sent) != before+1 || sent[len(sent)-1].Emoji != notifications.StoredEmoji {
		t.Fatal("mixed album claimed all useful")
	}
}

func TestObsoleteQueuedAlbumActionsAreRejected(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.saved(1, "album")
	must(t, h.r.Reconcile(ctx))
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	must(t, h.r.PlanOutput(ctx))
	h.advance(albumQuiet)
	// Nothing has been delivered. A pending late member makes both old
	// aggregate and clear obsolete. They must never reassert the old state.
	h.accept(2, "album", h.data, "")
	var reactions []string
	h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
		if a.Kind == notifications.Reaction {
			reactions = append(reactions, a.Emoji)
		}
		return telegram.OutputOutcome{Status: telegram.OutputSent}
	})
	must(t, h.r.Deliver(ctx))
	h.advance(time.Hour)
	must(t, h.r.Deliver(ctx))
	if len(reactions) != 1 || reactions[0] != "" {
		t.Fatal("stale aggregate reasserted")
	}
}

type captureAPI struct {
	original func(context.Context) ([]byte, error)
}

func (captureAPI) Updates(context.Context, int64) ([]telegram.Update, error) {
	panic("unexpected poll")
}
func (a captureAPI) Original(ctx context.Context, _ string, _ string, _ *int64) ([]byte, error) {
	return a.original(ctx)
}

func TestTerminalCaptureNoticesThroughRealLedger(t *testing.T) {
	for _, oversize := range []bool{true, false} {
		t.Run(fmt.Sprint(oversize), func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			s := h.accept(1, "", h.data, "")
			// Two prior interrupted fetches are not a terminal notice.
			must(t, h.r.Store.BeginTelegramFetch(ctx, s.ID))
			must(t, h.r.Store.BeginTelegramFetch(ctx, s.ID))
			must(t, h.r.CaptureSettled(ctx))
			if len(h.texts()) != 0 {
				t.Fatal("premature failure notice")
			}
			p := &telegram.Poller{Ingress: &telegram.Ingress{Gate: h.gate, Store: h.r.Store}, Blobs: h.r.Blobs, API: captureAPI{original: func(context.Context) ([]byte, error) {
				if oversize {
					return nil, telegram.ErrOversize
				}
				return nil, errors.New("synthetic fetch failure")
			}}}
			must(t, p.CapturePending(ctx))
			must(t, h.r.CaptureSettled(ctx))
			texts := h.texts()
			if len(texts) != 1 || texts[0].Intent.ResultAttemptID != nil {
				t.Fatal("missing durable failure-only notice")
			}
			var payload intentPayload
			must(t, json.Unmarshal(texts[0].Intent.Payload, &payload))
			if payload.Action.Kind != notifications.Reply || !strings.Contains(payload.Action.Text, "сохран") {
				t.Fatal("false saved signal")
			}
			w, err := h.r.Store.SourceWork(ctx, s.ID)
			must(t, err)
			if len(w.Jobs) != 0 {
				t.Fatal("unstored failure got jobs")
			}
			// Recovery after ensure suppresses stale text in the real Due/Mark gate.
			h.capture(s, h.data)
			_, err = h.r.Store.MarkAttempted(ctx, texts[0].ID, h.r.now(), h.r.now().Add(time.Minute))
			if !errors.Is(err, storage.ErrNotificationSuppressed) {
				t.Fatal("stale failure sent after recovery")
			}
			for _, n := range h.texts() {
				if n.ID == texts[0].ID {
					t.Fatal("stale notice remained due")
				}
			}
		})
	}
}

func TestTerminalCaptureNoticeCommitsAttemptAndDoesNotRepeat(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	s := h.accept(1, "", h.data, "")
	must(t, h.r.Store.FinishTelegramCapture(ctx, s.ID, "oversize"))
	must(t, h.r.CaptureSettled(ctx))
	n := h.texts()[0]
	sends := 0
	h.r.Sender = senderFunc(func(ctx context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
		sends++
		current, err := h.r.Store.Notification(ctx, n.ID)
		must(t, err)
		if current.State != storage.DeliveryAttempted || current.Intent.ResultAttemptID != nil || a.Kind != notifications.Reply {
			t.Error("failure send bypassed durable attempt")
		}
		return telegram.OutputOutcome{Status: telegram.OutputAmbiguous}
	})
	must(t, h.r.Deliver(ctx))
	h.restart()
	h.advance(time.Hour)
	must(t, h.r.CaptureSettled(ctx))
	must(t, h.r.Deliver(ctx))
	if sends != 1 {
		t.Fatal("terminal capture text repeated")
	}
	w, err := h.r.Store.SourceWork(ctx, s.ID)
	must(t, err)
	if len(w.Jobs) != 0 || w.LatestResultAttemptID != nil {
		t.Fatal("capture notice invented data work/evidence")
	}
}

// Reuse the child public fixture envelope, modifying only the synthetic receipt
// body to verify mapping. Detailed Russian/sanitizer policy stays in child tests.
func fixtureWithReceipt(t *testing.T, fixture []byte, receipt string) []byte {
	t.Helper()
	var envelope map[string]json.RawMessage
	must(t, json.Unmarshal(fixture, &envelope))
	content, _ := json.Marshal([]map[string]string{{"type": "text", "text": receipt}})
	envelope["content"] = content
	out, err := json.Marshal(envelope)
	must(t, err)
	return out
}
func TestCommittedOutcomeMapping(t *testing.T) {
	for _, tc := range []struct {
		name, receipt string
		status        int
		pdf           bool
		wantText      bool
		wantState     storage.JobState
	}{
		{"header", `{"complete":false,"merchant":"Synthetic","date":null,"total":null,"currency":null,"rows":[]}`, 200, false, true, storage.JobDone},
		{"image_document", `{"complete":false,"merchant":"Synthetic","date":null,"total":null,"currency":null,"rows":[]}`, 200, false, true, storage.JobDone},
		{"items", `{"complete":false,"merchant":null,"date":null,"total":null,"currency":null,"rows":[{"ordinal":1,"image_index":1,"name":"Apples","quantity":null,"unit_price":null,"line_total":null,"category":"groceries"}]}`, 200, false, true, storage.JobDone},
		{"empty", `{"complete":true,"merchant":null,"date":null,"total":null,"currency":null,"rows":[]}`, 200, false, true, storage.JobDone},
		{"nonuseful_partial", `{"complete":false,"merchant":null,"date":null,"total":null,"currency":null,"rows":[]}`, 200, false, false, storage.JobRetry},
		{"provider", `{}`, 503, false, false, storage.JobRetry},
		{"auth", `{}`, 401, false, true, storage.JobParked}, // the fixed park notice
		{"pdf", `{"complete":false,"merchant":"Synthetic","date":null,"total":null,"currency":null,"rows":[]}`, 200, true, true, storage.JobDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			h.fixture = fixtureWithReceipt(t, h.fixture, tc.receipt)
			h.provider = func(*http.Request) (*http.Response, error) { return response(tc.status, h.fixture), nil }
			var s contracts.Source
			if tc.pdf {
				data := []byte("%PDF-1.7 synthetic unsupported")
				h.data = data
				s = h.capture(h.accept(1, "", data, "application/pdf"), data)
			} else if tc.name == "image_document" {
				s = h.capture(h.accept(1, "", h.data, "image/jpeg"), h.data)
			} else {
				s = h.saved(1, "")
			}
			must(t, h.r.Reconcile(ctx))
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			must(t, h.r.WorkOne(ctx, storage.ArchiveJob))
			must(t, h.r.PlanOutput(ctx))
			texts := h.texts()
			if (len(texts) == 1) != tc.wantText || h.job(s, storage.ExtractionJob).State != tc.wantState || h.job(s, storage.ArchiveJob).State != storage.JobDone {
				t.Fatal("wrong committed outcome mapping")
			}
			if tc.pdf && h.providerCalls.Load() != 1 {
				t.Fatal("PDF not sent to native pipeline")
			}
		})
	}
}

func TestPersistResponseDuringCancellationAndRecoverWithoutInference(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := h.saved(1, "")
	must(t, h.r.Reconcile(ctx))
	extractor := h.r.Extractor
	h.r.Extractor = extractorFunc(func(ctx context.Context, in haiku.Input) (haiku.ReceiptResult, error) {
		result, err := extractor.ExtractReceipt(context.WithoutCancel(ctx), in)
		if err != nil {
			return result, err
		}
		cancel()
		return result, context.Canceled
	})
	if err := h.r.WorkOne(ctx, storage.ExtractionJob); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation not preserved")
	}
	j := h.job(s, storage.ExtractionJob)
	record, err := h.r.Store.JobReceiptResult(context.Background(), j.ID)
	must(t, err)
	if record == nil || len(record.Result.RawResponse) == 0 || j.State != storage.JobRunning {
		t.Fatal("returned response discarded or cancellation made terminal")
	}
	h.restart()
	h.advance(claimLease + time.Second)
	_, err = h.r.Store.ReclaimExpired(context.Background(), h.r.now())
	must(t, err)
	h.r.Extractor = extractor
	must(t, h.r.WorkOne(context.Background(), storage.ExtractionJob))
	if h.providerCalls.Load() != 1 || h.job(s, storage.ExtractionJob).State != storage.JobDone {
		t.Fatal("cancelled persisted evidence inferred twice")
	}
}

type extractorFunc func(context.Context, haiku.Input) (haiku.ReceiptResult, error)

func (f extractorFunc) ExtractReceipt(ctx context.Context, in haiku.Input) (haiku.ReceiptResult, error) {
	return f(ctx, in)
}

func TestPermanentReactionRejectionHasBoundedAutomaticAttempts(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.saved(1, "")
	must(t, h.r.Reconcile(ctx))
	calls := 0
	h.r.Sender = senderFunc(func(context.Context, notifications.Action, telegram.Gate) telegram.OutputOutcome {
		calls++
		return telegram.OutputOutcome{Status: telegram.OutputRejected, Code: "reaction_unavailable"}
	})
	for range maxAttempts + 2 {
		must(t, h.r.Deliver(ctx))
		h.advance(24 * time.Hour)
	}
	h.restart()
	must(t, h.r.Deliver(ctx))
	if calls != maxAttempts {
		t.Fatal("permanent rejection retried without bound")
	}
}

func TestDeliveryDoesNotRescanHistoryPerCandidate(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	const count = 20
	for i := 1; i <= count; i++ {
		h.saved(int64(i), "")
	}
	must(t, h.r.Reconcile(ctx))
	h.gate.calls.Store(0)
	must(t, h.r.Deliver(ctx))
	if calls := h.gate.calls.Load(); calls > count*6 {
		t.Fatalf("history rescanned per candidate: gate checks=%d", calls)
	}
}

func TestAlbumChangeDuringPriorSendInvalidatesCachedAggregate(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.saved(1, "album")
	must(t, h.r.Reconcile(ctx))
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	must(t, h.r.PlanOutput(ctx))
	h.advance(albumQuiet)
	late := false
	h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
		if !late {
			late = true
			h.accept(2, "album", h.data, "")
		}
		if a.Kind == notifications.Reaction && a.Emoji != "" {
			t.Error("cached obsolete aggregate escaped current-member check")
		}
		return telegram.OutputOutcome{Status: telegram.OutputSent}
	})
	must(t, h.r.Deliver(ctx))
}
