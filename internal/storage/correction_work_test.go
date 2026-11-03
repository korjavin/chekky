package storage

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/corrections"
)

func TestCorrectionPendingBaselineOrderedClaimsLeaseAndBoundedRetry(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	source := sourceFixture()
	id := acceptCorrectionSource(t, s, source, 42, false)
	event := acceptCorrection(t, s, correctionMessage(source, 42, 20, time.Second))
	if _, e := s.EffectiveReceipt(ctx, id); e != corrections.ErrUnavailable {
		t.Fatal("pending fabricated blank", e)
	}
	if claim, e := s.ClaimNextCorrection(ctx, workNow, workNow.Add(time.Minute)); e != nil || claim != nil {
		t.Fatal("pending recognition claimed", e)
	}
	stored, _ := s.CorrectionEvent(ctx, event.ID)
	if stored.Attempts != 0 {
		t.Fatal("pending spent provider attempt")
	}
	// Finish capture/extraction through existing contracts, then use the same
	// pending event. The baseline helper also confirms the actual sent summary.
	source, _, _ = correctionBaseline(t, s, dir)
	resumed, e := s.ClaimNextCorrection(ctx, workNow, workNow.Add(time.Minute))
	if e != nil || resumed == nil || resumed.EventID != event.ID {
		t.Fatal("pending event did not resume", e)
	}
	first := *resumed
	secondMessage := correctionMessage(source, 88, 21, time.Second)
	secondMessage.Reply = &MessageKey{source.Key.ChatID, 90}
	second := acceptCorrection(t, s, secondMessage)
	if claim, e := s.ClaimNextCorrection(ctx, workNow, workNow.Add(time.Minute)); e != nil || claim != nil {
		t.Fatal("concurrent same source claimed", e)
	}
	s.Close()
	s = openTest(t, dir)
	now := workNow.Add(time.Minute)
	reclaimed, e := s.ClaimNextCorrection(ctx, now, now.Add(time.Minute))
	if e != nil || reclaimed == nil || reclaimed.EventID != first.EventID || reclaimed.Token == first.Token {
		t.Fatal("lease recovery", e)
	}
	if _, e = s.FinishCorrection(ctx, first, "no_correction", nil, correctionEvidence, now); e != ErrStaleClaim {
		t.Fatal("expired worker completed", e)
	}
	if e = s.RetryCorrection(ctx, *reclaimed, Retry{Reason: ReasonRateLimited, NextAt: now.Add(time.Second)}, now); e != nil {
		t.Fatal(e)
	}
	now = now.Add(time.Second)
	last, e := s.ClaimNextCorrection(ctx, now, now.Add(time.Minute))
	if e != nil || last == nil || last.EventID != first.EventID {
		t.Fatal("third attempt", e)
	}
	// A third in-flight crash closes the exhausted event before selecting next.
	now = now.Add(time.Minute)
	claim, e := s.ClaimNextCorrection(ctx, now, now.Add(time.Minute))
	if e != nil || claim == nil || claim.EventID != second.ID {
		t.Fatal("exhausted event blocked ordered work", e)
	}
	failed, e := s.CorrectionOutcome(ctx, first.EventID)
	if e != nil || failed.Kind != "failed" {
		t.Fatal("missing durable failure", e)
	}
	question := "Synthetic question?"
	out, e := s.FinishCorrection(ctx, *claim, "clarification", &question, correctionEvidence, now)
	if e != nil || out.Question == nil || *out.Question != question {
		t.Fatal("clarification", e)
	}
	duplicate, e := s.FinishCorrection(ctx, *claim, "no_correction", nil, correctionEvidence, now)
	if e != nil || !reflect.DeepEqual(duplicate, out) {
		t.Fatal("terminal outcome changed", e)
	}
	due, e := s.DueCorrectionOutputs(ctx, 10)
	if e != nil || len(due) != 1 || due[0].EventID != second.ID {
		t.Fatal("silent failure became output", e)
	}
}

func TestCorrectionOutputCrashAmbiguityAndSuccessOnlyReferences(t *testing.T) {
	for _, state := range []DeliveryState{DeliveryAttempted, DeliveryAmbiguous, DeliveryFailed, DeliverySent} {
		t.Run(string(state), func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			s := openTest(t, dir)
			source, _, _ := correctionBaseline(t, s, dir)
			out := applyCorrection(t, s, source, 20, corrections.Patch{Total: corrections.Field{Present: true, Value: ptr("23.40")}})
			a, e := s.MarkCorrectionOutputAttempted(ctx, out.EventID, workNow)
			if e != nil {
				t.Fatal(e)
			}
			ref := SentReference{ChatID: source.Key.ChatID, MessageID: 91, SourceID: source.ID, Kind: CorrectionSummaryReference}
			if state != DeliveryAttempted {
				reason := DeliveryReasonSent
				if state == DeliveryAmbiguous {
					reason = DeliveryReasonTimeout
				}
				if state == DeliveryFailed {
					reason = DeliveryReasonRejected
				}
				delivery := DeliveryOutcome{State: state, Reason: reason, NextAt: workNow.Add(time.Minute), SentReference: &ref}
				if state != DeliverySent {
					if e = s.RecordCorrectionOutput(ctx, a, delivery, workNow); e != corrections.ErrInvalid {
						t.Fatal("unsent reference allowed", e)
					}
					delivery.SentReference = nil
				} else {
					wrong := ref
					wrong.ChatID--
					delivery.SentReference = &wrong
					if e = s.RecordCorrectionOutput(ctx, a, delivery, workNow); e != corrections.ErrInvalid {
						t.Fatal("foreign chat map", e)
					}
					wrong = ref
					wrong.SourceID++
					delivery.SentReference = &wrong
					if e = s.RecordCorrectionOutput(ctx, a, delivery, workNow); e != corrections.ErrInvalid {
						t.Fatal("foreign source map", e)
					}
					delivery.SentReference = &ref
				}
				if e = s.RecordCorrectionOutput(ctx, a, delivery, workNow); e != nil {
					t.Fatal(e)
				}
			}
			s.Close()
			s = openTest(t, dir)
			due, e := s.DueCorrectionOutputs(ctx, 10)
			if e != nil || len(due) != 0 {
				t.Fatal("attempted text retried", e)
			}
			if _, e = s.MarkCorrectionOutputAttempted(ctx, out.EventID, workNow.Add(time.Hour)); e != ErrNotificationSuppressed {
				t.Fatal("output sent twice", e)
			}
			mapping, e := s.BotMessageReference(ctx, MessageKey{ref.ChatID, ref.MessageID})
			if e != nil || ((mapping != nil) != (state == DeliverySent)) {
				t.Fatal("success-only reference mapping", e)
			}
		})
	}
}

func TestSummaryReferenceCompletionAtomicityAndReactionRejection(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	source, _, machine := correctionBaseline(t, s, dir)
	n, e := s.EnsureNotification(ctx, NotificationIntent{StableKey: "another-summary", SourceID: source.ID, ChatID: source.Key.ChatID, MessageID: source.Key.MessageID, ResultAttemptID: &machine.Attempt.ID, Kind: TextNotification, Payload: []byte("synthetic summary")})
	if e != nil {
		t.Fatal(e)
	}
	a, e := s.MarkAttempted(ctx, n.ID, workNow, workNow.Add(time.Minute))
	if e != nil {
		t.Fatal(e)
	}
	ref := SentReference{ChatID: source.Key.ChatID, MessageID: 92, SourceID: source.ID, Kind: SummaryReference}
	if _, e = s.db.Exec(`CREATE TRIGGER outcome_failure BEFORE UPDATE ON work_notifications BEGIN SELECT RAISE(ABORT,'synthetic'); END`); e != nil {
		t.Fatal(e)
	}
	if e = s.RecordOutcome(ctx, a, DeliveryOutcome{State: DeliverySent, Reason: DeliveryReasonSent, SentReference: &ref}, workNow); e != ErrLedger {
		t.Fatal("output transaction failed", e)
	}
	if mapping, e := s.BotMessageReference(ctx, MessageKey{ref.ChatID, ref.MessageID}); e != nil || mapping != nil {
		t.Fatal("reference survived failed success commit", e)
	}
	if _, e = s.db.Exec(`DROP TRIGGER outcome_failure`); e != nil {
		t.Fatal(e)
	}
	for _, state := range []DeliveryState{DeliveryFailed, DeliveryAmbiguous} {
		reason := DeliveryReasonRejected
		if state == DeliveryAmbiguous {
			reason = DeliveryReasonTimeout
		}
		if e = s.RecordOutcome(ctx, a, DeliveryOutcome{State: state, Reason: reason, NextAt: workNow.Add(time.Minute), SentReference: &ref}, workNow); e != ErrWorkInvalid {
			t.Fatal("unsent summary mapped", e)
		}
	}
	if e = s.RecordOutcome(ctx, a, DeliveryOutcome{State: DeliverySent, Reason: DeliveryReasonSent, SentReference: &ref}, workNow); e != nil {
		t.Fatal(e)
	}
	reaction, e := s.EnsureNotification(ctx, NotificationIntent{StableKey: "synthetic-reaction", SourceID: source.ID, ChatID: source.Key.ChatID, MessageID: source.Key.MessageID, Kind: ReactionNotification, Payload: []byte("synthetic reaction")})
	if e != nil {
		t.Fatal(e)
	}
	ra, e := s.MarkAttempted(ctx, reaction.ID, workNow, workNow.Add(time.Minute))
	if e != nil {
		t.Fatal(e)
	}
	if e = s.RecordOutcome(ctx, ra, DeliveryOutcome{State: DeliverySent, Reason: DeliveryReasonSent, SentReference: &ref}, workNow); e != ErrWorkInvalid {
		t.Fatal("reaction fabricated summary", e)
	}
	// Same message ID in another chat is distinct, but source/chat mismatch is rejected.
	mapped, e := s.BotMessageReference(ctx, MessageKey{source.Key.ChatID, 90})
	if e != nil || mapped == nil || mapped.SourceID != source.ID {
		t.Fatal("confirmed original reference lost", e)
	}
	execReject(t, s, `INSERT OR REPLACE INTO bot_message_references SELECT * FROM bot_message_references WHERE message_id=90`)
}

func TestCorrectionSilentAndClarificationMappedReply(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	source, _, _ := correctionBaseline(t, s, dir)
	claim := correctionClaim(t, s, source, 20)
	if _, e := s.FinishCorrection(ctx, claim, "no_correction", nil, correctionEvidence, workNow); e != nil {
		t.Fatal(e)
	}
	if due, e := s.DueCorrectionOutputs(ctx, 10); e != nil || len(due) != 0 {
		t.Fatal("chatter emitted output", e)
	}
	claim = correctionClaim(t, s, source, 21)
	question := "Synthetic question?"
	out, e := s.FinishCorrection(ctx, claim, "clarification", &question, correctionEvidence, workNow)
	if e != nil {
		t.Fatal(e)
	}
	a, e := s.MarkCorrectionOutputAttempted(ctx, out.EventID, workNow)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.RecordCorrectionOutput(ctx, a, DeliveryOutcome{State: DeliverySent, Reason: DeliveryReasonSent, SentReference: &SentReference{ChatID: source.Key.ChatID, MessageID: 93, SourceID: source.ID, Kind: ClarificationReference}}, workNow); e != nil {
		t.Fatal(e)
	}
	m := correctionMessage(source, 88, 22, 48*time.Hour)
	m.Reply = &MessageKey{source.Key.ChatID, 93}
	if event := acceptCorrection(t, s, m); event.SourceID == nil || *event.SourceID != source.ID || event.Resolution != "reply" {
		t.Fatal("clarification reference didn't select original source")
	}
}

func TestCorrectionTerminalUnavailableBaselineCanFinishWithoutBlankReceipt(t *testing.T) {
	for _, mode := range []string{"pending_capture", "oversize", "fetch_failed", "pending_extraction", "empty", "unsupported", "parked", "newer_pending", "standalone_empty", "standalone_pending"} {
		t.Run(mode, func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			s := openTest(t, dir)
			source := sourceFixture()
			id := acceptCorrectionSource(t, s, source, 42, false)
			event := acceptCorrection(t, s, correctionMessage(source, 42, 20, time.Second))
			switch mode {
			case "oversize":
				if e := s.FinishTelegramCapture(ctx, id, "oversize"); e != nil {
					t.Fatal(e)
				}
			case "fetch_failed":
				for i := 0; i < MaxFetchAttempts; i++ {
					if e := s.BeginTelegramFetch(ctx, id); e != nil {
						t.Fatal(e)
					}
				}
			case "pending_capture":
			case "standalone_empty", "standalone_pending":
				_, in := storedReceiptFixture(t, s, dir)
				a, e := s.BeginReceiptAttempt(ctx, id, "standalone-empty")
				if e != nil {
					t.Fatal(e)
				}
				if _, e = s.FinishReceiptAttempt(ctx, a.ID, receiptResultFixture(t, in, receiptNulls, "", true, 200, "end_turn")); e != nil {
					t.Fatal(e)
				}
				if mode == "standalone_pending" {
					if _, e = s.BeginReceiptAttempt(ctx, id, "standalone-pending"); e != nil {
						t.Fatal(e)
					}
				}
			default:
				_, in := storedReceiptFixture(t, s, dir)
				if e := s.EnsureSourceWork(ctx, id, "v1"); e != nil {
					t.Fatal(e)
				}
				if mode != "pending_extraction" {
					job := workClaim(t, s, ExtractionJob, workNow)
					if mode == "parked" {
						if e := s.ParkJob(ctx, job, ReasonAuth, workNow); e != nil {
							t.Fatal(e)
						}
					} else {
						key, e := ReceiptAttemptKey(job)
						if e != nil {
							t.Fatal(e)
						}
						a, e := s.BeginReceiptAttempt(ctx, id, key)
						if e != nil {
							t.Fatal(e)
						}
						if mode == "unsupported" {
							in.Images[0].MediaType = "image/gif"
						}
						result := receiptResultFixture(t, in, receiptNulls, "", true, 200, "end_turn")
						if mode == "unsupported" && result.Status != "unsupported" {
							t.Fatal("unsupported fixture")
						}
						if _, e = s.FinishReceiptAttempt(ctx, a.ID, result); e != nil {
							t.Fatal(e)
						}
						if e = s.CompleteExtraction(ctx, job, a.ID, workNow); e != nil {
							t.Fatal(e)
						}
					}
					if mode == "newer_pending" {
						if e := s.EnsureSourceWork(ctx, id, "v2"); e != nil {
							t.Fatal(e)
						}
					}
				}
			}
			s.Close()
			s = openTest(t, dir)
			if _, e := s.EffectiveReceipt(ctx, id); e != corrections.ErrUnavailable {
				t.Fatal("unavailable fabricated receipt", e)
			}
			claim, e := s.ClaimNextCorrection(ctx, workNow, workNow.Add(time.Minute))
			if e != nil {
				t.Fatal(e)
			}
			if mode == "pending_capture" || mode == "pending_extraction" || mode == "newer_pending" || mode == "standalone_pending" {
				if claim != nil {
					t.Fatal("pending baseline consumed attempt")
				}
				return
			}
			if claim == nil || !claim.BaselineUnavailable || claim.EventID != event.ID {
				t.Fatal("terminal baseline cannot finish")
			}
			question := "Synthetic receipt unavailable?"
			out, e := s.FinishCorrection(ctx, *claim, "clarification", &question, correctionEvidence, workNow)
			if e != nil || out.Kind != "clarification" {
				t.Fatal("terminal clarification", e)
			}
			if duplicate, e := s.FinishCorrection(ctx, *claim, "clarification", &question, correctionEvidence, workNow); e != nil || duplicate.Key() != out.Key() {
				t.Fatal("duplicate terminal completion", e)
			}
			if again, e := s.ClaimNextCorrection(ctx, workNow, workNow.Add(time.Minute)); e != nil || again != nil {
				t.Fatal("terminal event stranded/rescanned", e)
			}
			var revisions int
			_ = s.db.QueryRow(`SELECT count(*) FROM correction_revisions`).Scan(&revisions)
			if revisions != 0 {
				t.Fatal("terminal baseline fabricated overlay")
			}
		})
	}
}
