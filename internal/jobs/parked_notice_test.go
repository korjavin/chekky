package jobs

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/notifications"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

// notices counts due text intents carrying the fixed park notice.
func (h *harness) notices() int {
	h.t.Helper()
	n := 0
	for _, x := range h.texts() {
		var p intentPayload
		must(h.t, json.Unmarshal(x.Intent.Payload, &p))
		if p.Action.Text == notifications.UnavailableText {
			// The previous image validates every due row as output-v1 over exactly
			// these fields; anything else would stop its output loop on rollback.
			var old struct {
				Action     notifications.Action
				AlbumState string  `json:",omitempty"`
				After      []int64 `json:",omitempty"`
				PDFUpgrade string  `json:",omitempty"`
			}
			must(h.t, json.Unmarshal(x.Intent.Payload, &old))
			if x.Intent.ResultAttemptID != nil || old.PDFUpgrade != "" || old.AlbumState != "" || x.Intent.StableKey != "output-v1:"+identity(old) {
				h.t.Fatal("park notice has the wrong identity")
			}
			n++
		}
	}
	return n
}

func (h *harness) record() *[]notifications.Action {
	var sent []notifications.Action
	h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
		sent = append(sent, a)
		return telegram.OutputOutcome{Status: telegram.OutputSent}
	})
	return &sent
}

// deliver plans and runs enough passes for album clears and quiet time.
func (h *harness) deliver() {
	h.t.Helper()
	ctx := context.Background()
	must(h.t, h.r.PlanOutput(ctx))
	for range 3 {
		must(h.t, h.r.Deliver(ctx))
		h.advance(albumQuiet)
	}
}

func replies(sent []notifications.Action, message int64) (notice, other int) {
	for _, a := range sent {
		if a.Kind != notifications.Reply || a.MessageID != message {
			continue
		}
		if a.Text == notifications.UnavailableText {
			notice++
		} else {
			other++
		}
	}
	return
}

func lastReaction(sent []notifications.Action) notifications.Action {
	for i := len(sent) - 1; i >= 0; i-- {
		if sent[i].Kind == notifications.Reaction {
			return sent[i]
		}
	}
	return notifications.Action{}
}

func TestAuthParkedPhotoGetsOneNoticeThenUsefulReply(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	s := h.saved(1, "")
	must(t, h.r.Reconcile(ctx))
	h.provider = func(*http.Request) (*http.Response, error) {
		return response(401, []byte(`{"error":{"type":"authentication_error"}}`)), nil
	}
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	if j := h.job(s, storage.ExtractionJob); j.State != storage.JobParked || j.Reason != storage.ReasonAuth {
		t.Fatal("not parked auth")
	}
	sent := h.record()
	h.deliver()
	if n, o := replies(*sent, 1); n != 1 || o != 0 || lastReaction(*sent).Emoji != notifications.StoredEmoji {
		t.Fatal("parked auth: want one notice and the stored reaction")
	}
	// Restart while parked, then a start whose re-arm parks auth again: no repeat.
	h.restart()
	h.deliver()
	h.rearm(1)
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	h.deliver()
	if n, _ := replies(*sent, 1); n != 1 {
		t.Fatal("park notice repeated")
	}
	// Repaired key: the normal reply goes out and 👍 replaces ✍.
	h.restart()
	h.provider = nil
	h.rearm(1)
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	h.deliver()
	if n, o := replies(*sent, 1); n != 1 || o != 1 || lastReaction(*sent).Emoji != notifications.ExtractedEmoji {
		t.Fatal("recovered source lost its useful reply or 👍")
	}
}

func TestOnlyCredentialParksGetNotice(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason storage.Reason
		status int
		want   int
	}{
		{"config", storage.ReasonConfig, 0, 1},
		{"auth", storage.ReasonAuth, 0, 1},
		{"verification_failed", storage.ReasonVerificationFailed, 0, 0},
		{"scope_revoked", storage.ReasonScopeRevoked, 0, 0},
		{"exhausted_timeout", storage.ReasonTimeout, 0, 0},
		{"retry_unavailable", "", 503, 0},
		{"retry_rate_limited", "", 429, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			s := h.saved(1, "")
			if tc.reason != "" {
				h.parkExtraction(s, ExtractionVersion, tc.reason)
			} else {
				must(t, h.r.Reconcile(ctx))
				h.provider = func(*http.Request) (*http.Response, error) { return response(tc.status, []byte(`{}`)), nil }
				must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
				if h.job(s, storage.ExtractionJob).State != storage.JobRetry {
					t.Fatal("not retrying")
				}
			}
			must(t, h.r.PlanOutput(ctx))
			if h.notices() != tc.want || len(h.texts()) != tc.want {
				t.Fatalf("got %d notices, want %d", h.notices(), tc.want)
			}
		})
	}
	// Archive parks never notify.
	h := setup(t)
	h.saved(1, "")
	must(t, h.r.Reconcile(context.Background()))
	h.parkDue(storage.ArchiveJob, storage.ReasonAuth)
	must(t, h.r.PlanOutput(context.Background()))
	if len(h.texts()) != 0 {
		t.Fatal("archive park notified")
	}
}

func TestAuthParkedPDFNoticeKeepsUpgradeOutcome(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	s := savedPDF(h, 1, "")
	must(t, h.r.Reconcile(ctx))
	h.provider = func(*http.Request) (*http.Response, error) { return response(401, []byte(`{}`)), nil }
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	sent := h.record()
	h.deliver()
	if n, o := replies(*sent, 1); n != 1 || o != 0 {
		t.Fatal("parked PDF: want one notice")
	}
	key := "output-pdf-v1:" + pdfUpgrade(s)
	if old, err := h.r.Store.NotificationByKey(ctx, key); err != nil || old != nil {
		t.Fatal("notice consumed the PDF recognition outcome")
	}
	h.restart()
	h.provider = nil
	h.rearm(1)
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	h.deliver()
	if n, o := replies(*sent, 1); n != 1 || o != 1 {
		t.Fatal("recovered PDF lost its useful reply")
	}
	if n, err := h.r.Store.NotificationByKey(ctx, key); err != nil || n == nil || n.State != storage.DeliverySent {
		t.Fatal("useful PDF reply not on its output-pdf-v1 chain")
	}
}

func TestQueuedNoticeDroppedAfterRecovery(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	s := h.saved(1, "")
	h.parkExtraction(s, ExtractionVersion, storage.ReasonAuth)
	must(t, h.r.PlanOutput(ctx))
	if h.notices() != 1 {
		t.Fatal("notice not queued")
	}
	h.restart()
	h.rearm(1)
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	sent := h.record()
	h.deliver()
	if n, o := replies(*sent, 1); n != 0 || o != 1 {
		t.Fatal("stale notice sent after recovery")
	}
}

func TestMixedAlbumNoticeQuotesOnlyParkedMember(t *testing.T) {
	run := func(reason storage.Reason) (*harness, contracts.Source, []notifications.Action) {
		h := setup(t)
		parked, useful := h.saved(1, "album"), h.saved(2, "album")
		h.parkExtraction(parked, ExtractionVersion, reason)
		must(t, h.r.Reconcile(context.Background()))
		must(t, h.r.WorkOne(context.Background(), storage.ExtractionJob))
		if h.job(useful, storage.ExtractionJob).State != storage.JobDone {
			t.Fatal("useful member not done")
		}
		sent := h.record()
		h.deliver()
		return h, parked, *sent
	}
	h, parked, withNotice := run(storage.ReasonAuth)
	_, _, quiet := run(storage.ReasonTimeout)
	var a, b []notifications.Action
	for _, x := range withNotice {
		if x.Kind == notifications.Reaction {
			a = append(a, x)
		}
	}
	for _, x := range quiet {
		if x.Kind == notifications.Reaction {
			b = append(b, x)
		}
	}
	if len(a) == 0 || !reflect.DeepEqual(a, b) {
		t.Fatal("notice changed the album reaction")
	}
	if n, o := replies(withNotice, 1); n != 1 || o != 0 {
		t.Fatal("parked member not quoted once with the notice")
	}
	if n, o := replies(withNotice, 2); n != 0 || o != 1 {
		t.Fatal("useful member got the notice or lost its reply")
	}
	h.restart()
	sent := h.record()
	h.rearm(1)
	must(t, h.r.WorkOne(context.Background(), storage.ExtractionJob))
	if h.job(parked, storage.ExtractionJob).State != storage.JobDone {
		t.Fatal("parked member not recovered")
	}
	h.deliver()
	if n, o := replies(*sent, 1); n != 0 || o != 1 || lastReaction(*sent).Emoji != notifications.ExtractedEmoji || lastReaction(*sent).MessageID != 1 {
		t.Fatal("recovered member lost its reply or the album 👍")
	}
	for _, x := range *sent {
		if strings.Contains(x.Text, notifications.UnavailableText) {
			t.Fatal("notice repeated after recovery")
		}
	}
}
