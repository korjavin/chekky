package jobs

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/storage"
)

func (h *harness) parkDue(kind storage.JobKind, reason storage.Reason) int64 {
	h.t.Helper()
	ctx, now := context.Background(), h.r.now()
	c, err := h.r.Store.ClaimDue(ctx, now, now.Add(claimLease), []storage.JobKind{kind})
	must(h.t, err)
	if c == nil {
		h.t.Fatal("nothing due to park")
	}
	must(h.t, h.r.Store.ParkJob(ctx, *c, reason, now))
	return c.Job.ID
}
func (h *harness) parkExtraction(s contracts.Source, version string, reason storage.Reason) {
	h.t.Helper()
	must(h.t, h.r.Store.EnsureSourceWork(context.Background(), s.ID, version))
	h.parkDue(storage.ExtractionJob, reason)
}
func (h *harness) rearm(want int) {
	h.t.Helper()
	n, err := h.r.RearmParked(context.Background())
	must(h.t, err)
	if n != want {
		h.t.Fatalf("re-armed %d jobs, want %d", n, want)
	}
}

func TestStartupRearmsCredentialParkedExtractionOncePerStart(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	parked := []contracts.Source{h.saved(1, ""), h.saved(2, "")}
	h.parkExtraction(parked[0], ExtractionVersion, storage.ReasonAuth)
	h.parkExtraction(parked[1], ExtractionVersion, storage.ReasonConfig)
	attempts := []int{h.job(parked[0], storage.ExtractionJob).Attempts, h.job(parked[1], storage.ExtractionJob).Attempts}

	// First start with a still-broken key: one call each, parked auth again.
	h.provider = func(*http.Request) (*http.Response, error) {
		return response(401, []byte(`{"error":{"type":"authentication_error"}}`)), nil
	}
	h.rearm(2)
	for i, s := range parked {
		j := h.job(s, storage.ExtractionJob)
		if j.State != storage.JobRetry || j.Reason != storage.ReasonOperatorRecovery || j.Attempts != attempts[i] {
			t.Fatal("re-arm did not use the operator recovery transition")
		}
	}
	for range 3 {
		must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	}
	h.advance(time.Hour)
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	if h.providerCalls.Load() != 2 {
		t.Fatalf("still-broken key made %d provider calls, want 2", h.providerCalls.Load())
	}
	for _, s := range parked {
		if j := h.job(s, storage.ExtractionJob); j.State != storage.JobParked || j.Reason != storage.ReasonAuth {
			t.Fatal("still-broken key did not park auth again")
		}
	}

	// Next start with a repaired key: re-armed again, completed and replied.
	h.restart()
	h.provider = nil
	h.rearm(2)
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	for _, s := range parked {
		if h.job(s, storage.ExtractionJob).State != storage.JobDone {
			t.Fatal("re-armed job did not complete")
		}
	}
	must(t, h.r.PlanOutput(ctx))
	if len(h.texts()) != 2 {
		t.Fatal("useful replies not planned")
	}
}

func TestStartupRearmSkipsOtherParks(t *testing.T) {
	h := setup(t)
	var kept []contracts.Source
	for i, reason := range []storage.Reason{storage.ReasonVerificationFailed, storage.ReasonScopeRevoked, storage.ReasonTimeout} {
		s := h.saved(int64(i+1), "")
		h.parkExtraction(s, ExtractionVersion, reason)
		kept = append(kept, s)
	}
	obsolete := h.saved(4, "")
	h.parkExtraction(obsolete, "historical-pipeline-v1", storage.ReasonConfig)
	revoked := h.saved(5, "")
	h.parkExtraction(revoked, ExtractionVersion, storage.ReasonAuth)
	archived := h.parkDue(storage.ArchiveJob, storage.ReasonAuth)

	h.gate.revoked.Store(true)
	h.rearm(0)
	h.gate.revoked.Store(false)
	h.rearm(1) // only the auth park whose source is authorized again
	if h.job(revoked, storage.ExtractionJob).Reason != storage.ReasonOperatorRecovery {
		t.Fatal("authorized auth park not re-armed")
	}
	for _, s := range kept {
		if h.job(s, storage.ExtractionJob).State != storage.JobParked {
			t.Fatal("non-credential park re-armed")
		}
	}
	if j := h.job(obsolete, storage.ExtractionJob); j.State != storage.JobParked || j.Reason != storage.ReasonConfig {
		t.Fatal("obsolete-version job re-armed")
	}
	if j, err := h.r.Store.Job(context.Background(), archived); err != nil || j.State != storage.JobParked || j.Reason != storage.ReasonAuth {
		t.Fatal("archive job re-armed")
	}
}
