package storage

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"
)

func notificationFixture(t *testing.T, s *Store, kind NotificationKind, key string) Notification {
	t.Helper()
	source := sourceFixture()
	source.ID = recordSource(t, s, source)
	n, e := s.EnsureNotification(context.Background(), NotificationIntent{StableKey: key, SourceID: source.ID, ChatID: source.Key.ChatID, MessageID: source.Key.MessageID, Kind: kind, Payload: []byte("synthetic payload")})
	if e != nil {
		t.Fatal(e)
	}
	return n
}
func TestWorkNotificationIntentImmutableAndConflictingReuse(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	id, in := storedReceiptFixture(t, s, dir)
	source, e := s.Source(ctx, id)
	if e != nil {
		t.Fatal(e)
	}
	a, e := s.BeginReceiptAttempt(ctx, id, "summary")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.FinishReceiptAttempt(ctx, a.ID, receiptResultFixture(t, in, receiptNulls, receiptRow, true, 200, "end_turn")); e != nil {
		t.Fatal(e)
	}
	want := NotificationIntent{StableKey: "source:1:summary:v1", SourceID: id, ResultAttemptID: &a.ID, ChatID: source.Key.ChatID, MessageID: source.Key.MessageID, Kind: TextNotification, Payload: []byte("synthetic approximate summary")}
	n, e := s.EnsureNotification(ctx, want)
	if e != nil {
		t.Fatal(e)
	}
	again, e := s.EnsureNotification(ctx, want)
	if e != nil || !reflect.DeepEqual(n, again) {
		t.Fatal("idempotence", e)
	}
	for _, change := range []func(*NotificationIntent){func(i *NotificationIntent) { i.SourceID++ }, func(i *NotificationIntent) { i.ResultAttemptID = nil }, func(i *NotificationIntent) { i.ChatID-- }, func(i *NotificationIntent) { i.MessageID++ }, func(i *NotificationIntent) { i.Kind = ReactionNotification }, func(i *NotificationIntent) { i.Payload = []byte("different") }} {
		changed := want
		change(&changed)
		if _, e = s.EnsureNotification(ctx, changed); e != ErrNotificationConflict {
			t.Fatal("conflicting reuse", e)
		}
	}
	other := sourceFixture()
	other.Key.MessageID = 2
	otherID := recordSource(t, s, other)
	wrong := want
	wrong.StableKey = "different-key"
	wrong.SourceID = otherID
	wrong.MessageID = 2
	if _, e = s.EnsureNotification(ctx, wrong); e != ErrWorkEvidence {
		t.Fatal("foreign result reference", e)
	}
	wrong = want
	wrong.StableKey = "wrong-target"
	wrong.ChatID--
	if _, e = s.EnsureNotification(ctx, wrong); e != ErrWorkEvidence {
		t.Fatal("unrelated chat target", e)
	}
	execReject(t, s, `UPDATE work_notifications SET payload=x'01' WHERE id=?`, n.ID)
	execReject(t, s, `DELETE FROM work_notifications WHERE id=?`, n.ID)
	execReject(t, s, `INSERT OR REPLACE INTO work_notifications(stable_key,source_id,result_attempt_id,chat_id,message_id,kind,payload) SELECT stable_key,source_id,result_attempt_id,chat_id,message_id,kind,payload FROM work_notifications WHERE id=?`, n.ID)
}
func TestWorkTextAttemptCrashAndAmbiguousRestartSuppressed(t *testing.T) {
	for _, outcome := range []DeliveryState{DeliveryAttempted, DeliveryAmbiguous, DeliveryFailed, DeliverySent} {
		t.Run(string(outcome), func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			s := openTest(t, dir)
			n := notificationFixture(t, s, TextNotification, "text-summary")
			a, e := s.MarkAttempted(ctx, n.ID, workNow, workNow.Add(time.Minute))
			if e != nil {
				t.Fatal(e)
			}
			if outcome != DeliveryAttempted {
				reason := DeliveryReasonTimeout
				if outcome == DeliveryFailed {
					reason = DeliveryReasonRejected
				}
				if outcome == DeliverySent {
					reason = DeliveryReasonSent
				}
				if e = s.RecordOutcome(ctx, a, DeliveryOutcome{State: outcome, Reason: reason, NextAt: workNow.Add(time.Minute)}, workNow); e != nil {
					t.Fatal(e)
				}
			}
			s.Close()
			s = openTest(t, dir)
			due, e := s.DueNotifications(ctx, workNow.Add(time.Hour), 10)
			if e != nil || len(due) != 0 {
				t.Fatal("text scheduled again", due, e)
			}
			if _, e = s.MarkAttempted(ctx, n.ID, workNow.Add(time.Hour), workNow.Add(2*time.Hour)); e != ErrNotificationSuppressed {
				t.Fatal("blind text resend", e)
			}
			saved, e := s.EnsureNotification(ctx, n.Intent)
			if e != nil || saved.State != outcome || saved.Attempts != 1 {
				t.Fatal("ensure reset suppression", saved, e)
			}
		})
	}
}
func TestWorkReactionsRetryCrashAndFenceOldOutcomes(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	n := notificationFixture(t, s, ReactionNotification, "reaction-target")
	first, e := s.MarkAttempted(ctx, n.ID, workNow, workNow.Add(time.Minute))
	if e != nil {
		t.Fatal(e)
	}
	s.Close()
	s = openTest(t, dir)
	if _, e = s.MarkAttempted(ctx, n.ID, workNow.Add(time.Second), workNow.Add(time.Minute)); e != ErrNotificationSuppressed {
		t.Fatal("concurrent reaction", e)
	}
	second, e := s.MarkAttempted(ctx, n.ID, workNow.Add(time.Minute), workNow.Add(2*time.Minute))
	if e != nil || first.Token == second.Token {
		t.Fatal("reaction not reclaimed", e)
	}
	if e = s.RecordOutcome(ctx, first, DeliveryOutcome{State: DeliverySent, Reason: DeliveryReasonSent}, workNow.Add(time.Minute)); e != ErrStaleClaim {
		t.Fatal("stale outcome replaced newer attempt", e)
	}
	if e = s.RecordOutcome(ctx, second, DeliveryOutcome{State: DeliveryAmbiguous, Reason: DeliveryReasonTimeout, NextAt: workNow.Add(3 * time.Minute)}, workNow.Add(time.Minute)); e != nil {
		t.Fatal(e)
	}
	s.Close()
	s = openTest(t, dir)
	due, e := s.DueNotifications(ctx, workNow.Add(2*time.Minute), 10)
	if e != nil || len(due) != 0 {
		t.Fatal("reaction retry early", e)
	}
	due, e = s.DueNotifications(ctx, workNow.Add(3*time.Minute), 10)
	if e != nil || len(due) != 1 {
		t.Fatal("reaction retry missing", e)
	}
	third, e := s.MarkAttempted(ctx, n.ID, workNow.Add(3*time.Minute), workNow.Add(4*time.Minute))
	if e != nil {
		t.Fatal(e)
	}
	if e = s.RecordOutcome(ctx, third, DeliveryOutcome{State: DeliveryFailed, Reason: DeliveryReasonUnavailable, NextAt: workNow.Add(4 * time.Minute)}, workNow.Add(3*time.Minute)); e != nil {
		t.Fatal(e)
	}
	fourth, e := s.MarkAttempted(ctx, n.ID, workNow.Add(4*time.Minute), workNow.Add(5*time.Minute))
	if e != nil {
		t.Fatal(e)
	}
	if e = s.RecordOutcome(ctx, fourth, DeliveryOutcome{State: DeliverySent, Reason: DeliveryReasonSent}, workNow.Add(4*time.Minute)); e != nil {
		t.Fatal(e)
	}
	if due, e = s.DueNotifications(ctx, workNow.Add(time.Hour), 10); e != nil || len(due) != 0 {
		t.Fatal("sent reaction retried", e)
	}
	saved, e := s.Notification(ctx, n.ID)
	if e != nil || saved.Attempts != 4 || saved.Reason != DeliveryReasonSent {
		t.Fatal("delivery history lost", e)
	}
}
func TestWorkConcurrentPreSendGateAndSafeDiagnostics(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	first, second := openTest(t, dir), openTest(t, dir)
	n := notificationFixture(t, first, TextNotification, "once")
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, s := range []*Store{first, second} {
		wg.Add(1)
		go func(s *Store) {
			defer wg.Done()
			_, e := s.MarkAttempted(ctx, n.ID, workNow, workNow.Add(time.Minute))
			errs <- e
		}(s)
	}
	wg.Wait()
	close(errs)
	success, suppressed := 0, 0
	for e := range errs {
		if e == nil {
			success++
		} else if e == ErrNotificationSuppressed {
			suppressed++
		} else {
			t.Fatal(e)
		}
	}
	if success != 1 || suppressed != 1 {
		t.Fatal("non-atomic pre-send", success, suppressed)
	}
	saved, e := first.Notification(ctx, n.ID)
	if e != nil {
		t.Fatal(e)
	}
	a := DeliveryAttempt{Notification: saved, Token: saved.Token}
	if e = first.RecordOutcome(ctx, a, DeliveryOutcome{State: DeliveryFailed, Reason: DeliveryReason("secret provider text"), NextAt: workNow.Add(time.Minute)}, workNow); e != ErrWorkInvalid {
		t.Fatal("unsafe diagnostic allowed", e)
	}
	// SQLite failures also return constant diagnostics without private payload/key.
	if _, e = first.db.Exec(`CREATE TRIGGER private_error BEFORE UPDATE ON work_notifications BEGIN SELECT RAISE(ABORT,'private payload'); END`); e != nil {
		t.Fatal(e)
	}
	if e = first.RecordOutcome(ctx, a, DeliveryOutcome{State: DeliverySent, Reason: DeliveryReasonSent}, workNow); e != ErrLedger {
		t.Fatal("raw SQLite error escaped", e)
	}
}
