package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/currency"
	"github.com/korjavin/chekky/internal/notifications"
	"github.com/korjavin/chekky/internal/spend"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

func TestSpendThroughCommittedJobReopenAndSnapshot(t *testing.T) {
	for _, tc := range []struct {
		raw, amount string
		normalized  bool
	}{
		{`"-33.8500"`, "33.8500", true}, {`"33.8500"`, "33.8500", false},
		{`"-0.00"`, "0.00", true}, {`"0.000000"`, "0.000000", false},
		{`"0"`, "0", false}, {`"-123456789012.000001"`, "123456789012.000001", true},
		{"null", "", false}, {`"+33.85"`, "", false}, {`"01"`, "", false}, {`"1e3"`, "", false},
	} {
		for _, rawCurrency := range []string{"null", `"USD"`} {
			t.Run(tc.raw+"/"+rawCurrency, func(t *testing.T) {
				h := setup(t)
				ctx := context.Background()
				// A signed discount remains a separate accepted item. It makes
				// missing/rejected header cases useful without inventing a sum.
				h.fixture = fixtureWithReceipt(t, h.fixture, `{"complete":false,"merchant":null,"date":null,"total":`+tc.raw+`,"currency":`+rawCurrency+`,"rows":[{"ordinal":1,"image_index":1,"name":"Discount","quantity":"-1.00","unit_price":"2.000","line_total":"-2.000","category":"other"}]}`)
				s := h.saved(1, "")
				metadata, err := h.r.Store.SourceMetadata(ctx, s.ID)
				must(t, err)
				must(t, h.r.Reconcile(ctx))
				must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
				job := h.job(s, storage.ExtractionJob)
				before, err := h.r.Store.JobReceiptResult(ctx, job.ID)
				must(t, err)
				beforeJSON, err := json.Marshal(before)
				must(t, err)
				h.restart()
				record, err := h.r.Store.JobReceiptResult(ctx, job.ID)
				must(t, err)
				afterJSON, err := json.Marshal(record)
				must(t, err)
				if !bytes.Equal(beforeJSON, afterJSON) {
					t.Fatal("reopen changed signed result/raw/hash evidence")
				}
				if tc.amount == "" {
					if record.Result.Headers.Total != nil || record.Summary.EffectiveSpend != nil {
						t.Fatal("missing/rejected total became a spend")
					}
					if tc.raw != "null" && len(record.Result.RejectedHeaders) != 1 {
						t.Fatal("invalid total quarantine lost")
					}
				} else {
					var signed string
					must(t, json.Unmarshal([]byte(tc.raw), &signed))
					if record.Summary.EffectiveSpend == nil || *record.Summary.EffectiveSpend != (spend.Effective{Amount: tc.amount, SignNormalized: tc.normalized}) || record.Result.Headers.Total == nil || *record.Result.Headers.Total != signed || *record.Summary.Headers.Total != signed {
						t.Fatal("projection or signed header changed")
					}
				}
				wantCurrency := currency.Effective{Code: "EUR", Provenance: currency.Defaulted}
				if rawCurrency == `"USD"` {
					wantCurrency = currency.Effective{Code: "USD", Provenance: currency.Extracted}
				}
				if record.Summary.EffectiveCurrency == nil || *record.Summary.EffectiveCurrency != wantCurrency {
					t.Fatal("currency policy changed")
				}
				row := record.Result.Rows[0]
				if *row.Quantity != "-1.00" || *row.UnitPrice != "2.000" || *row.LineTotal != "-2.000" {
					t.Fatal("item amounts/signs changed")
				}
				must(t, h.r.PlanOutput(ctx))
				texts := h.texts()
				if len(texts) != 1 {
					t.Fatal("useful result lost reply")
				}
				var p intentPayload
				must(t, json.Unmarshal(texts[0].Intent.Payload, &p))
				if tc.amount != "" {
					want := "Сумма " + strings.ReplaceAll(tc.amount, ".", ",") + " " + wantCurrency.Code
					if wantCurrency.Provenance == currency.Defaulted {
						want += " (по умолчанию)"
					}
					if !strings.Contains(p.Action.Text, want) || strings.Contains(p.Action.Text, "Сумма -") {
						t.Fatal("formatter lost exact magnitude/currency")
					}
				} else if strings.Contains(p.Action.Text, "Сумма") {
					t.Fatal("formatter invented an amount")
				}
				gotMetadata, err := h.r.Store.SourceMetadata(ctx, s.ID)
				must(t, err)
				gotSource, err := h.r.Blobs.VerifiedSource(ctx, s.Key)
				must(t, err)
				if !reflect.DeepEqual(metadata, gotMetadata) || !reflect.DeepEqual(s, gotSource) || h.providerCalls.Load() != 1 {
					t.Fatal("source/sender evidence changed or provider reran")
				}
			})
		}
	}
}

func TestSpendWordingUpgradeNeverResendsHistoricalText(t *testing.T) {
	// Literal released formatter outputs, independently pinned. Do not derive
	// these using Plan, HistoricalReplies, or the production compatibility logic.
	for _, historical := range []struct {
		name, rawCurrency, text string
	}{
		{"pre20-unknown", "null", "Удалось прочитать часть данных: сумма -33,8500 (валюта неизвестна)."},
		{"20-fallback", "null", "Удалось прочитать часть данных: сумма -33,8500 EUR (по умолчанию)."},
		{"extracted", `"USD"`, "Удалось прочитать часть данных: сумма -33,8500 USD."},
	} {
		for _, album := range []string{"", "album"} {
			for _, state := range []storage.DeliveryState{storage.DeliveryPending, storage.DeliveryAttempted, storage.DeliverySent, storage.DeliveryAmbiguous, storage.DeliveryFailed} {
				t.Run(historical.name+"/"+album+"/"+string(state), func(t *testing.T) {
					h := setup(t)
					ctx := context.Background()
					h.fixture = fixtureWithReceipt(t, h.fixture, `{"complete":false,"merchant":null,"date":null,"total":"-33.8500","currency":`+historical.rawCurrency+`,"rows":[]}`)
					s := h.saved(1, album)
					must(t, h.r.Reconcile(ctx))
					must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
					if album != "" {
						// A second known member is still pending extraction: the
						// per-source suppression must survive real album planning.
						h.saved(2, album)
					}
					rid := h.job(s, storage.ExtractionJob).ResultAttemptID
					a := notifications.NewAction(notifications.Action{Kind: notifications.Reply, ChatID: s.Key.ChatID, ChatType: "group", MessageID: s.Key.MessageID, SourceID: sourceID(s.ID), ResultID: sourceID(*rid), Text: historical.text})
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
								reason = storage.DeliveryReasonRateLimited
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
							want := "Названия покупок прочитать не удалось. Сумма 33,8500 EUR (по умолчанию). Пришлите более чёткое фото чека, чтобы учесть покупки."
							if historical.rawCurrency != "null" {
								want = "Названия покупок прочитать не удалось. Сумма 33,8500 USD. Пришлите более чёткое фото чека, чтобы учесть покупки."
							}
							if a.Text != want {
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
						t.Fatal("historical payload/budget/token/time/outcome changed")
					}
					if state == storage.DeliveryPending && (after.Attempts != 0 || after.AttemptedAt != nil || after.Token != "" || !bytes.Equal(before.Intent.Payload, after.Intent.Payload)) {
						t.Fatal("obsolete pending intent was attempted or rewritten")
					}
				})
			}
		}
	}
}

func TestHistoricalAttemptSuppressesExistingPendingReplacement(t *testing.T) {
	// Seed both generations directly with released literals. The replacement
	// was queued first, then the older wording was attempted before restart.
	// No historical formatter or production compatibility transform seeds them.
	for _, tc := range []struct {
		name, total, currency, historical, replacement string
	}{
		{"spend-unknown", "-33.8500", "null",
			"Удалось прочитать часть данных: сумма -33,8500 (валюта неизвестна).",
			"Удалось прочитать часть данных: сумма 33,8500 EUR (по умолчанию)."},
		{"spend-fallback", "-33.8500", "null",
			"Удалось прочитать часть данных: сумма -33,8500 EUR (по умолчанию).",
			"Удалось прочитать часть данных: сумма 33,8500 EUR (по умолчанию)."},
		{"spend-extracted", "-33.8500", `"USD"`,
			"Удалось прочитать часть данных: сумма -33,8500 USD.",
			"Удалось прочитать часть данных: сумма 33,8500 USD."},
		{"currency-default", "33.8500", "null",
			"Удалось прочитать часть данных: сумма 33,8500 (валюта неизвестна).",
			"Удалось прочитать часть данных: сумма 33,8500 EUR (по умолчанию)."},
	} {
		for _, album := range []string{"", "album"} {
			t.Run(tc.name+"/"+album, func(t *testing.T) {
				h := setup(t)
				ctx := context.Background()
				h.fixture = fixtureWithReceipt(t, h.fixture, `{"complete":false,"merchant":null,"date":null,"total":"`+tc.total+`","currency":`+tc.currency+`,"rows":[]}`)
				s := h.saved(1, album)
				must(t, h.r.Reconcile(ctx))
				must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
				if album != "" {
					h.saved(2, album) // second known member still pending extraction
				}
				rid := h.job(s, storage.ExtractionJob).ResultAttemptID
				seed := func(text string) storage.Notification {
					a := notifications.NewAction(notifications.Action{Kind: notifications.Reply,
						ChatID: s.Key.ChatID, ChatType: "group", MessageID: s.Key.MessageID,
						SourceID: sourceID(s.ID), ResultID: sourceID(*rid), Text: text})
					p := intentPayload{Action: a}
					body, err := json.Marshal(p)
					must(t, err)
					n, err := h.r.Store.EnsureNotification(ctx, storage.NotificationIntent{StableKey: stable(p), SourceID: s.ID,
						ResultAttemptID: rid, ChatID: a.ChatID, MessageID: a.MessageID, Kind: storage.TextNotification, Payload: body})
					must(t, err)
					return n
				}
				replacement := seed(tc.replacement)
				old := seed(tc.historical)
				_, err := h.r.Store.MarkAttempted(ctx, old.ID, h.r.now(), h.r.now().Add(outputWindow))
				must(t, err) // interrupted old attempt, with no outcome or reset
				old, err = h.r.Store.Notification(ctx, old.ID)
				must(t, err)
				beforeResult, err := h.r.Store.ReceiptResult(ctx, *rid)
				must(t, err)
				beforeEvidence, err := json.Marshal(beforeResult)
				must(t, err)
				sent := 0
				h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
					if a.Kind == notifications.Reply {
						sent++
						t.Error("pending replacement resent an already-attempted historical reply")
					}
					return telegram.OutputOutcome{Status: telegram.OutputSent}
				})
				for pass := 0; pass < 2; pass++ {
					h.restart()
					h.advance(25 * time.Hour) // replacement is due again after deferral
					must(t, h.r.PlanOutput(ctx))
					must(t, h.r.Deliver(ctx))
					afterOld, err := h.r.Store.Notification(ctx, old.ID)
					must(t, err)
					if !reflect.DeepEqual(old, afterOld) {
						t.Fatal("historical payload/budget/token/time/outcome changed")
					}
					afterReplacement, err := h.r.Store.Notification(ctx, replacement.ID)
					must(t, err)
					want := replacement
					want.NextAt = h.r.now().Truncate(time.Microsecond).Add(24 * time.Hour)
					if !reflect.DeepEqual(want, afterReplacement) {
						t.Fatal("pending replacement must only be deferred, preserving its payload and unused budget")
					}
				}
				afterResult, err := h.r.Store.ReceiptResult(ctx, *rid)
				must(t, err)
				afterEvidence, err := json.Marshal(afterResult)
				must(t, err)
				if sent != 0 || h.providerCalls.Load() != 1 || !bytes.Equal(beforeEvidence, afterEvidence) {
					t.Fatal("duplicate output/provider call or changed signed extraction evidence")
				}
			})
		}
	}
}
