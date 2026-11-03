package storage

import (
	"context"
	"testing"
	"time"
)

func TestWorkMissingIDsAndRecoveryState(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, t.TempDir())
	if _, e := s.Job(ctx, 999); e != ErrWorkNotFound {
		t.Fatal("missing job", e)
	}
	if _, e := s.Notification(ctx, 999); e != ErrWorkNotFound {
		t.Fatal("missing notification", e)
	}
	if e := s.RecoverJob(ctx, 999, workNow); e != ErrWorkNotFound {
		t.Fatal("missing recovery job", e)
	}
	if _, e := s.SourceWork(ctx, 999); e != ErrWorkNotFound {
		t.Fatal("missing source snapshot", e)
	}
	if _, e := s.JobReceiptResult(ctx, 999); e != ErrWorkNotFound {
		t.Fatal("missing result job", e)
	}
	if e := s.EnsureSourceWork(ctx, 999, "v1"); e != ErrWorkInvalid {
		t.Fatal("missing ensure source", e)
	}
	id := recordSource(t, s, sourceFixture())
	if e := s.EnsureSourceWork(ctx, id, "v1"); e != nil {
		t.Fatal(e)
	}
	c := workClaim(t, s, ExtractionJob, workNow)
	if e := s.RecoverJob(ctx, c.Job.ID, workNow); e != ErrWorkInvalid {
		t.Fatal("recovered nonparked job", e)
	}
	if r, e := s.JobReceiptResult(ctx, c.Job.ID); e != nil || r != nil {
		t.Fatal("absent result is not an absent job", e)
	}
	if e := s.CompleteExtraction(ctx, c, 999, workNow); e != ErrWorkEvidence {
		t.Fatal("missing result evidence", e)
	}
	if e := s.ParkJob(ctx, c, ReasonAuth, workNow.Add(time.Minute)); e != ErrStaleClaim {
		t.Fatal("expired token lost classification", e)
	}
}

func TestWorkLookupDriverFailuresAreLedgerErrors(t *testing.T) {
	for _, table := range []string{"sources", "receipt_results"} {
		t.Run(table, func(t *testing.T) {
			ctx := context.Background()
			s := openTest(t, t.TempDir())
			source := sourceFixture()
			id := recordSource(t, s, source)
			if e := s.EnsureSourceWork(ctx, id, "v1"); e != nil {
				t.Fatal(e)
			}
			c := workClaim(t, s, ExtractionJob, workNow)
			in := NotificationIntent{StableKey: "fresh-intent", SourceID: id, ChatID: source.Key.ChatID, MessageID: source.Key.MessageID, Kind: TextNotification, Payload: []byte("synthetic")}
			// A real SQLite lookup failure after BeginTx, rather than a missing row or
			// mocked error classifier. Simulate an unavailable schema component.
			if _, e := s.db.Exec(`ALTER TABLE ` + table + ` RENAME TO unavailable_component`); e != nil {
				t.Fatal(e)
			}
			if table == "sources" {
				if e := s.EnsureSourceWork(ctx, id, "v1"); e != ErrLedger {
					t.Fatal("source lookup failure became invalid input", e)
				}
				if _, e := s.SourceWork(ctx, id); e != ErrLedger {
					t.Fatal("snapshot driver failure became missing evidence", e)
				}
			} else {
				in.ResultAttemptID = ptr(int64(999))
				if e := s.CompleteExtraction(ctx, c, 999, workNow); e != ErrLedger {
					t.Fatal("result driver failure became bad evidence", e)
				}
			}
			if _, e := s.EnsureNotification(ctx, in); e != ErrLedger {
				t.Fatal("notification driver failure became bad evidence", e)
			}
		})
	}
}

func TestWorkClosedDatabaseAndShutdownContexts(t *testing.T) {
	for _, mode := range []string{"closed", "canceled", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			s := openTest(t, t.TempDir())
			source := sourceFixture()
			id := recordSource(t, s, source)
			if e := s.EnsureSourceWork(context.Background(), id, "v1"); e != nil {
				t.Fatal(e)
			}
			c := workClaim(t, s, ExtractionJob, workNow)
			archive := workClaim(t, s, ArchiveJob, workNow)
			in := NotificationIntent{StableKey: "pending", SourceID: id, ChatID: source.Key.ChatID, MessageID: source.Key.MessageID, Kind: TextNotification, Payload: []byte("synthetic")}
			n, e := s.EnsureNotification(context.Background(), in)
			if e != nil {
				t.Fatal(e)
			}
			in.StableKey = "attemptable"
			other, e := s.EnsureNotification(context.Background(), in)
			if e != nil {
				t.Fatal(e)
			}
			attempt, e := s.MarkAttempted(context.Background(), other.ID, workNow, workNow.Add(time.Minute))
			if e != nil {
				t.Fatal(e)
			}
			ctx := context.Background()
			want := ErrLedger
			switch mode {
			case "closed":
				if e = s.Close(); e != nil {
					t.Fatal(e)
				}
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
				want = context.Canceled
			case "deadline":
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer cancel()
				want = context.DeadlineExceeded
			}
			calls := map[string]func() error{
				"Job":                   func() error { _, e := s.Job(ctx, c.Job.ID); return e },
				"Notification":          func() error { _, e := s.Notification(ctx, n.ID); return e },
				"RecoverJob":            func() error { return s.RecoverJob(ctx, c.Job.ID, workNow) },
				"SourceWork":            func() error { _, e := s.SourceWork(ctx, id); return e },
				"KnownAlbum":            func() error { _, e := s.KnownAlbum(ctx, source.Key.ChatID, *source.MediaGroupID); return e },
				"EnsureSourceWork":      func() error { return s.EnsureSourceWork(ctx, id, "v1") },
				"ReconcileSavedSources": func() error { return s.ReconcileSavedSources(ctx, "v1") },
				"ClaimDue": func() error {
					_, e := s.ClaimDue(ctx, workNow, workNow.Add(time.Minute), []JobKind{ArchiveJob})
					return e
				},
				"CompleteExtraction": func() error { return s.CompleteExtraction(ctx, c, 999, workNow) },
				"JobReceiptResult":   func() error { _, e := s.JobReceiptResult(ctx, c.Job.ID); return e },
				"PrepareArchive":     func() error { return s.PrepareArchive(ctx, archive, "originals/synthetic", workNow) },
				"CompleteArchive":    func() error { return s.CompleteArchive(ctx, archive, VerifiedArchive{}, workNow) },
				"RetryJob":           func() error { return s.RetryJob(ctx, c, Retry{ReasonTimeout, workNow.Add(time.Hour)}, workNow) },
				"ParkJob":            func() error { return s.ParkJob(ctx, c, ReasonAuth, workNow) },
				"ReclaimExpired":     func() error { _, e := s.ReclaimExpired(ctx, workNow); return e },
				"EnsureNotification": func() error { _, e := s.EnsureNotification(ctx, in); return e },
				"EnsureCaptureFailureNotification": func() error {
					_, e := s.EnsureCaptureFailureNotification(ctx, CaptureFailureNotice{StableKey: "failed", SourceID: id, ChatID: source.Key.ChatID, MessageID: source.Key.MessageID, Failure: CaptureFailureOversize, Payload: []byte("synthetic")})
					return e
				},
				"DueNotifications": func() error { _, e := s.DueNotifications(ctx, workNow, 1); return e },
				"MarkAttempted":    func() error { _, e := s.MarkAttempted(ctx, n.ID, workNow, workNow.Add(time.Minute)); return e },
				"RecordOutcome": func() error {
					return s.RecordOutcome(ctx, attempt, DeliveryOutcome{State: DeliverySent, Reason: DeliveryReasonSent}, workNow)
				},
			}
			for name, call := range calls {
				t.Run(name, func(t *testing.T) {
					if e := call(); e != want {
						t.Fatalf("got %v want %v", e, want)
					}
				})
			}
		})
	}
}

func TestWorkCancellationAfterTransactionStarts(t *testing.T) {
	s := openTest(t, t.TempDir())
	id := recordSource(t, s, sourceFixture())
	tx, e := s.db.BeginTx(context.Background(), nil)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if e = ensureWork(ctx, tx, id, "v1"); e != context.Canceled {
		t.Fatal("canceled source lookup became invalid input", e)
	}
	if _, e = sourceWork(ctx, tx, id); e != context.Canceled {
		t.Fatal("canceled source read became bad evidence", e)
	}
}
