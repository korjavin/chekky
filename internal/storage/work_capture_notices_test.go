package storage

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
)

func captureNoticeFixture(t *testing.T, s *Store, outcome string, attempts int, saveFailed bool) (CaptureFailureNotice, contracts.Source) {
	t.Helper()
	ctx := context.Background()
	source, metadata := pendingFixture(1), metadataFixture()
	if e := s.AcceptTelegram(ctx, 0, 102, &source, "supergroup", nil, &metadata); e != nil {
		t.Fatal(e)
	}
	got, e := s.SourceByKey(ctx, source.Key)
	if e != nil {
		t.Fatal(e)
	}
	for i := 0; i < attempts; i++ {
		if e = s.BeginTelegramFetch(ctx, got.ID); e != nil {
			t.Fatal(e)
		}
	}
	if outcome == "oversize" {
		if e = s.FinishTelegramCapture(ctx, got.ID, outcome); e != nil {
			t.Fatal(e)
		}
	}
	if saveFailed {
		if e = s.failSourceCapture(ctx, got.ID); e != nil {
			t.Fatal(e)
		}
	}
	got, e = s.Source(ctx, got.ID)
	if e != nil {
		t.Fatal(e)
	}
	return CaptureFailureNotice{StableKey: "synthetic:capture-failure", SourceID: got.ID, ChatID: got.Key.ChatID, MessageID: got.Key.MessageID, Failure: CaptureFailure(outcome), Payload: []byte("synthetic not-saved text action")}, got
}

func TestWorkCaptureFailureTerminalTextAndProvenance(t *testing.T) {
	for _, tc := range []struct {
		name, outcome string
		attempts      int
		saveFailed    bool
	}{
		{"oversize_pending", "oversize", 0, false}, {"oversize_save_failed", "oversize", 1, true},
		{"exhausted_pending", "fetch_failed", MaxFetchAttempts, false}, {"exhausted_save_failed", "fetch_failed", MaxFetchAttempts, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			s := openTest(t, dir)
			in, before := captureNoticeFixture(t, s, tc.outcome, tc.attempts, tc.saveFailed)
			meta, e := s.SourceMetadata(ctx, before.ID)
			if e != nil {
				t.Fatal(e)
			}
			inbox, e := s.TelegramInbox(ctx)
			if e != nil {
				t.Fatal(e)
			}
			n, e := s.EnsureCaptureFailureNotification(ctx, in)
			if e != nil {
				t.Fatal(e)
			}
			if n.Intent.Kind != TextNotification || n.Intent.ResultAttemptID != nil || n.Intent.CaptureFailure != in.Failure || n.State != DeliveryPending {
				t.Fatal("failure intent shape", n)
			}
			again, e := s.EnsureCaptureFailureNotification(ctx, in)
			if e != nil || !reflect.DeepEqual(n, again) {
				t.Fatal("idempotence", e)
			}
			for _, change := range []func(*CaptureFailureNotice){func(n *CaptureFailureNotice) { n.SourceID++ }, func(n *CaptureFailureNotice) { n.ChatID-- }, func(n *CaptureFailureNotice) { n.MessageID++ }, func(n *CaptureFailureNotice) { n.Payload = []byte("different") }, func(n *CaptureFailureNotice) {
				if n.Failure == CaptureFailureOversize {
					n.Failure = CaptureFailureFetchFailed
				} else {
					n.Failure = CaptureFailureOversize
				}
			}} {
				changed := in
				change(&changed)
				if _, e = s.EnsureCaptureFailureNotification(ctx, changed); e != ErrNotificationConflict {
					t.Fatal("conflicting reuse", e)
				}
			}
			// Neither entry point can reinterpret this key as a saved/result/reaction notice.
			normal := n.Intent
			normal.CaptureFailure = ""
			if _, e = s.EnsureNotification(ctx, normal); e != ErrNotificationConflict {
				t.Fatal("failure key reused as success", e)
			}
			if _, e = s.EnsureNotification(ctx, n.Intent); e != ErrWorkInvalid {
				t.Fatal("broad failure bypass", e)
			}
			normal.StableKey = "new-stored-text"
			if _, e = s.EnsureNotification(ctx, normal); e != ErrWorkEvidence {
				t.Fatal("unstored ordinary text", e)
			}
			normal.Kind = ReactionNotification
			if _, e = s.EnsureNotification(ctx, normal); e != ErrWorkEvidence {
				t.Fatal("unstored reaction", e)
			}
			if e = s.EnsureSourceWork(ctx, before.ID, "v1"); e != ErrWorkInvalid {
				t.Fatal("failed capture enqueued work", e)
			}
			if _, e = s.BeginReceiptAttempt(ctx, before.ID, "invented"); e == nil {
				t.Fatal("failed capture acquired result")
			}
			if e = s.CompleteArchive(ctx, Claim{Job: Job{ID: 1}, Token: "fake"}, VerifiedArchive{Verified: true, SourceID: before.ID}, workNow); e != ErrStaleClaim {
				t.Fatal("notice completed fake archive", e)
			}
			if e = s.CompleteExtraction(ctx, Claim{Job: Job{ID: 1}, Token: "fake"}, 1, workNow); e != ErrStaleClaim {
				t.Fatal("notice completed fake extraction", e)
			}
			snap, e := s.SourceWork(ctx, before.ID)
			if e != nil || len(snap.Jobs) != 0 || !reflect.DeepEqual(snap.Source, before) || snap.Source.SHA256 != nil || snap.Source.BlobPath != nil || snap.Source.ByteSize != nil {
				t.Fatal("failure fabricated source/work", snap, e)
			}
			afterMeta, e := s.SourceMetadata(ctx, before.ID)
			if e != nil || !reflect.DeepEqual(meta, afterMeta) {
				t.Fatal("metadata changed", e)
			}
			afterInbox, e := s.TelegramInbox(ctx)
			if e != nil || !reflect.DeepEqual(inbox, afterInbox) {
				t.Fatal("inbox/retry reset", e)
			}
			if offset, e := s.TelegramOffset(ctx); e != nil || offset != 102 {
				t.Fatal("cursor changed", e)
			}
			if _, e = os.Stat(filepath.Join(dir, "originals")); !os.IsNotExist(e) {
				t.Fatal("notice invented blob/journal", e)
			}
			execReject(t, s, `UPDATE work_notifications SET capture_failure='' WHERE id=?`, n.ID)
			execReject(t, s, `INSERT INTO work_notifications(stable_key,source_id,chat_id,message_id,kind,payload,capture_failure) VALUES('reaction-bypass',?,?,?,'reaction',x'01','oversize')`, before.ID, in.ChatID, in.MessageID)
		})
	}
}

func TestWorkCaptureFailureRejectsPrematureUnknownAndMismatched(t *testing.T) {
	for attempts := 0; attempts < MaxFetchAttempts; attempts++ {
		t.Run(string(rune('0'+attempts)), func(t *testing.T) {
			ctx := context.Background()
			s := openTest(t, t.TempDir())
			in, _ := captureNoticeFixture(t, s, "fetch_failed", attempts, true)
			// FinishTelegramCapture cannot convert an unexhausted attempt to terminal.
			if e := s.FinishTelegramCapture(ctx, in.SourceID, "fetch_failed"); e != nil {
				t.Fatal(e)
			}
			if _, e := s.EnsureCaptureFailureNotification(ctx, in); e != ErrWorkEvidence {
				t.Fatal("premature failure", attempts, e)
			}
			in.Failure = CaptureFailureOversize
			if _, e := s.EnsureCaptureFailureNotification(ctx, in); e != ErrWorkEvidence {
				t.Fatal("wrong signal", e)
			}
		})
	}
	ctx := context.Background()
	s := openTest(t, t.TempDir())
	in, _ := captureNoticeFixture(t, s, "oversize", 0, false)
	for _, change := range []func(*CaptureFailureNotice){func(n *CaptureFailureNotice) { n.SourceID = 999 }, func(n *CaptureFailureNotice) { n.ChatID-- }, func(n *CaptureFailureNotice) { n.MessageID++ }} {
		changed := in
		change(&changed)
		if _, e := s.EnsureCaptureFailureNotification(ctx, changed); e != ErrWorkEvidence {
			t.Fatal("unknown/mismatched target", e)
		}
	}
	for _, signal := range []CaptureFailure{"", "pending", "captured", "stored", "useful", "sent", "reaction", "private provider error"} {
		changed := in
		changed.Failure = signal
		if _, e := s.EnsureCaptureFailureNotification(ctx, changed); e != ErrWorkInvalid {
			t.Fatal("invalid/success signal", signal, e)
		}
	}
	for _, change := range []func(*CaptureFailureNotice){func(n *CaptureFailureNotice) { n.StableKey = "invalid key" }, func(n *CaptureFailureNotice) { n.Payload = nil }, func(n *CaptureFailureNotice) { n.Payload = make([]byte, 16385) }} {
		changed := in
		change(&changed)
		if _, e := s.EnsureCaptureFailureNotification(ctx, changed); e != ErrWorkInvalid {
			t.Fatal("invalid intent", e)
		}
	}
	// A pre-inbox historical pending source cannot use this exception either.
	old := pendingFixture(2)
	old.ID = recordSource(t, s, old)
	in.SourceID = old.ID
	in.MessageID = old.Key.MessageID
	if _, e := s.EnsureCaptureFailureNotification(ctx, in); e != ErrWorkEvidence {
		t.Fatal("no inbox accepted", e)
	}
	var count int
	if e := s.db.QueryRow(`SELECT count(*) FROM work_notifications`).Scan(&count); e != nil || count != 0 {
		t.Fatal("rejection left intent", count, e)
	}
}

func TestWorkCaptureFailureRecoverySuppressesStaleNotSavedText(t *testing.T) {
	for _, recoverStored := range []bool{false, true} {
		t.Run(map[bool]string{false: "inbox_changed", true: "source_stored"}[recoverStored], func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			s := openTest(t, dir)
			in, source := captureNoticeFixture(t, s, "oversize", 0, false)
			n, e := s.EnsureCaptureFailureNotification(ctx, in)
			if e != nil {
				t.Fatal(e)
			}
			if recoverStored {
				b := blobTest(t, dir, s)
				if _, e = b.Capture(ctx, source, bytes.NewReader(syntheticOriginal), checkOriginal()); e != nil {
					t.Fatal(e)
				}
				// Even a stale oversize inbox cannot justify failure once durable bytes exist.
			} else {
				if e = s.FinishTelegramCapture(ctx, in.SourceID, "fetch_failed"); e != nil {
					t.Fatal(e)
				}
			}
			if _, e = s.EnsureCaptureFailureNotification(ctx, in); e != ErrWorkEvidence {
				t.Fatal("stale ensure", e)
			}
			fresh := in
			fresh.StableKey = "new-failure-key"
			if _, e = s.EnsureCaptureFailureNotification(ctx, fresh); e != ErrWorkEvidence {
				t.Fatal("stored/nonmatching source accepted", e)
			}
			if _, e = s.MarkAttempted(ctx, n.ID, workNow, workNow.Add(time.Minute)); e != ErrNotificationSuppressed {
				t.Fatal("stale failure sent", e)
			}
			if due, e := s.DueNotifications(ctx, workNow, 1); e != nil || len(due) != 0 {
				t.Fatal("stale failure occupies bounded due set", due, e)
			}
			validSource := sourceFixture()
			validSource.Key.MessageID = 2
			validID := recordSource(t, s, validSource)
			valid, e := s.EnsureNotification(ctx, NotificationIntent{StableKey: "valid-after-stale", SourceID: validID, ChatID: validSource.Key.ChatID, MessageID: validSource.Key.MessageID, Kind: TextNotification, Payload: []byte("synthetic saved text")})
			if e != nil {
				t.Fatal(e)
			}
			for round := 0; round < 3; round++ {
				if due, e := s.DueNotifications(ctx, workNow, 1); e != nil || len(due) != 1 || due[0].ID != valid.ID {
					t.Fatal("stale failure starves valid notice", due, e)
				}
			}
			saved, e := s.Notification(ctx, n.ID)
			if e != nil || saved.State != DeliveryPending || saved.Attempts != 0 || saved.Token != "" {
				t.Fatal("recheck mutated intent", saved, e)
			}
		})
	}
}

func TestWorkCaptureFailureAtomicPersistenceAndAttempt(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, t.TempDir())
	in, before := captureNoticeFixture(t, s, "fetch_failed", MaxFetchAttempts, true)
	if _, e := s.db.Exec(`CREATE TRIGGER reject_notice BEFORE INSERT ON work_notifications BEGIN SELECT RAISE(ABORT,'synthetic private failure'); END`); e != nil {
		t.Fatal(e)
	}
	if _, e := s.EnsureCaptureFailureNotification(ctx, in); e != ErrLedger {
		t.Fatal("unsafe insert failure", e)
	}
	var count int
	if e := s.db.QueryRow(`SELECT count(*) FROM work_notifications`).Scan(&count); e != nil || count != 0 {
		t.Fatal("partial notice", count, e)
	}
	if _, e := s.db.Exec(`DROP TRIGGER reject_notice`); e != nil {
		t.Fatal(e)
	}
	n, e := s.EnsureCaptureFailureNotification(ctx, in)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.db.Exec(`CREATE TRIGGER reject_attempt BEFORE UPDATE ON work_notifications BEGIN SELECT RAISE(ABORT,'synthetic private failure'); END`); e != nil {
		t.Fatal(e)
	}
	if _, e = s.MarkAttempted(ctx, n.ID, workNow, workNow.Add(time.Minute)); e != ErrLedger {
		t.Fatal("unsafe attempt failure", e)
	}
	saved, e := s.Notification(ctx, n.ID)
	if e != nil || !reflect.DeepEqual(n, saved) {
		t.Fatal("partial pre-send transition", e)
	}
	after, e := s.Source(ctx, before.ID)
	if e != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("atomic failure mutated source", e)
	}
}

func TestWorkCaptureFailureCrashAndAmbiguityNeverResend(t *testing.T) {
	for _, failure := range []CaptureFailure{CaptureFailureOversize, CaptureFailureFetchFailed} {
		for _, ambiguous := range []bool{false, true} {
			t.Run(string(failure)+map[bool]string{false: "_attempt_crash", true: "_ambiguous"}[ambiguous], func(t *testing.T) {
				ctx, dir := context.Background(), t.TempDir()
				s := openTest(t, dir)
				in, _ := captureNoticeFixture(t, s, string(failure), MaxFetchAttempts, true)
				n, e := s.EnsureCaptureFailureNotification(ctx, in)
				if e != nil {
					t.Fatal(e)
				}
				s.Close()
				s = openTest(t, dir) // Intent persisted before attempt.
				second := openTest(t, dir)
				var wg sync.WaitGroup
				errs := make(chan error, 2)
				attempts := make(chan DeliveryAttempt, 2)
				for _, store := range []*Store{s, second} {
					wg.Add(1)
					go func(store *Store) {
						defer wg.Done()
						a, e := store.MarkAttempted(ctx, n.ID, workNow, workNow.Add(time.Minute))
						attempts <- a
						errs <- e
					}(store)
				}
				wg.Wait()
				close(errs)
				close(attempts)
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
					t.Fatal("non-atomic failure text gate", success, suppressed)
				}
				var a DeliveryAttempt
				for attempt := range attempts {
					if attempt.Token != "" {
						a = attempt
					}
				}
				if ambiguous {
					if e = s.RecordOutcome(ctx, a, DeliveryOutcome{State: DeliveryAmbiguous, Reason: DeliveryReasonTimeout, NextAt: workNow.Add(time.Minute)}, workNow); e != nil {
						t.Fatal(e)
					}
				}
				s.Close()
				second.Close()
				s = openTest(t, dir)
				due, e := s.DueNotifications(ctx, workNow.Add(time.Hour), 10)
				if e != nil || len(due) != 0 {
					t.Fatal("failed-capture text scheduled again", due, e)
				}
				if _, e = s.MarkAttempted(ctx, n.ID, workNow.Add(time.Hour), workNow.Add(2*time.Hour)); e != ErrNotificationSuppressed {
					t.Fatal("failure text resent", e)
				}
				saved, e := s.EnsureCaptureFailureNotification(ctx, in)
				want := DeliveryAttempted
				if ambiguous {
					want = DeliveryAmbiguous
				}
				if e != nil || saved.State != want || saved.Attempts != 1 {
					t.Fatal("ensure reset suppression", saved, e)
				}
			})
		}
	}
}
