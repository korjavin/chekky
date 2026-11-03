package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"
	"testing"
	"time"
)

func deferredSnapshot(t *testing.T, s *Store, id int64) Notification {
	t.Helper()
	n, e := s.Notification(context.Background(), id)
	if e != nil {
		t.Fatal(e)
	}
	return n
}
func assertOnlyDeferredTime(t *testing.T, s *Store, before Notification, next time.Time) {
	t.Helper()
	after := deferredSnapshot(t, s, before.ID)
	before.NextAt = next.UTC().Truncate(time.Microsecond)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("deferral changed fields beyond next_at")
	}
}

func TestDeferNotificationPreservesEvidenceAndDeliveryState(t *testing.T) {
	for _, kind := range []NotificationKind{TextNotification, ReactionNotification} {
		states := []DeliveryState{DeliveryPending}
		if kind == ReactionNotification {
			states = append(states, DeliveryAttempted, DeliveryFailed, DeliveryAmbiguous)
		}
		for _, state := range states {
			t.Run(string(kind)+"_"+string(state), func(t *testing.T) {
				ctx, dir := context.Background(), t.TempDir()
				s := openTest(t, dir)
				n := notificationFixture(t, s, kind, "defer-state")
				if state != DeliveryPending {
					a, e := s.MarkAttempted(ctx, n.ID, workNow, workNow.Add(time.Minute))
					if e != nil {
						t.Fatal(e)
					}
					if state != DeliveryAttempted {
						reason := DeliveryReasonUnavailable
						if state == DeliveryAmbiguous {
							reason = DeliveryReasonUnknown
						}
						if e = s.RecordOutcome(ctx, a, DeliveryOutcome{State: state, Reason: reason, NextAt: workNow.Add(time.Minute)}, workNow); e != nil {
							t.Fatal(e)
						}
					}
					n = deferredSnapshot(t, s, n.ID)
				}
				now := workNow.Add(time.Minute).In(time.FixedZone("synthetic", 3600)).Add(123 * time.Nanosecond)
				next := now.Add(30*time.Second + 500*time.Nanosecond)
				if e := s.DeferNotification(ctx, n, now, next); e != nil {
					t.Fatal(e)
				}
				assertOnlyDeferredTime(t, s, n, next)
				s.Close()
				s = openTest(t, dir)
				assertOnlyDeferredTime(t, s, n, next)
				due, e := s.DueNotifications(ctx, now, 10)
				if e != nil || len(due) != 0 {
					t.Fatal("deferred row remained due", e)
				}
				due, e = s.DueNotifications(ctx, next, 10)
				if e != nil || len(due) != 1 {
					t.Fatal("deferred candidate not eligible later", e)
				}
				a, e := s.MarkAttempted(ctx, n.ID, next, next.Add(time.Minute))
				if e != nil || a.Notification.Attempts != n.Attempts+1 {
					t.Fatal("deferral consumed/reset actual attempts", e)
				}
			})
		}
	}
}

func TestDeferNotificationNeverRevivesSuppressedTextOrSentReaction(t *testing.T) {
	for _, kind := range []NotificationKind{TextNotification, ReactionNotification} {
		for _, state := range []DeliveryState{DeliveryAttempted, DeliveryFailed, DeliveryAmbiguous, DeliverySent} {
			if kind == ReactionNotification && state != DeliverySent {
				continue
			}
			t.Run(string(kind)+"_"+string(state), func(t *testing.T) {
				ctx := context.Background()
				s := openTest(t, t.TempDir())
				n := notificationFixture(t, s, kind, "never-revive")
				a, e := s.MarkAttempted(ctx, n.ID, workNow, workNow.Add(time.Minute))
				if e != nil {
					t.Fatal(e)
				}
				if state != DeliveryAttempted {
					reason := DeliveryReasonUnavailable
					if state == DeliveryAmbiguous {
						reason = DeliveryReasonUnknown
					}
					if state == DeliverySent {
						reason = DeliveryReasonSent
					}
					if e = s.RecordOutcome(ctx, a, DeliveryOutcome{State: state, Reason: reason, NextAt: workNow.Add(time.Minute)}, workNow); e != nil {
						t.Fatal(e)
					}
				}
				before := deferredSnapshot(t, s, n.ID)
				// Immutable caller DTO fields cannot change DATABASE eligibility.
				forged := before
				forged.Intent.Kind = ReactionNotification
				if e = s.DeferNotification(ctx, forged, workNow.Add(time.Hour), workNow.Add(2*time.Hour)); e != ErrNotificationSuppressed {
					t.Fatal("caller kind bypassed stored eligibility", e)
				}
				if e = s.DeferNotification(ctx, before, workNow.Add(time.Hour), workNow.Add(2*time.Hour)); e != ErrNotificationSuppressed {
					t.Fatal("suppressed delivery revived", e)
				}
				if after := deferredSnapshot(t, s, n.ID); !reflect.DeepEqual(before, after) {
					t.Fatal("suppressed row changed")
				}
			})
		}
	}
}

func TestDeferNotificationHonorsExclusiveReactionWindow(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, t.TempDir())
	n := notificationFixture(t, s, ReactionNotification, "exclusive")
	a, e := s.MarkAttempted(ctx, n.ID, workNow, workNow.Add(time.Minute))
	if e != nil {
		t.Fatal(e)
	}
	n = a.Notification
	if e = s.DeferNotification(ctx, n, workNow.Add(time.Second), workNow.Add(2*time.Minute)); e != ErrNotificationSuppressed {
		t.Fatal("active exclusive window changed", e)
	}
	assertOnlyDeferredTime(t, s, n, n.NextAt)
	if e = s.DeferNotification(ctx, n, workNow.Add(time.Minute), workNow.Add(2*time.Minute)); e != nil {
		t.Fatal(e)
	}
	assertOnlyDeferredTime(t, s, n, workNow.Add(2*time.Minute))
}

func TestDeferNotificationValidatesNormalizedTimeAndSnapshot(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, t.TempDir())
	n := notificationFixture(t, s, TextNotification, "times")
	for _, tc := range []struct {
		name      string
		now, next time.Time
	}{
		{"zero_now", time.Time{}, workNow}, {"zero_next", workNow, time.Time{}},
		{"epoch_now", time.UnixMicro(0), workNow}, {"past", workNow, workNow.Add(-time.Second)},
		{"equal", workNow, workNow}, {"submicro", workNow, workNow.Add(999 * time.Nanosecond)},
		{"over_horizon", workNow, workNow.Add(24*time.Hour + time.Microsecond)},
		{"overflow_now", time.Date(999999, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(999999, 1, 2, 0, 0, 0, 0, time.UTC)},
		{"overflow_next", workNow, time.Date(999999, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"max_wrap", time.UnixMicro(math.MaxInt64 - 1), time.UnixMicro(math.MaxInt64).Add(time.Microsecond)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if e := s.DeferNotification(ctx, n, tc.now, tc.next); e != ErrWorkInvalid {
				t.Fatal("invalid time accepted", e)
			}
			assertOnlyDeferredTime(t, s, n, n.NextAt)
		})
	}
	if e := s.DeferNotification(ctx, n, workNow, workNow.Add(24*time.Hour)); e != nil {
		t.Fatal("exact horizon rejected", e)
	}
	n = deferredSnapshot(t, s, n.ID)
	if e := s.DeferNotification(ctx, n, workNow, n.NextAt); e != ErrWorkInvalid {
		t.Fatal("nonmonotonic deferral accepted", e)
	}
	bad := n
	bad.NextAt = time.Date(999999, 1, 1, 0, 0, 0, 0, time.UTC)
	if e := s.DeferNotification(ctx, bad, workNow, workNow.Add(time.Second)); e != ErrWorkInvalid {
		t.Fatal("overflow snapshot accepted", e)
	}
}

func TestDeferNotificationFencesEveryMutableSnapshotField(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, t.TempDir())
	n := notificationFixture(t, s, ReactionNotification, "snapshot")
	a, e := s.MarkAttempted(ctx, n.ID, workNow, workNow.Add(time.Minute))
	if e != nil {
		t.Fatal(e)
	}
	n = a.Notification
	for i, mutate := range []func(*Notification){
		func(n *Notification) { n.State = DeliveryFailed }, func(n *Notification) { n.Attempts++ },
		func(n *Notification) { n.Token = "different" }, func(n *Notification) { n.Token = "" },
		func(n *Notification) { n.AttemptedAt = nil }, func(n *Notification) { v := n.AttemptedAt.Add(time.Microsecond); n.AttemptedAt = &v },
		func(n *Notification) { n.NextAt = n.NextAt.Add(-time.Microsecond) }, func(n *Notification) { n.Reason = DeliveryReasonRejected },
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			bad := n
			mutate(&bad)
			if e := s.DeferNotification(ctx, bad, workNow.Add(time.Minute), workNow.Add(2*time.Minute)); e != ErrNotificationSuppressed {
				t.Fatal("mutable snapshot was not fenced", e)
			}
			assertOnlyDeferredTime(t, s, n, n.NextAt)
		})
	}
}

func TestDeferNotificationFencesMarkRecordAndCompetingDefer(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s, other := openTest(t, dir), openTest(t, dir)
	n := notificationFixture(t, s, ReactionNotification, "races")
	a, e := other.MarkAttempted(ctx, n.ID, workNow, workNow.Add(time.Minute))
	if e != nil {
		t.Fatal(e)
	}
	if e = s.DeferNotification(ctx, n, workNow, workNow.Add(time.Second)); e != ErrNotificationSuppressed {
		t.Fatal("overwrote concurrent MarkAttempted", e)
	}
	n = a.Notification
	// Record changes outcome/state while leaving next_at exactly the same.
	if e = other.RecordOutcome(ctx, a, DeliveryOutcome{State: DeliveryFailed, Reason: DeliveryReasonUnavailable, NextAt: n.NextAt}, workNow.Add(30*time.Second)); e != nil {
		t.Fatal(e)
	}
	if e = s.DeferNotification(ctx, n, n.NextAt, n.NextAt.Add(time.Minute)); e != ErrNotificationSuppressed {
		t.Fatal("overwrote RecordOutcome with equal next_at", e)
	}
	n = deferredSnapshot(t, s, n.ID)
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, store := range []*Store{s, other} {
		wg.Add(1)
		go func(store *Store) {
			defer wg.Done()
			results <- store.DeferNotification(ctx, n, n.NextAt, n.NextAt.Add(time.Minute))
		}(store)
	}
	wg.Wait()
	close(results)
	won, lost := 0, 0
	for e := range results {
		if e == nil {
			won++
		} else if e == ErrNotificationSuppressed {
			lost++
		} else {
			t.Fatal(e)
		}
	}
	if won != 1 || lost != 1 {
		t.Fatal("competing deferrals did not CAS", won, lost)
	}
	assertOnlyDeferredTime(t, s, n, n.NextAt.Add(time.Minute))
	missing := n
	missing.ID += 999
	if e = s.DeferNotification(ctx, missing, n.NextAt, n.NextAt.Add(time.Minute)); e != ErrNotificationSuppressed {
		t.Fatal("missing snapshot not suppressed", e)
	}
}

func TestDeferNotificationRechecksCaptureEvidenceAndSafeErrors(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	in, source := captureNoticeFixture(t, s, "oversize", 0, false)
	n, e := s.EnsureCaptureFailureNotification(ctx, in)
	if e != nil {
		t.Fatal(e)
	}
	// Recover the original after the snapshot was enumerated.
	blobs := blobTest(t, dir, s)
	if _, e = blobs.Capture(ctx, source, bytes.NewReader(syntheticOriginal), checkOriginal()); e != nil {
		t.Fatal(e)
	}
	if e = s.DeferNotification(ctx, n, workNow, workNow.Add(time.Second)); e != ErrNotificationSuppressed {
		t.Fatal("recovered failure revived", e)
	}
	assertOnlyDeferredTime(t, s, n, n.NextAt)
	if due, e := s.DueNotifications(ctx, workNow.Add(time.Hour), 10); e != nil || len(due) != 0 {
		t.Fatal("recovered failure became due", e)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if e = s.DeferNotification(cancelled, n, workNow, workNow.Add(time.Second)); !errors.Is(e, context.Canceled) {
		t.Fatal("cancel misclassified", e)
	}
	deadline, stop := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer stop()
	if e = s.DeferNotification(deadline, n, workNow, workNow.Add(time.Second)); !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal("deadline misclassified", e)
	}
	if _, e = s.db.Exec(`CREATE TRIGGER fail_defer BEFORE UPDATE ON work_notifications BEGIN SELECT RAISE(ABORT,'synthetic private driver detail'); END`); e != nil {
		t.Fatal(e)
	}
	// Ordinary eligible notice reaches the failing driver trigger.
	ordinary, e := s.EnsureNotification(ctx, NotificationIntent{StableKey: "safe-defer", SourceID: source.ID, ChatID: source.Key.ChatID, MessageID: source.Key.MessageID, Kind: TextNotification, Payload: []byte("synthetic")})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.DeferNotification(ctx, ordinary, workNow, workNow.Add(time.Second)); e != ErrLedger {
		t.Fatal("driver detail escaped", e)
	}
	assertOnlyDeferredTime(t, s, ordinary, ordinary.NextAt)
	s.Close()
	if e = s.DeferNotification(ctx, ordinary, workNow, workNow.Add(time.Second)); e != ErrLedger {
		t.Fatal("closed database misclassified", e)
	}
}
