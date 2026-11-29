package jobs

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/notifications"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

// Receipts answered in the spend-summary wording (released before ck-00h.26)
// never get a second reply in the item wording; unanswered ones get it once.
func TestItemsWordingUpgradeNeverResendsAnsweredReceipts(t *testing.T) {
	// Literal released outputs for the fixtures; not derived from the formatter.
	const photoText = "Удалось прочитать часть данных: позиций: 1, сумма 1,200 EUR (по умолчанию), похоже: продукты, магазин: Synthetic Shop, дата 2026-11-02."
	const pdfText = "Удалось прочитать часть данных: позиций: 1, сумма 33,8500 EUR (по умолчанию), похоже: продукты, магазин: Synthetic Shop, дата 2026-11-02."
	const photoNew = "Прочитано позиций: 1. Например: Apples. Возможно, видны не все позиции. Категории: продукты 1. Сумма 1,200 EUR (по умолчанию), магазин: Synthetic Shop, дата 2026-11-02."
	for _, kind := range []string{"photo", "pdf"} {
		for _, state := range []storage.DeliveryState{"", storage.DeliverySent, storage.DeliveryAttempted} {
			t.Run(kind+"/"+string(state), func(t *testing.T) {
				h := setup(t)
				ctx := context.Background()
				var s contracts.Source
				text := photoText
				if kind == "pdf" {
					s, text = savedPDF(h, 1, ""), pdfText
				} else {
					s = h.saved(1, "")
				}
				must(t, h.r.Reconcile(ctx))
				must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
				var rid *int64
				if kind == "pdf" {
					rid = pdfJob(h, s).ResultAttemptID
				} else {
					rid = h.job(s, storage.ExtractionJob).ResultAttemptID
				}
				if state != "" {
					a := notifications.NewAction(notifications.Action{Kind: notifications.Reply, ChatID: s.Key.ChatID, ChatType: "group", MessageID: s.Key.MessageID, SourceID: sourceID(s.ID), ResultID: sourceID(*rid), Text: text})
					p := intentPayload{Action: a}
					if kind == "pdf" {
						p.PDFUpgrade = pdfUpgrade(s)
					}
					body, err := json.Marshal(p)
					must(t, err)
					old, err := h.r.Store.EnsureNotification(ctx, storage.NotificationIntent{StableKey: stable(p), SourceID: s.ID, ResultAttemptID: rid, ChatID: a.ChatID, MessageID: a.MessageID, Kind: storage.TextNotification, Payload: body})
					must(t, err)
					attempt, err := h.r.Store.MarkAttempted(ctx, old.ID, h.r.now(), h.r.now().Add(outputWindow))
					must(t, err)
					if state == storage.DeliverySent {
						must(t, h.r.Store.RecordOutcome(ctx, attempt, storage.DeliveryOutcome{State: state, Reason: storage.DeliveryReasonSent, NextAt: h.r.now().Add(time.Minute)}, h.r.now()))
					}
					h.restart()
					h.advance(time.Hour)
				}
				var sent []string
				h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
					if a.Kind == notifications.Reply {
						sent = append(sent, a.Text)
					}
					return telegram.OutputOutcome{Status: telegram.OutputSent}
				})
				for pass := 0; pass < 2; pass++ {
					must(t, h.r.PlanOutput(ctx))
					must(t, h.r.Deliver(ctx))
					h.restart()
					h.advance(25 * time.Hour)
				}
				if state != "" && len(sent) != 0 {
					t.Fatalf("answered receipt got a second reply: %q", sent)
				}
				if state == "" && (len(sent) != 1 || !strings.HasPrefix(sent[0], "Прочитано позиций: 1.") || kind == "photo" && sent[0] != photoNew) {
					t.Fatalf("unanswered receipt: %q", sent)
				}
			})
		}
	}
}

func TestItemsCoverageWarningFromStoredResult(t *testing.T) {
	const ok = `{"ordinal":1,"image_index":1,"name":"Apples","quantity":null,"unit_price":null,"line_total":"1.200","category":"groceries"}`
	const bad = `{"ordinal":2,"image_index":1,"name":"Pears","quantity":"1e3","unit_price":null,"line_total":"1.200","category":"groceries"}`
	for _, tc := range []struct {
		name, receipt string
		warn          bool
	}{
		{"complete", `{"complete":true,"merchant":null,"date":null,"total":null,"currency":null,"rows":[` + ok + `]}`, false},
		{"model incomplete", `{"complete":false,"merchant":null,"date":null,"total":null,"currency":null,"rows":[` + ok + `]}`, true},
		{"quarantined row", `{"complete":true,"merchant":null,"date":null,"total":null,"currency":null,"rows":[` + ok + `,` + bad + `]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			h.fixture = fixtureWithReceipt(t, h.fixture, tc.receipt)
			s := h.saved(1, "")
			must(t, h.r.Reconcile(ctx))
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			record, err := h.r.Store.JobReceiptResult(ctx, h.job(s, storage.ExtractionJob).ID)
			must(t, err)
			if (len(record.Result.Rejected) > 0) != (tc.name == "quarantined row") {
				t.Fatal("fixture did not quarantine as intended")
			}
			must(t, h.r.PlanOutput(ctx))
			texts := h.texts()
			if len(texts) != 1 {
				t.Fatal("missing reply")
			}
			var p intentPayload
			must(t, json.Unmarshal(texts[0].Intent.Payload, &p))
			if strings.Contains(p.Action.Text, "Возможно, видны не все позиции.") != tc.warn || !strings.HasPrefix(p.Action.Text, "Прочитано позиций: 1. Например: Apples.") {
				t.Fatalf("warning=%t: %q", tc.warn, p.Action.Text)
			}
		})
	}
}
