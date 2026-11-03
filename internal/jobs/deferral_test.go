package jobs

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/notifications"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

type gateFunc func(int64) bool

func (g gateFunc) Allows(id int64) bool { return g(id) }

func TestDeferredRevokedTextDoesNotStarveReadyTextAndSurvivesReallowlist(t *testing.T) {
	for _, count := range []int{100, 1001} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			revoked := false
			h.r.Gate = gateFunc(func(id int64) bool { return id == -456 || id == -123 && !revoked })
			// Every backlog entry is a real accepted, terminal oversize capture with
			// an immutable formatter TEXT intent, not fabricated extraction evidence.
			for i := 1; i <= count; i++ {
				s := h.accept(int64(i), "", h.data, "")
				must(t, h.r.Store.FinishTelegramCapture(ctx, s.ID, "oversize"))
			}
			ready := h.capture(h.acceptChat(-456, int64(count+1), "", h.data, ""), h.data)
			must(t, h.r.CaptureSettled(ctx))
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			must(t, h.r.PlanOutput(ctx))
			due, err := h.r.Store.DueNotifications(ctx, h.r.now(), 100)
			must(t, err)
			if len(due) != 100 {
				t.Fatal("fixture did not fill dispatch window")
			}
			for _, n := range due {
				if n.Intent.ChatID != -123 || n.Intent.Kind != storage.TextNotification {
					t.Fatal("ready text not behind backlog")
				}
			}
			first := due[0]
			revoked = true
			allowedTexts, revokedTexts := 0, 0
			seen := make(map[int64]int)
			h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, g telegram.Gate) telegram.OutputOutcome {
				if !g.Allows(a.ChatID) {
					t.Error("revoked candidate reached Sender")
				}
				if a.Kind == notifications.Reply {
					if a.ChatID == -456 {
						allowedTexts++
					} else {
						revokedTexts++
						seen[a.MessageID]++
						if seen[a.MessageID] > 1 {
							t.Error("deferred text repeated after actual attempt")
						}
					}
				}
				return telegram.OutputOutcome{Status: telegram.OutputSent}
			})
			for range count/100 + 2 {
				must(t, h.r.Deliver(ctx))
			}
			if allowedTexts != 1 || revokedTexts != 0 {
				t.Fatal("revoked window starved ready text or leaked egress")
			}
			after, err := h.r.Store.Notification(ctx, first.ID)
			must(t, err)
			before := first
			before.NextAt = after.NextAt
			if !after.NextAt.After(h.r.now()) || !reflect.DeepEqual(before, after) || after.Attempts != 0 {
				t.Fatal("scope deferral consumed or changed pending text")
			}
			if h.job(ready, storage.ExtractionJob).State != storage.JobDone {
				t.Fatal("output backlog blocked extraction")
			}
			// Restart/re-allowlisting must retain unattempted text deliverability;
			// subsequent restarts must never repeat the actual attempted text.
			h.restart()
			revoked = false
			h.advance(31 * time.Second)
			must(t, h.r.Deliver(ctx))
			if revokedTexts != 100 || allowedTexts != 1 || seen[first.Intent.MessageID] != 1 {
				t.Fatal("deferred text lost or duplicated after reallowlisting")
			}
			h.restart()
			h.advance(time.Hour)
			must(t, h.r.Deliver(ctx))
			if revokedTexts != min(count, 200) || allowedTexts != 1 || seen[first.Intent.MessageID] != 1 {
				t.Fatal("attempted text replayed")
			}
		})
	}
}

func TestNotReadyAlbumWindowDefersWithoutAttemptsAndLetsReadyTextThrough(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	readyAllowed := true
	h.r.Gate = gateFunc(func(id int64) bool { return id == -123 || id == -456 && readyAllowed })
	ready := h.capture(h.acceptChat(-456, 1000, "", h.data, ""), h.data)
	must(t, h.r.Reconcile(ctx))
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	readyAllowed = false
	for i := 1; i <= 100; i++ {
		h.saved(int64(i), fmt.Sprintf("album-%d", i))
	}
	must(t, h.r.PlanOutput(ctx))
	// Actual clear sends succeed; aggregates are not ready during quiet time.
	clears, summary := 0, 0
	h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
		if a.Kind == notifications.Reaction && a.Emoji == "" {
			clears++
		}
		if a.Kind == notifications.Reply {
			summary++
		}
		return telegram.OutputOutcome{Status: telegram.OutputSent}
	})
	for range 3 {
		must(t, h.r.Deliver(ctx))
	}
	if clears != 100 || summary != 0 {
		t.Fatal("album clear fixture not settled")
	}
	h.advance(time.Second)
	readyAllowed = true
	must(t, h.r.PlanOutput(ctx))
	texts := h.texts()
	if len(texts) != 1 {
		t.Fatal("missing ready text")
	}
	deadline := h.r.now().Add(time.Second)
	must(t, h.r.Store.DeferNotification(ctx, texts[0], h.r.now(), deadline))
	readyCandidates, err := h.r.Store.DueNotifications(ctx, h.r.now(), 100)
	must(t, err)
	for _, n := range readyCandidates {
		if n.Intent.ChatID == -456 && n.Intent.Kind == storage.ReactionNotification {
			must(t, h.r.Store.DeferNotification(ctx, n, h.r.now(), deadline.Add(time.Second)))
		}
	}
	h.advance(time.Second)
	h.restart() // renewed quiet observation, same intents
	due, err := h.r.Store.DueNotifications(ctx, h.r.now(), 100)
	must(t, err)
	if len(due) != 100 {
		t.Fatal("not-ready aggregate window not full")
	}
	for _, n := range due {
		if n.Intent.Kind != storage.ReactionNotification || n.Intent.ChatID != -123 {
			t.Fatal("text was not behind aggregate backlog")
		}
	}
	first := due[0]
	must(t, h.r.Deliver(ctx))
	must(t, h.r.Deliver(ctx))
	if summary != 1 {
		t.Fatal("not-ready album reactions starved ready text")
	}
	after, err := h.r.Store.Notification(ctx, first.ID)
	must(t, err)
	before := first
	before.NextAt = after.NextAt
	if !after.NextAt.After(h.r.now()) || !reflect.DeepEqual(before, after) || after.Attempts != 0 {
		t.Fatal("readiness skip fabricated attempt/outcome")
	}
	if h.job(ready, storage.ExtractionJob).State != storage.JobDone {
		t.Fatal("ready result lost")
	}
}

func TestObsoleteFailedReactionDefersWithoutOverwritingRealFailure(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.saved(1, "")
	must(t, h.r.Reconcile(ctx))
	must(t, h.r.PlanOutput(ctx))
	due, err := h.r.Store.DueNotifications(ctx, h.r.now(), 100)
	must(t, err)
	old := due[0]
	h.r.Sender = senderFunc(func(context.Context, notifications.Action, telegram.Gate) telegram.OutputOutcome {
		return telegram.OutputOutcome{Status: telegram.OutputRetryable}
	})
	must(t, h.r.Deliver(ctx))
	failed, err := h.r.Store.Notification(ctx, old.ID)
	must(t, err)
	if failed.State != storage.DeliveryFailed || failed.Attempts != 1 {
		t.Fatal("missing real failed reaction outcome")
	}
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	must(t, h.r.PlanOutput(ctx))
	h.advance(time.Second)
	text := h.texts()[0]
	must(t, h.r.Store.DeferNotification(ctx, text, h.r.now(), h.r.now().Add(time.Second)))
	h.advance(time.Second)
	calls := 0
	h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
		calls++
		if a.Emoji == notifications.StoredEmoji {
			t.Error("obsolete failed reaction retried")
		}
		return telegram.OutputOutcome{Status: telegram.OutputSent}
	})
	must(t, h.r.Deliver(ctx))
	after, err := h.r.Store.Notification(ctx, old.ID)
	must(t, err)
	before := failed
	before.NextAt = after.NextAt
	if !reflect.DeepEqual(before, after) || !after.NextAt.After(h.r.now()) || calls != 2 {
		t.Fatal("obsolete failed reaction changed real outcome or blocked ready text")
	}
}

func TestObsoleteAlbumIntentsDoNotRewriteEveryMinute(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.saved(1, "album")
	must(t, h.r.PlanOutput(ctx))
	old, err := h.r.Store.DueNotifications(ctx, h.r.now(), 100)
	must(t, err)
	h.saved(2, "album")
	must(t, h.r.PlanOutput(ctx))
	h.saved(3, "album")
	must(t, h.r.PlanOutput(ctx))
	must(t, h.r.Deliver(ctx))
	deferred := make([]storage.Notification, 0, len(old))
	for _, n := range old {
		after, err := h.r.Store.Notification(ctx, n.ID)
		must(t, err)
		if after.Attempts != 0 || !after.NextAt.Equal(h.r.now().Add(24*time.Hour).Truncate(time.Microsecond)) {
			t.Fatal("obsolete canonical state not durably deferred at the daily bound")
		}
		deferred = append(deferred, after)
	}
	for range 3 {
		h.advance(time.Minute)
		must(t, h.r.Deliver(ctx))
	}
	for _, n := range deferred {
		after, err := h.r.Store.Notification(ctx, n.ID)
		must(t, err)
		if !reflect.DeepEqual(n, after) {
			t.Fatal("obsolete intent rewritten on minute rechecks")
		}
	}
}

func TestClockStepBetweenDueEnumerationAndDeferralIsBenign(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	s := h.accept(1, "", h.data, "")
	must(t, h.r.Store.FinishTelegramCapture(ctx, s.ID, "oversize"))
	must(t, h.r.CaptureSettled(ctx))
	n := h.texts()[0]
	must(t, h.r.Store.DeferNotification(ctx, n, h.r.now(), h.r.now().Add(time.Second)))
	h.advance(time.Second)
	before, err := h.r.Store.Notification(ctx, n.ID)
	must(t, err)
	checks := 0
	h.r.Gate = gateFunc(func(int64) bool {
		checks++
		if checks == 2 {
			h.advance(-time.Minute)
		}
		return false
	})
	// Gate check1 is planning; check2 is the selected candidate immediately
	// before scope deferral, after DueNotifications observed its due timestamp.
	must(t, h.r.Deliver(ctx))
	if checks < 2 {
		t.Fatal("fixture did not step after enumeration")
	}
	after, err := h.r.Store.Notification(ctx, n.ID)
	must(t, err)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("not-currently-due snapshot mutated after clock step")
	}
	h.advance(time.Minute)
	must(t, h.r.Deliver(ctx))
	after, err = h.r.Store.Notification(ctx, n.ID)
	must(t, err)
	if !after.NextAt.After(h.r.now()) || after.Attempts != 0 {
		t.Fatal("clock recovery lost future scheduling or consumed text")
	}
}
