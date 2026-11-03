package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/notifications"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

func TestRejectedAlbumClearBlocksHonestlyAtDailyBound(t *testing.T) {
	for _, rejected := range []bool{true, false} {
		t.Run(fmt.Sprint(rejected), func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			h.saved(1, "album")
			must(t, h.r.PlanOutput(ctx))
			due, err := h.r.Store.DueNotifications(ctx, h.r.now(), 100)
			must(t, err)
			var clear, aggregate storage.Notification
			for _, n := range due {
				var p intentPayload
				must(t, json.Unmarshal(n.Intent.Payload, &p))
				if p.Action.Emoji == "" {
					clear = n
				} else {
					aggregate = n
				}
			}
			if clear.ID == 0 || aggregate.ID == 0 {
				t.Fatal("missing real album clear/dependency fixture")
			}
			calls := 0
			h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
				if a.Emoji != "" {
					t.Error("aggregate published before its clear was sent")
				}
				calls++
				status := telegram.OutputRetryable
				if rejected {
					status = telegram.OutputRejected
				}
				return telegram.OutputOutcome{Status: status}
			})
			for i := 1; i <= maxAttempts; i++ {
				must(t, h.r.Deliver(ctx))
				if i < maxAttempts {
					h.advance(backoff(i))
				}
			}
			h.advance(time.Second)
			must(t, h.r.Deliver(ctx))
			c, err := h.r.Store.Notification(ctx, clear.ID)
			must(t, err)
			if calls != maxAttempts || c.Attempts != maxAttempts || c.State != storage.DeliveryFailed {
				t.Fatal("clear failure lost its actual attempt/outcome")
			}
			a, err := h.r.Store.Notification(ctx, aggregate.ID)
			must(t, err)
			if a.State != storage.DeliveryPending || a.Attempts != 0 || a.AttemptedAt != nil {
				t.Fatal("unsent aggregate fabricated delivery or satisfied dependency")
			}
			if rejected {
				if !a.NextAt.Equal(h.r.now().Add(24 * time.Hour).Truncate(time.Microsecond)) {
					t.Fatal("permanent clear dependency did not get daily bound")
				}
				h.restart()
				for range 3 {
					h.advance(time.Minute)
					must(t, h.r.Deliver(ctx))
				}
				after, err := h.r.Store.Notification(ctx, aggregate.ID)
				must(t, err)
				if !reflect.DeepEqual(a, after) || calls != maxAttempts {
					t.Fatal("blocked aggregate or exhausted clear churned before daily horizon")
				}
			} else if a.NextAt.Sub(h.r.now()) > time.Second {
				t.Fatal("transient high-attempt clear was treated as permanent")
			}
		})
	}
}

func TestOperatorRecoverySurvivesOrphanedStartThenFreshResultGoverns(t *testing.T) {
	for _, status := range []int{200, 401, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			s := h.saved(1, "")
			must(t, h.r.Reconcile(ctx))
			h.provider = func(*http.Request) (*http.Response, error) {
				return response(401, []byte(`{"error":{"type":"authentication_error"}}`)), nil
			}
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			parked := h.job(s, storage.ExtractionJob)
			old, err := h.r.Store.JobReceiptResult(ctx, parked.ID)
			must(t, err)
			must(t, h.r.Store.RecoverJob(ctx, parked.ID, h.r.now()))
			c, err := h.r.Store.ClaimDue(ctx, h.r.now(), h.r.now().Add(claimLease), []storage.JobKind{storage.ExtractionJob})
			must(t, err)
			key, err := storage.ReceiptAttemptKey(*c)
			must(t, err)
			orphan, err := h.r.Store.BeginReceiptAttempt(ctx, s.ID, key)
			must(t, err)
			h.restart()
			h.advance(claimLease + time.Second)
			_, err = h.r.Store.ReclaimExpired(ctx, h.r.now())
			must(t, err)
			if h.job(s, storage.ExtractionJob).Reason != storage.ReasonOperatorRecovery {
				t.Fatal("orphan consumed explicit recovery override")
			}
			h.r.Extractor, err = haiku.New(haiku.Options{APIKey: "synthetic-repaired", Transport: tripFunc(func(req *http.Request) (*http.Response, error) {
				h.providerCalls.Add(1)
				if req.Header.Get("Authorization") != "Bearer synthetic-repaired" {
					t.Error("recovery did not use repaired credentials")
				}
				if status == 200 {
					return response(200, h.fixture), nil
				}
				return response(status, []byte(`{"error":{"type":"synthetic_provider_error"}}`)), nil
			})})
			must(t, err)
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			j := h.job(s, storage.ExtractionJob)
			fresh, err := h.r.Store.JobReceiptResult(ctx, j.ID)
			must(t, err)
			if h.providerCalls.Load() != 2 || fresh.Attempt.ID <= orphan.ID || fresh.Attempt.AttemptKey == key || j.Attempts != 3 {
				t.Fatal("recovery did not resume with fresh claim/evidence and retained attempts")
			}
			retained, err := h.r.Store.ReceiptResult(ctx, old.Attempt.ID)
			must(t, err)
			if retained.Result.Status != "error" {
				t.Fatal("earlier auth evidence dropped")
			}
			want := storage.JobDone
			if status == 401 {
				want = storage.JobParked
			}
			if status == 503 {
				want = storage.JobRetry
			}
			if j.State != want || j.Reason == storage.ReasonOperatorRecovery {
				t.Fatal("fresh result did not govern normal job state")
			}
			if err = h.r.Store.ParkJob(ctx, *c, storage.ReasonAuth, h.r.now()); !errors.Is(err, storage.ErrStaleClaim) {
				t.Fatal("recovery bypassed lease/token fencing")
			}
			if status == 503 {
				for h.job(s, storage.ExtractionJob).State == storage.JobRetry {
					h.advance(time.Minute)
					must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
				}
				if h.job(s, storage.ExtractionJob).Attempts != maxAttempts || h.job(s, storage.ExtractionJob).State != storage.JobParked {
					t.Fatal("recovery bypassed ordinary failure budget")
				}
			}
		})
	}
}

func TestRuntimeFatalDiagnosticsPreserveOnlySafeCauses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cause  error
		known  error
		detail string
	}{
		{"protocol", telegram.ErrProtocol, telegram.ErrProtocol, "loop=poller"},
		{"intent", storage.ErrTelegramIntentConflict, storage.ErrTelegramIntentConflict, "loop=poller"},
		{"ledger_wrapped", fmt.Errorf("synthetic-secret sender receipt: %w", storage.ErrLedger), storage.ErrLedger, "loop=poller"},
		{"capture", errors.New("read Telegram inbox failed"), nil, "read Telegram inbox failed"},
		{"unknown", errors.New("synthetic-secret sender receipt SQL https://private.invalid"), nil, "unclassified_failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			err := h.r.Run(context.Background(), func(context.Context) error { return tc.cause })
			if !errors.Is(err, ErrRuntime) || !strings.Contains(err.Error(), tc.detail) {
				t.Fatal("missing safe fatal loop/cause diagnostic")
			}
			if tc.known != nil && !errors.Is(err, tc.known) {
				t.Fatal("safe fatal cause identity lost")
			}
			for _, private := range []string{"synthetic-secret", "sender receipt", "SQL", "private.invalid"} {
				if strings.Contains(err.Error(), private) {
					t.Fatal("fatal diagnostic exposed raw private text")
				}
			}
		})
	}
	if err := safeLoopFailure("output", storage.ErrLedger); !strings.Contains(err.Error(), "loop=output") || !errors.Is(err, storage.ErrLedger) {
		t.Fatal("output fatal diagnostic lost its loop/cause")
	}
}
