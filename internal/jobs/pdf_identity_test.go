package jobs

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/notifications"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

func TestPDFSemanticIdentityKeepsFirstAlternateFormatter(t *testing.T) {
	for _, state := range []storage.DeliveryState{storage.DeliveryPending, storage.DeliveryAttempted, storage.DeliverySent, storage.DeliveryAmbiguous, storage.DeliveryFailed} {
		t.Run(string(state), func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			s := savedPDF(h, 1, "")
			must(t, h.r.Reconcile(ctx))
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			job := pdfJob(h, s)
			// Seed a first released outcome with different literal wording before
			// today's planner runs. The semantic identity may never reset a budget.
			a := notifications.NewAction(notifications.Action{Kind: notifications.Reply, ChatID: s.Key.ChatID, ChatType: "group", MessageID: s.Key.MessageID, SourceID: sourceID(s.ID), ResultID: sourceID(*job.ResultAttemptID), Text: "PDF сохранён. Удалось прочитать часть данных чека."})
			p := planned{payload: intentPayload{Action: a, PDFUpgrade: pdfUpgrade(s)}, sourceID: s.ID, resultID: job.ResultAttemptID}
			n, err := h.r.ensure(ctx, p)
			must(t, err)
			before := setTextState(h, n, state)
			h.restart()
			h.advance(time.Hour)
			must(t, h.r.PlanOutput(ctx))
			selected, err := h.r.Store.NotificationByKey(ctx, stable(p.payload))
			must(t, err)
			if selected == nil || !reflect.DeepEqual(*selected, before) {
				t.Fatal("new formatter changed immutable first outcome")
			}
			sends := 0
			h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
				if a.Kind == notifications.Reply {
					sends++
					if a.Text != p.payload.Action.Text {
						t.Error("stored first payload replaced")
					}
				}
				return telegram.OutputOutcome{Status: telegram.OutputSent}
			})
			must(t, h.r.Deliver(ctx))
			h.restart()
			h.advance(25 * time.Hour)
			must(t, h.r.Deliver(ctx))
			want := 0
			if state == storage.DeliveryPending {
				want = 1
			}
			if sends != want || h.providerCalls.Load() != 1 {
				t.Fatal("formatter created second outcome/inference")
			}
		})
	}
}

func TestPDFConcurrentDifferentWordingHasOneOutcomeSlot(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	s := savedPDF(h, 1, "")
	must(t, h.r.Reconcile(ctx))
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	job := pdfJob(h, s)
	a := notifications.NewAction(notifications.Action{Kind: notifications.Reply, ChatID: s.Key.ChatID, ChatType: "group", MessageID: s.Key.MessageID, SourceID: sourceID(s.ID), ResultID: sourceID(*job.ResultAttemptID), Text: "PDF сохранён. Данные чека прочитаны частично."})
	p := planned{payload: intentPayload{Action: a, PDFUpgrade: pdfUpgrade(s)}, sourceID: s.ID, resultID: job.ResultAttemptID}
	q := p
	q.payload.Action.Text = "Удалось прочитать часть данных чека из PDF."
	q.payload.Action = notifications.NewAction(q.payload.Action)
	var wg sync.WaitGroup
	var ns [2]storage.Notification
	var errs [2]error
	for i, proposal := range []planned{p, q} {
		wg.Add(1)
		go func(i int, proposal planned) { defer wg.Done(); ns[i], errs[i] = h.r.ensure(ctx, proposal) }(i, proposal)
	}
	wg.Wait()
	for _, err := range errs {
		must(t, err)
	}
	if ns[0].ID != ns[1].ID || !reflect.DeepEqual(ns[0], ns[1]) {
		t.Fatal("concurrent wording split outcome slot")
	}
	var saved intentPayload
	must(t, json.Unmarshal(ns[0].Intent.Payload, &saved))
	if stable(saved) != stable(p.payload) || stable(saved) != stable(q.payload) {
		t.Fatal("semantic identity depended on wording")
	}
	foreign := p
	badID := *job.ResultAttemptID + 1
	foreign.resultID = &badID
	if _, err := h.r.ensure(ctx, foreign); err != storage.ErrNotificationConflict {
		t.Fatal("semantic reuse changed exact result binding")
	}
}
