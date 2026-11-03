package storage

import (
	"context"
	"testing"
	"time"
)

func TestReclaimRecoveryOverrideUntilCurrentClaimHasResult(t *testing.T) {
	for _, finished := range []bool{false, true} {
		t.Run(map[bool]string{false: "orphan", true: "fresh_result"}[finished], func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			s := openTest(t, dir)
			id, input := storedReceiptFixture(t, s, dir)
			if e := s.EnsureSourceWork(ctx, id, "recovery-v1"); e != nil {
				t.Fatal(e)
			}
			initial := workClaim(t, s, ExtractionJob, workNow)
			if e := s.ParkJob(ctx, initial, ReasonAuth, workNow); e != nil {
				t.Fatal(e)
			}
			if e := s.RecoverJob(ctx, initial.Job.ID, workNow); e != nil {
				t.Fatal(e)
			}
			recovery := workClaim(t, s, ExtractionJob, workNow)
			key, e := ReceiptAttemptKey(recovery)
			if e != nil {
				t.Fatal(e)
			}
			a, e := s.BeginReceiptAttempt(ctx, id, key)
			if e != nil {
				t.Fatal(e)
			}
			if finished {
				if _, e = s.FinishReceiptAttempt(ctx, a.ID, receiptResultFixture(t, input, receiptNulls, receiptRow, true, 401, "end_turn")); e != nil {
					t.Fatal(e)
				}
			}
			now := workNow.Add(2 * time.Minute)
			if _, e = s.ReclaimExpired(ctx, now); e != nil {
				t.Fatal(e)
			}
			j, e := s.Job(ctx, recovery.Job.ID)
			if e != nil {
				t.Fatal(e)
			}
			want := ReasonOperatorRecovery
			if finished {
				want = ReasonLeaseExpired
			}
			if j.Reason != want || j.Attempts != 2 || j.State != JobRetry {
				t.Fatal("reclaim recovery/result boundary or attempt history lost", j.Reason, e)
			}
			if e = s.ParkJob(ctx, recovery, ReasonAuth, now); e != ErrStaleClaim {
				t.Fatal("stale recovery claim not fenced", e)
			}
			next := workClaim(t, s, ExtractionJob, now)
			if next.Job.Reason != want || next.Token == recovery.Token {
				t.Fatal("new claim lost recovery boundary or token fencing")
			}
		})
	}
}
