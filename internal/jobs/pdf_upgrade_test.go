package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/extraction"
	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/notifications"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

const pdfNamedReceipt = `{"complete":false,"merchant":"Synthetic Shop","date":"2026-11-02","total":"-33.8500","currency":null,"rows":[{"ordinal":1,"image_index":null,"name":"Discount","quantity":"-1.00","unit_price":null,"line_total":"-2.000","category":"groceries"}]}`

func savedPDF(h *harness, message int64, album string) contracts.Source {
	h.t.Helper()
	h.data = []byte("%PDF-1.7 synthetic original bytes; no parser required")
	h.fixture = fixtureWithReceipt(h.t, h.fixture, pdfNamedReceipt)
	return h.capture(h.accept(message, album, h.data, "application/pdf"), h.data)
}

func pdfJob(h *harness, s contracts.Source) storage.Job {
	h.t.Helper()
	w, err := h.r.Store.SourceWork(context.Background(), s.ID)
	must(h.t, err)
	var found []storage.Job
	for _, j := range w.Jobs {
		if j.Kind == storage.ExtractionJob && j.Version == PDFExtractionVersion {
			found = append(found, j)
		}
	}
	if len(found) != 1 {
		h.t.Fatalf("want one PDF job, got %d", len(found))
	}
	return found[0]
}

func setTextState(h *harness, n storage.Notification, state storage.DeliveryState) storage.Notification {
	h.t.Helper()
	ctx := context.Background()
	if state != storage.DeliveryPending {
		a, err := h.r.Store.MarkAttempted(ctx, n.ID, h.r.now(), h.r.now().Add(outputWindow))
		must(h.t, err)
		if state != storage.DeliveryAttempted {
			reason := storage.DeliveryReasonSent
			if state == storage.DeliveryAmbiguous {
				reason = storage.DeliveryReasonUnknown
			}
			if state == storage.DeliveryFailed {
				reason = storage.DeliveryReasonUnavailable
			}
			must(h.t, h.r.Store.RecordOutcome(ctx, a, storage.DeliveryOutcome{State: state, Reason: reason, NextAt: h.r.now().Add(time.Minute)}, h.r.now()))
		}
	}
	n, err := h.r.Store.Notification(ctx, n.ID)
	must(h.t, err)
	return n
}

func seedLegacyPDF(h *harness, s contracts.Source, state storage.DeliveryState) (storage.Job, storage.Notification) {
	h.t.Helper()
	ctx := context.Background()
	must(h.t, h.r.Store.EnsureSourceWork(ctx, s.ID, ExtractionVersion))
	c, err := h.r.Store.ClaimDue(ctx, h.r.now(), h.r.now().Add(claimLease), []storage.JobKind{storage.ExtractionJob})
	must(h.t, err)
	key, err := storage.ReceiptAttemptKey(*c)
	must(h.t, err)
	a, err := h.r.Store.BeginReceiptAttempt(ctx, s.ID, key)
	must(h.t, err)
	input, err := extraction.OriginalReceiptInput(s, h.data)
	must(h.t, err)
	result, _ := h.r.Extractor.ExtractReceipt(ctx, input)
	if result.Status != "unsupported" || h.providerCalls.Load() != 0 {
		h.t.Fatal("legacy PDF must be unsupported without inference")
	}
	_, err = h.r.Store.FinishReceiptAttempt(ctx, a.ID, result)
	must(h.t, err)
	must(h.t, h.r.Store.CompleteExtraction(ctx, *c, a.ID, h.r.now()))
	// Released literal, independent of Plan/HistoricalReplies/current formatting.
	oldAction := notifications.NewAction(notifications.Action{Kind: notifications.Reply, ChatID: s.Key.ChatID, ChatType: "group", MessageID: s.Key.MessageID, SourceID: sourceID(s.ID), ResultID: sourceID(a.ID), Text: "PDF сохранён. Распознавание PDF пока не поддерживается. Можно прислать фото чека."})
	body, err := json.Marshal(struct{ Action notifications.Action }{oldAction})
	must(h.t, err)
	old, err := h.r.Store.EnsureNotification(ctx, storage.NotificationIntent{StableKey: fmt.Sprintf("output-v1:%x", sha256.Sum256(body)), SourceID: s.ID, ResultAttemptID: &a.ID, ChatID: s.Key.ChatID, MessageID: s.Key.MessageID, Kind: storage.TextNotification, Payload: body})
	must(h.t, err)
	old = setTextState(h, old, state)
	// Also pin the released stored acknowledgment identity. It must not repeat.
	stored := notifications.NewAction(notifications.Action{Kind: notifications.Reaction, ChatID: s.Key.ChatID, ChatType: "group", MessageID: s.Key.MessageID, SourceID: sourceID(s.ID), Emoji: "✍"})
	body, err = json.Marshal(struct{ Action notifications.Action }{stored})
	must(h.t, err)
	n, err := h.r.Store.EnsureNotification(ctx, storage.NotificationIntent{StableKey: fmt.Sprintf("output-v1:%x", sha256.Sum256(body)), SourceID: s.ID, ChatID: s.Key.ChatID, MessageID: s.Key.MessageID, Kind: storage.ReactionNotification, Payload: body})
	must(h.t, err)
	setTextState(h, n, storage.DeliverySent)
	must(h.t, h.r.WorkOne(ctx, storage.ArchiveJob))
	j, err := h.r.Store.Job(ctx, c.Job.ID)
	must(h.t, err)
	return j, old
}

// Seed the released album wire identity, without the current snapshot/planner.
// Both original members were captured; the photo was useful and PDF unsupported.
func seedLegacyAlbumStored(h *harness, photo, pdf contracts.Source, photoAttempt, pdfAttempt int64) {
	h.t.Helper()
	ctx := context.Background()
	state := identity([]string{
		sourceID(photo.ID) + ":stored:" + sourceID(photoAttempt) + ":useful:done",
		sourceID(pdf.ID) + ":stored:" + sourceID(pdfAttempt) + ":unsupported:done",
	})
	var after []int64
	seed := func(p intentPayload, source contracts.Source) storage.Notification {
		body, err := json.Marshal(p)
		must(h.t, err)
		n, err := h.r.Store.EnsureNotification(ctx, storage.NotificationIntent{StableKey: fmt.Sprintf("output-v1:%x", sha256.Sum256(body)), SourceID: source.ID, ChatID: source.Key.ChatID, MessageID: source.Key.MessageID, Kind: storage.ReactionNotification, Payload: body})
		must(h.t, err)
		return setTextState(h, n, storage.DeliverySent)
	}
	for _, s := range []contracts.Source{photo, pdf} {
		a := notifications.NewAction(notifications.Action{Kind: notifications.Reaction, ChatID: s.Key.ChatID, ChatType: "group", MessageID: s.Key.MessageID, SourceID: sourceID(s.ID)})
		n := seed(intentPayload{Action: a, AlbumState: state}, s)
		after = append(after, n.ID)
	}
	var statuses []string
	for i, s := range []contracts.Source{photo, pdf} {
		rid := photoAttempt
		if i == 1 {
			rid = pdfAttempt
		}
		statuses = append(statuses, identity(struct {
			ID              string
			Message         int64
			Capture         notifications.CaptureState
			Result          string
			Useful, Deleted bool
		}{sourceID(s.ID), s.Key.MessageID, notifications.Captured, sourceID(rid), i == 0, false}))
	}
	a := notifications.NewAction(notifications.Action{Kind: notifications.Reaction, ChatID: photo.Key.ChatID, ChatType: "group", MessageID: photo.Key.MessageID, SourceID: "album:" + *photo.MediaGroupID, ResultID: identity(statuses), Emoji: "✍"})
	seed(intentPayload{Action: a, AlbumState: state, After: after}, photo)
}

func TestPDFUpgradeHistoryAndOneSemanticOutcome(t *testing.T) {
	states := []storage.DeliveryState{storage.DeliveryPending, storage.DeliveryAttempted, storage.DeliverySent, storage.DeliveryAmbiguous, storage.DeliveryFailed}
	for _, album := range []string{"", "mixed"} {
		for _, oldState := range states {
			for _, newState := range states {
				t.Run(album+"/"+string(oldState)+"/"+string(newState), func(t *testing.T) {
					h := setup(t)
					ctx := context.Background()
					photoData, photoFixture := h.data, h.fixture
					s := savedPDF(h, 2, album)
					legacy, old := seedLegacyPDF(h, s, oldState)
					legacyRecord, err := h.r.Store.JobReceiptResult(ctx, legacy.ID)
					must(t, err)
					archiveBefore := h.job(s, storage.ArchiveJob)
					metadata, err := h.r.Store.SourceMetadata(ctx, s.ID)
					must(t, err)
					var photo contracts.Source
					var photoWork storage.SourceWorkSnapshot
					var photoRecord *storage.ReceiptRecord
					if album != "" {
						// Complete a real photo path before the document upgrade.
						photo = h.capture(h.accept(1, album, photoData, ""), photoData)
						must(t, h.r.Store.EnsureSourceWork(ctx, photo.ID, ExtractionVersion))
						pdfData, pdfFixture := h.data, h.fixture
						h.data, h.fixture = photoData, photoFixture
						must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
						must(t, h.r.WorkOne(ctx, storage.ArchiveJob))
						h.data, h.fixture = pdfData, pdfFixture
						photoWork, err = h.r.Store.SourceWork(ctx, photo.ID)
						must(t, err)
						photoRecord, err = h.r.Store.JobReceiptResult(ctx, h.job(photo, storage.ExtractionJob).ID)
						must(t, err)
						seedLegacyAlbumStored(h, photo, s, photoRecord.Attempt.ID, legacyRecord.Attempt.ID)
						// The already announced photo reply also stays immutable.
						must(t, h.r.Deliver(ctx))
					}
					calls, archives := h.providerCalls.Load(), h.archiveCalls.Load()
					h.restart() // before enqueue
					must(t, h.r.Reconcile(ctx))
					h.restart() // after enqueue, before provider
					must(t, h.r.Reconcile(ctx))
					must(t, h.r.PlanOutput(ctx))
					for _, n := range h.texts() {
						if n.Intent.SourceID == s.ID && n.ID != old.ID {
							t.Fatal("PDF pending fabricated an outcome")
						}
					}
					// The old pending notice is not current even before inference.
					var oldPayload intentPayload
					must(t, json.Unmarshal(old.Intent.Payload, &oldPayload))
					wanted, err := h.r.currentIntent(ctx, oldPayload, s)
					must(t, err)
					if wanted {
						t.Fatal("old deferred notice remained current")
					}
					h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
						if a.Kind == notifications.Reply && a.SourceID == sourceID(s.ID) {
							t.Error("pending native PDF sent old deferred text")
						}
						if a.Kind == notifications.Reaction {
							t.Error("pending upgrade changed historical acknowledgment")
						}
						return telegram.OutputOutcome{Status: telegram.OutputSent}
					})
					must(t, h.r.Deliver(ctx))
					for i := 0; i < 3; i++ {
						h.advance(3 * time.Second)
						must(t, h.r.Deliver(ctx))
					}
					must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
					job := pdfJob(h, s)
					if job.State != storage.JobDone || job.Attempts != 1 {
						t.Fatal("native job not completed once")
					}
					record, err := h.r.Store.JobReceiptResult(ctx, job.ID)
					must(t, err)
					if record == nil || len(record.Result.Rows) != 1 || record.Result.Rows[0].Evidence != nil || record.Result.Provenance.Document == nil || !record.Result.Provenance.Document.WholeOriginalIncluded || len(record.Result.Provenance.Images) != 0 || record.Result.Provenance.Coverage != (haiku.Coverage{}) {
						t.Fatal("native document/accepted named-row evidence missing")
					}
					h.restart() // after durable result, before planning
					must(t, h.r.Reconcile(ctx))
					must(t, h.r.PlanOutput(ctx))
					key := "output-pdf-v1:" + pdfUpgrade(s)
					native, err := h.r.Store.NotificationByKey(ctx, key)
					must(t, err)
					if native == nil {
						t.Fatal("missing semantic PDF outcome")
					}
					var p intentPayload
					must(t, json.Unmarshal(native.Intent.Payload, &p))
					if !strings.HasPrefix(p.Action.Text, "Прочитано позиций: 1.") || !strings.Contains(p.Action.Text, "Категории: продукты 1. Сумма 33,8500 EUR (по умолчанию)") || p.Action.ResultID != sourceID(record.Attempt.ID) {
						t.Fatal("PDF lost tentative summary/projection/binding")
					}
					beforeNative := setTextState(h, *native, newState)
					// Alternate formatter must select the first immutable chain in
					// every state, including pending and failed/ambiguous attempts.
					p.Action.Text = "Удалось прочитать часть данных: магазин: Synthetic Shop."
					p.Action = notifications.NewAction(p.Action)
					selected, err := h.r.ensure(ctx, planned{payload: p, sourceID: s.ID, resultID: job.ResultAttemptID})
					must(t, err)
					if !reflect.DeepEqual(selected, beforeNative) {
						t.Fatal("formatter reset semantic outcome")
					}
					h.restart()
					h.advance(time.Hour)
					sent, successReactions := 0, 0
					h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
						if album != "" && a.SourceID == sourceID(photo.ID) && a.Kind == notifications.Reply {
							t.Error("photo reply duplicated")
						}
						if a.SourceID == sourceID(s.ID) && a.Kind == notifications.Reply {
							sent++
							if strings.Contains(a.Text, "пока не поддерживается") {
								t.Error("deferred text resurrected")
							}
							n, err := h.r.Store.Notification(ctx, native.ID)
							must(t, err)
							if n.State != storage.DeliveryAttempted {
								t.Error("send preceded durable attempt")
							}
						}
						if a.Kind == notifications.Reaction && a.Emoji == "✍" {
							t.Error("stored acknowledgment duplicated")
						}
						if a.Emoji == notifications.ExtractedEmoji {
							successReactions++
						}
						return telegram.OutputOutcome{Status: telegram.OutputSent}
					})
					for i := 0; i < 2; i++ {
						must(t, h.r.Reconcile(ctx))
						must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
						must(t, h.r.WorkOne(ctx, storage.ArchiveJob))
						must(t, h.r.Deliver(ctx))
						h.advance(3 * time.Second)
						must(t, h.r.Deliver(ctx))
						h.restart()
						h.advance(25 * time.Hour)
					}
					want := 0
					if newState == storage.DeliveryPending {
						want = 1
					}
					if sent != want || successReactions != 1 || h.providerCalls.Load() != calls+1 || h.archiveCalls.Load() != archives {
						t.Fatal("duplicate inference/archive/outcome")
					}
					afterOld, err := h.r.Store.Notification(ctx, old.ID)
					must(t, err)
					if oldState == storage.DeliveryPending {
						old.NextAt = afterOld.NextAt
					}
					if !reflect.DeepEqual(old, afterOld) {
						t.Fatal("legacy payload/budget/history changed")
					}
					afterJob, err := h.r.Store.Job(ctx, legacy.ID)
					must(t, err)
					afterRecord, err := h.r.Store.JobReceiptResult(ctx, legacy.ID)
					must(t, err)
					afterSource, err := h.r.Blobs.VerifiedSource(ctx, s.Key)
					must(t, err)
					afterMetadata, err := h.r.Store.SourceMetadata(ctx, s.ID)
					must(t, err)
					if !reflect.DeepEqual(legacy, afterJob) || !reflect.DeepEqual(legacyRecord, afterRecord) || !reflect.DeepEqual(archiveBefore, h.job(s, storage.ArchiveJob)) || !reflect.DeepEqual(s, afterSource) || !reflect.DeepEqual(metadata, afterMetadata) {
						t.Fatal("upgrade mutated historical/source/archive evidence")
					}
					if album != "" {
						w, err := h.r.Store.SourceWork(ctx, photo.ID)
						must(t, err)
						r, err := h.r.Store.JobReceiptResult(ctx, h.job(photo, storage.ExtractionJob).ID)
						must(t, err)
						if !reflect.DeepEqual(w, photoWork) || !reflect.DeepEqual(r, photoRecord) {
							t.Fatal("photo work/raw/hash/budget changed")
						}
					}
				})
			}
		}
	}
}

func TestPDFLegacyUnfinishedJobsCannotInferOrSelectOutput(t *testing.T) {
	for _, state := range []string{"pending", "retry", "running", "expired", "parked"} {
		t.Run(state, func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			s := savedPDF(h, 1, "")
			must(t, h.r.Store.EnsureSourceWork(ctx, s.ID, ExtractionVersion))
			legacy := h.job(s, storage.ExtractionJob)
			var claim *storage.Claim
			if state != "pending" {
				var err error
				claim, err = h.r.Store.ClaimDue(ctx, h.r.now(), h.r.now().Add(claimLease), []storage.JobKind{storage.ExtractionJob})
				must(t, err)
				if state == "retry" {
					must(t, h.r.Store.RetryJob(ctx, *claim, storage.Retry{Reason: storage.ReasonUnavailable, NextAt: h.r.now().Add(time.Second)}, h.r.now()))
					h.advance(time.Second)
				}
				if state == "parked" {
					must(t, h.r.Store.ParkJob(ctx, *claim, storage.ReasonConfig, h.r.now()))
				}
			}
			must(t, h.r.Reconcile(ctx))
			h.restart()
			if state == "expired" {
				h.advance(claimLease + time.Second)
				_, err := h.r.Store.ReclaimExpired(ctx, h.r.now())
				must(t, err)
			}
			for i := 0; i < 2; i++ {
				must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			}
			if h.providerCalls.Load() != 1 || pdfJob(h, s).State != storage.JobDone {
				t.Fatal("legacy competed with native inference")
			}
			old, err := h.r.Store.Job(ctx, legacy.ID)
			must(t, err)
			if state == "running" {
				if old.State != storage.JobRunning {
					t.Fatal("live foreign lease changed")
				}
				h.advance(claimLease + time.Second)
				_, err = h.r.Store.ReclaimExpired(ctx, h.r.now())
				must(t, err)
				must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
				if err = h.r.Store.ParkJob(ctx, *claim, storage.ReasonConfig, h.r.now()); err != storage.ErrStaleClaim {
					t.Fatal("expired legacy token retained authority")
				}
			}
			old, err = h.r.Store.Job(ctx, legacy.ID)
			must(t, err)
			if old.State != storage.JobParked || old.Reason != storage.ReasonConfig {
				t.Fatal("legacy not fenced via ordinary park")
			}
			must(t, h.r.PlanOutput(ctx))
			if len(h.texts()) != 1 || h.providerCalls.Load() != 1 {
				t.Fatal("legacy selected for output/inference")
			}
		})
	}
}

func TestPDFWrongContractOnSelectedJobFailsClosed(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	s := savedPDF(h, 1, "")
	must(t, h.r.Reconcile(ctx))
	c, err := h.r.Store.ClaimDue(ctx, h.r.now(), h.r.now().Add(claimLease), []storage.JobKind{storage.ExtractionJob})
	must(t, err)
	key, err := storage.ReceiptAttemptKey(*c)
	must(t, err)
	a, err := h.r.Store.BeginReceiptAttempt(ctx, s.ID, key)
	must(t, err)
	// Valid sealed photo-mode unsupported evidence, deliberately on a PDF job.
	in, err := extraction.OriginalReceiptInput(s, h.data)
	must(t, err)
	result, _ := h.r.Extractor.ExtractReceipt(ctx, in)
	_, err = h.r.Store.FinishReceiptAttempt(ctx, a.ID, result)
	must(t, err)
	// Even a DONE snapshot must refuse this known photo contract on a PDF job.
	w, err := h.r.Store.SourceWork(ctx, s.ID)
	must(t, err)
	for i := range w.Jobs {
		if w.Jobs[i].ID == c.Job.ID {
			w.Jobs[i].State = storage.JobDone
			w.Jobs[i].ResultAttemptID = &a.ID
		}
	}
	ss, rs, _, _, err := h.r.snapshots(ctx, w, storage.InboxEntry{ChatType: "group"})
	must(t, err)
	for _, action := range notifications.Plan(ss, rs, nil) {
		if action.Kind == notifications.Reply || action.Emoji == notifications.ExtractedEmoji {
			t.Fatal("DONE wrong-contract snapshot produced output")
		}
	}
	h.advance(claimLease + time.Second)
	_, err = h.r.Store.ReclaimExpired(ctx, h.r.now())
	must(t, err)
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	if pdfJob(h, s).Reason != storage.ReasonVerificationFailed || h.providerCalls.Load() != 0 {
		t.Fatal("wrong contract reused or inferred past corrupt evidence")
	}
	must(t, h.r.PlanOutput(ctx))
	if len(h.texts()) != 0 {
		t.Fatal("wrong contract produced PDF guidance")
	}
}

func TestPDFResultCrashRecoveryAndRevocation(t *testing.T) {
	for _, boundary := range []string{"enqueue", "claim", "inference", "send", "result_crash"} {
		t.Run(boundary, func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			s := savedPDF(h, 1, "")
			if boundary == "enqueue" {
				h.gate.revoked.Store(true)
			}
			must(t, h.r.Reconcile(ctx))
			if boundary == "enqueue" {
				w, err := h.r.Store.SourceWork(ctx, s.ID)
				must(t, err)
				if len(w.Jobs) != 0 {
					t.Fatal("revoked backfill enqueued")
				}
				return
			}
			if boundary == "claim" {
				h.gate.revoked.Store(true)
			}
			if boundary == "inference" {
				checks := 0
				h.r.Gate = gateFunc(func(int64) bool { checks++; return checks == 1 })
			}
			if boundary == "result_crash" {
				parent, cancel := context.WithCancel(ctx)
				extractor := h.r.Extractor
				h.r.Extractor = extractorFunc(func(ctx context.Context, in haiku.Input) (haiku.ReceiptResult, error) {
					result, err := extractor.ExtractReceipt(ctx, in)
					cancel()
					return result, err
				})
				if err := h.r.WorkOne(parent, storage.ExtractionJob); err != context.Canceled {
					t.Fatal("expected interrupted transition")
				}
				h.restart()
				h.advance(claimLease + time.Second)
				_, err := h.r.Store.ReclaimExpired(ctx, h.r.now())
				must(t, err)
			}
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			if boundary == "claim" || boundary == "inference" {
				if h.providerCalls.Load() != 0 || pdfJob(h, s).Reason != storage.ReasonScopeRevoked {
					t.Fatal("revocation missed before inference")
				}
				return
			}
			if h.providerCalls.Load() != 1 || pdfJob(h, s).State != storage.JobDone {
				t.Fatal("persisted result not reused")
			}
			must(t, h.r.PlanOutput(ctx))
			h.gate.revoked.Store(true)
			h.r.Sender = senderFunc(func(context.Context, notifications.Action, telegram.Gate) telegram.OutputOutcome {
				t.Error("revoked send")
				return telegram.OutputOutcome{}
			})
			must(t, h.r.Deliver(ctx))
			h.restart()
			must(t, h.r.Reconcile(ctx))
			must(t, h.r.Deliver(ctx))
		})
	}
}

func TestPDFPolicyVersionsAndInput(t *testing.T) {
	if ExtractionVersion != "haiku-receipt-v1.original-as-is-v1.categories-v1" || PDFExtractionVersion != "haiku-pdf-receipt-v1.original-pdf-as-is-v1.categories-v1" {
		t.Fatal("released version drift")
	}
	h := setup(t)
	s := savedPDF(h, 1, "")
	in, err := policyFor(s).input(s, h.data)
	must(t, err)
	if in.Document == nil || !bytes.Equal(in.Document.Bytes, h.data) || len(in.Images) != 0 || in.Coverage != (haiku.Coverage{}) {
		t.Fatal("PDF constructed image evidence")
	}
	s.MIMEType = nil
	if policyFor(s).pdf || policyFor(s).version() != ExtractionVersion {
		t.Fatal("filename/bytes inferred a PDF source")
	}
}
