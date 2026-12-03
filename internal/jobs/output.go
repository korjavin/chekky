package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/notifications"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

type albumObservation struct {
	state string
	since time.Time
}
type intentPayload struct {
	Action     notifications.Action
	AlbumState string  `json:",omitempty"`
	After      []int64 `json:",omitempty"`
	PDFUpgrade string  `json:",omitempty"`
	// Notice marks the auth/config-park notice, keyed per source only.
	Notice bool `json:",omitempty"`
}
type planned struct {
	payload    intentPayload
	sourceID   int64
	resultID   *int64
	historical []notifications.Action
}

func identity(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func stable(p intentPayload) string {
	// One notice per source, independent of attempt, wording, result and album.
	if p.Notice {
		return "output-parked-v1:" + p.Action.SourceID
	}
	if p.PDFUpgrade != "" && p.Action.Kind == notifications.Reply {
		return "output-pdf-v1:" + p.PDFUpgrade
	}
	return "output-v1:" + identity(p)
}
func sourceID(id int64) string { return strconv.FormatInt(id, 10) }

func pdfUpgrade(s contracts.Source) string {
	if !policyFor(s).pdf || s.SHA256 == nil {
		return ""
	}
	return identity([]string{sourceID(s.ID), *s.SHA256, PDFExtractionVersion})
}

func pdfRejection(reason haiku.PDFRejectionReason) notifications.PDFRejection {
	switch reason {
	case haiku.PDFRejectRequestSize:
		return notifications.PDFRequestSize
	case haiku.PDFRejectPageLimit:
		return notifications.PDFPageLimit
	case haiku.PDFRejectContextLimit:
		return notifications.PDFContextLimit
	case haiku.PDFRejectInvalidDocument:
		return notifications.PDFInvalidDocument
	case haiku.PDFRejectEncryptedDocument:
		return notifications.PDFEncryptedDocument
	}
	return ""
}

func (r *Runtime) snapshots(ctx context.Context, w storage.SourceWorkSnapshot, entry storage.InboxEntry) (notifications.SourceSnapshot, notifications.ResultSnapshot, *int64, string, error) {
	s := w.Source
	policy := policyFor(s)
	si := notifications.SourceInput{ID: sourceID(s.ID), ChatID: s.Key.ChatID, MessageID: s.Key.MessageID, ChatType: entry.ChatType, Kind: notifications.Photo, Capture: notifications.CapturePending}
	if policy.pdf {
		si.Kind = notifications.PDF
	}
	if s.MediaGroupID != nil {
		si.AlbumID = *s.MediaGroupID
	}
	if s.Status == "stored" {
		si.Capture = notifications.Captured
	}
	ri := notifications.ResultInput{SourceID: si.ID, State: notifications.ResultPending}
	var resultID *int64
	var evidence string
	unavailable := false
	for _, j := range w.Jobs {
		if j.Kind != storage.ExtractionJob || j.Version != policy.version() {
			continue
		}
		// Eligibility is the selected job's park, not a result; evidence (and so
		// the album reaction state) is unchanged.
		unavailable = j.State == storage.JobParked && (j.Reason == storage.ReasonAuth || j.Reason == storage.ReasonConfig)
		record, err := r.Store.JobReceiptResult(ctx, j.ID)
		if err != nil {
			return notifications.SourceSnapshot{}, notifications.ResultSnapshot{}, nil, "", err
		}
		if record == nil {
			break
		}
		evidence = sourceID(record.Attempt.ID) + ":" + record.Result.Status
		if j.State != storage.JobDone || j.ResultAttemptID == nil || *j.ResultAttemptID != record.Attempt.ID || !policy.matches(s, j, record.Result) || !policy.terminal(record.Result) {
			ri.State = notifications.ResultOperator
			break
		}
		id := record.Attempt.ID
		resultID = &id
		ri.ID, ri.Durable = sourceID(id), true
		switch record.Result.Status {
		case "useful":
			ri.State = notifications.ResultPartial
			h := record.Result.Headers
			ri.Merchant, ri.Date, ri.Total, ri.Currency = h.Merchant, h.Date, h.Total, h.Currency
			ri.ItemsMaybeIncomplete = len(record.Result.Rejected) > 0 || !record.Result.ReportedComplete
			for _, row := range record.Result.Rows {
				ri.Rows = append(ri.Rows, notifications.RowInput{Accepted: true, Name: row.Name, Category: row.Category})
			}
		case "empty":
			ri.State = notifications.ResultEmpty
		case "unsupported":
			if policy.pdf {
				ri.State = notifications.ResultPDFRejected
				ri.PDFRejection = pdfRejection(record.Result.PDFRejection.Reason)
			} else {
				si.Kind = notifications.Unsupported
			}
		default:
			ri.State = notifications.ResultOperator
		}
		evidence += ":done"
		break
	}
	if unavailable {
		ri.State = notifications.ResultUnavailable
	}
	if policy.pdf && s.MediaGroupID != nil && *s.MediaGroupID != "" && !notifications.HasUsefulData(notifications.NewSourceSnapshot(si), notifications.NewResultSnapshot(ri)) {
		// Preserve the old album acknowledgment identity while the upgrade is
		// pending or has no useful data. This is NOT recognition result selection:
		// resultID/ri.ID/fields above stay bound solely to the native job. The old
		// deferred reply remains obsolete, including on operator failure/empty.
		for _, j := range w.Jobs {
			if j.Kind != storage.ExtractionJob || j.Version != ExtractionVersion || j.State != storage.JobDone || j.ResultAttemptID == nil {
				continue
			}
			old, err := r.Store.JobReceiptResult(ctx, j.ID)
			if err != nil {
				return notifications.SourceSnapshot{}, notifications.ResultSnapshot{}, nil, "", err
			}
			if old != nil && old.Attempt.ID == *j.ResultAttemptID && (extractionPolicy{}).matches(s, j, old.Result) && old.Result.Status == "unsupported" && old.Result.Failure != nil && !old.Result.Failure.Retryable && old.Result.Headers == (haiku.ReceiptHeaders{}) && len(old.Result.Rows) == 0 {
				ri.PDFDeferredID = sourceID(old.Attempt.ID)
				evidence = ri.PDFDeferredID + ":unsupported:done"
			}
			break
		}
	}
	return notifications.NewSourceSnapshot(si), notifications.NewResultSnapshot(ri), resultID, evidence, nil
}

// CaptureSettled runs only after original recovery and a complete bounded
// Poller.CapturePending pass, never while its final fetch is in flight.
func (r *Runtime) CaptureSettled(ctx context.Context) error {
	entries, err := r.Store.TelegramInbox(ctx)
	if err != nil {
		return err
	}
	for _, e := range entries {
		failure := storage.CaptureFailure("")
		capture := notifications.CapturePending
		if e.Outcome == "oversize" {
			failure, capture = storage.CaptureFailureOversize, notifications.CaptureOversize
		}
		if e.Outcome == "fetch_failed" && e.FetchAttempts >= storage.MaxFetchAttempts {
			failure, capture = storage.CaptureFailureFetchFailed, notifications.CaptureFailed
		}
		if failure == "" {
			continue
		}
		s, err := r.Store.Source(ctx, e.SourceID)
		if err != nil {
			return err
		}
		if !r.authorized(s) || s.Status == "stored" {
			continue
		}
		ss := notifications.NewSourceSnapshot(notifications.SourceInput{ID: sourceID(s.ID), ChatID: s.Key.ChatID, MessageID: s.Key.MessageID, ChatType: e.ChatType, Capture: capture})
		for _, a := range notifications.Plan(ss, notifications.ResultSnapshot{}, nil) {
			p := intentPayload{Action: a}
			body, err := json.Marshal(p)
			if err != nil {
				return ErrRuntime
			}
			_, err = r.Store.EnsureCaptureFailureNotification(ctx, storage.CaptureFailureNotice{StableKey: stable(p), SourceID: s.ID, ChatID: a.ChatID, MessageID: a.MessageID, Failure: failure, Payload: body})
			if err != nil {
				return err
			}
		}
	}
	return r.Reconcile(ctx)
}

func (r *Runtime) ensure(ctx context.Context, p planned) (storage.Notification, error) {
	if !p.payload.Action.Valid() {
		return storage.Notification{}, ErrRuntime
	}
	a := p.payload.Action
	// The first notice intent for a source stays; a later wording never rewrites it.
	if p.payload.Notice {
		old, err := r.Store.NotificationByKey(ctx, stable(p.payload))
		if err != nil {
			return storage.Notification{}, err
		}
		if old != nil {
			return *old, nil
		}
	}
	// A PDF upgrade is one semantic outcome chain. Keep its first immutable
	// payload and attempt budget even if a later formatter proposes new words.
	// The unique stable key also arbitrates concurrent planners without a reset.
	if p.payload.PDFUpgrade != "" {
		if a.Kind != notifications.Reply || p.resultID == nil {
			return storage.Notification{}, ErrRuntime
		}
		old, err := r.Store.NotificationByKey(ctx, stable(p.payload))
		if err != nil {
			return storage.Notification{}, err
		}
		if old != nil {
			return pdfOutcome(*old, p)
		}
	}
	// Spend/currency wording changed without changing extraction/result versions.
	// Honor any old text attempt (sent, ambiguous, failed or interrupted) before
	// creating a new content identity. Never rewrite its payload or reset it.
	if a.Kind == notifications.Reply && p.payload.PDFUpgrade == "" {
		for _, previous := range p.historical {
			legacy := p.payload
			legacy.Action = previous
			old, err := r.Store.NotificationByKey(ctx, stable(legacy))
			if err != nil {
				return storage.Notification{}, err
			}
			if old != nil && old.AttemptedAt != nil {
				return *old, nil
			}
		}
	}
	body, err := json.Marshal(p.payload)
	if err != nil {
		return storage.Notification{}, ErrRuntime
	}
	kind := storage.ReactionNotification
	if a.Kind == notifications.Reply {
		kind = storage.TextNotification
	}
	n, err := r.Store.EnsureNotification(ctx, storage.NotificationIntent{StableKey: stable(p.payload), SourceID: p.sourceID, ResultAttemptID: p.resultID, ChatID: a.ChatID, MessageID: a.MessageID, Kind: kind, Payload: body})
	if errors.Is(err, storage.ErrNotificationConflict) && p.payload.PDFUpgrade != "" {
		old, lookupErr := r.Store.NotificationByKey(ctx, stable(p.payload))
		if lookupErr != nil {
			return storage.Notification{}, lookupErr
		}
		if old != nil {
			return pdfOutcome(*old, p)
		}
	}
	return n, err
}

func pdfOutcome(n storage.Notification, p planned) (storage.Notification, error) {
	var saved intentPayload
	a := p.payload.Action
	if json.Unmarshal(n.Intent.Payload, &saved) != nil || !saved.Action.Valid() || saved.PDFUpgrade != p.payload.PDFUpgrade || stable(saved) != n.Intent.StableKey || saved.AlbumState != "" || len(saved.After) != 0 {
		return storage.Notification{}, storage.ErrNotificationConflict
	}
	if n.Intent.CaptureFailure != "" || n.Intent.Kind != storage.TextNotification || n.Intent.SourceID != p.sourceID || n.Intent.ChatID != a.ChatID || n.Intent.MessageID != a.MessageID || n.Intent.ResultAttemptID == nil || p.resultID == nil || *n.Intent.ResultAttemptID != *p.resultID {
		return storage.Notification{}, storage.ErrNotificationConflict
	}
	// Only formatter text/its content digest may differ. The source, exact
	// result, target and action kind remain the first chain's immutable binding.
	saved.Action.Text, saved.Action.ID = a.Text, a.ID
	if saved.Action != a {
		return storage.Notification{}, storage.ErrNotificationConflict
	}
	return n, nil
}

// desired reads all known album members (including pending/failed captures).
// Each changed canonical state first persists clears on every stored member;
// recomputation waits for all clears to be sent and two quiet seconds. Repeating
// this after restart recovers the same intents and order using only the ledger.
func (r *Runtime) desired(ctx context.Context) (map[string]planned, error) {
	entries, err := r.Store.TelegramInbox(ctx)
	if err != nil {
		return nil, err
	}
	inbox := make(map[int64]storage.InboxEntry)
	for _, e := range entries {
		inbox[e.SourceID] = e
	}
	sources, err := r.Store.Sources(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]planned)
	seen := make(map[string]bool)
	add := func(p planned) error {
		if notice(p.payload.Action) {
			// Never the PDF upgrade chain or a historical lookup: those belong to
			// the later recognition outcome.
			p.payload.Notice, p.historical = true, nil
		} else if p.payload.Action.Kind == notifications.Reply {
			s, err := r.Store.Source(ctx, p.sourceID)
			if err != nil {
				return err
			}
			p.payload.PDFUpgrade = pdfUpgrade(s)
		}
		n, err := r.ensure(ctx, p)
		if err != nil {
			return err
		}
		// A historical attempt can supersede even an already queued replacement.
		// Only the identity ensure selected may be eligible for delivery.
		if key := stable(p.payload); n.Intent.StableKey == key {
			out[key] = p
		}
		return nil
	}
	for _, source := range sources {
		if !r.authorized(source) {
			continue
		}
		w, err := r.Store.SourceWork(ctx, source.ID)
		if err != nil {
			return nil, err
		}
		s, result, resultID, _, err := r.snapshots(ctx, w, inbox[source.ID])
		if err != nil {
			return nil, err
		}
		if source.MediaGroupID == nil || *source.MediaGroupID == "" {
			for _, a := range notifications.Plan(s, result, nil) {
				if err := add(planned{payload: intentPayload{Action: a}, sourceID: source.ID, resultID: resultReference(a, resultID), historical: notifications.HistoricalReplies(s, result)}); err != nil {
					return nil, err
				}
			}
			continue
		}
		albumID := *source.MediaGroupID
		albumKey := strconv.FormatInt(source.Key.ChatID, 10) + ":" + albumID
		if seen[albumKey] {
			continue
		}
		seen[albumKey] = true
		album, err := r.Store.KnownAlbum(ctx, source.Key.ChatID, albumID)
		if err != nil {
			return nil, err
		}
		var members []notifications.AlbumMember
		var states []string
		results := make(map[int64]*int64)
		allAuthorized := true
		for _, w := range album.Members {
			allAuthorized = allAuthorized && r.authorized(w.Source)
			ms, mr, rid, evidence, err := r.snapshots(ctx, w, inbox[w.Source.ID])
			if err != nil {
				return nil, err
			}
			members = append(members, notifications.AlbumMember{Source: ms, Result: mr})
			results[w.Source.ID] = rid
			states = append(states, sourceID(w.Source.ID)+":"+w.Source.Status+":"+evidence)
		}
		if !allAuthorized {
			continue
		}
		state := identity(states)
		if r.albums == nil {
			r.albums = make(map[string]albumObservation)
		}
		obs, exists := r.albums[albumKey]
		if !exists || obs.state != state {
			obs = albumObservation{state, r.now()}
			r.albums[albumKey] = obs
		}
		var after []int64
		for _, w := range album.Members {
			if w.Source.Status != "stored" {
				continue
			}
			a := notifications.NewAction(notifications.Action{Kind: notifications.Reaction, ChatID: w.Source.Key.ChatID, ChatType: inbox[w.Source.ID].ChatType, MessageID: w.Source.Key.MessageID, SourceID: sourceID(w.Source.ID)})
			// Historical sources without an ingress chat type remain quiet.
			if !a.Valid() {
				continue
			}
			p := planned{payload: intentPayload{Action: a, AlbumState: state}, sourceID: w.Source.ID}
			n, err := r.ensure(ctx, p)
			if err != nil {
				return nil, err
			}
			out[stable(p.payload)] = p
			after = append(after, n.ID)
		}
		as := notifications.NewAlbumSnapshot(albumID, members)
		for i, w := range album.Members {
			for _, a := range notifications.Plan(members[i].Source, members[i].Result, &as) {
				if a.Kind == notifications.Reply {
					if err := add(planned{payload: intentPayload{Action: a}, sourceID: w.Source.ID, resultID: resultReference(a, results[w.Source.ID]), historical: notifications.HistoricalReplies(members[i].Source, members[i].Result)}); err != nil {
						return nil, err
					}
					continue
				}
				// The planner's aggregate identity is carried in the payload; the
				// ledger reference is the actual target member, without a result FK.
				for _, target := range album.Members {
					if target.Source.Key.MessageID != a.MessageID || target.Source.Status != "stored" {
						continue
					}
					if err := add(planned{payload: intentPayload{Action: a, AlbumState: state, After: after}, sourceID: target.Source.ID}); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return out, nil
}
func notice(a notifications.Action) bool {
	return a.Kind == notifications.Reply && a.Text == notifications.UnavailableText
}
func resultReference(a notifications.Action, id *int64) *int64 {
	if a.ResultID == "" {
		return nil
	}
	return id
}
func (r *Runtime) PlanOutput(ctx context.Context) error { _, err := r.desired(ctx); return err }

func (r *Runtime) Deliver(ctx context.Context) error {
	// Plan the historical set once per pass. Immediately before each send,
	// revalidate only its current source/album and the current authorization.
	current, err := r.desired(ctx)
	if err != nil {
		return err
	}
	due, err := r.Store.DueNotifications(ctx, r.now(), 100)
	if err != nil {
		return err
	}
	for _, n := range due {
		if err := ctx.Err(); err != nil {
			return err
		}
		var p intentPayload
		if err := json.Unmarshal(n.Intent.Payload, &p); err != nil || !p.Action.Valid() || stable(p) != n.Intent.StableKey {
			return ErrRuntime
		}
		a := p.Action
		if a.ChatID != n.Intent.ChatID || a.MessageID != n.Intent.MessageID || (a.Kind == notifications.Reply) != (n.Intent.Kind == storage.TextNotification) {
			return ErrRuntime
		}
		s, err := r.Store.Source(ctx, n.Intent.SourceID)
		if err != nil {
			return err
		}
		if !r.authorized(s) {
			if err := r.deferCandidate(ctx, n, 30*time.Second); err != nil {
				return err
			}
			continue
		}
		_, wanted := current[n.Intent.StableKey]
		if n.Intent.CaptureFailure != "" {
			wanted = true
		} else if wanted {
			wanted, err = r.currentIntent(ctx, p, s)
			if err != nil {
				return err
			}
		} // capture failures use the atomic ledger eligibility gate below
		if !wanted {
			if err := r.deferCandidate(ctx, n, 24*time.Hour); err != nil {
				return err
			}
			continue
		}
		if p.AlbumState != "" {
			ready := true
			var recheck time.Duration
			if len(p.After) > 0 {
				for _, obs := range r.albums {
					if obs.state == p.AlbumState && r.now().Sub(obs.since) < albumQuiet {
						ready = false
						if remaining := albumQuiet - r.now().Sub(obs.since); remaining > recheck {
							recheck = remaining
						}
					}
				}
			}
			for _, id := range p.After {
				dep, err := r.Store.Notification(ctx, id)
				if err != nil {
					return err
				}
				if dep.State != storage.DeliverySent {
					ready = false
					if permanentlyRejectedClear(dep) {
						recheck = 24 * time.Hour
					} else if recheck < time.Second {
						recheck = time.Second
					}
				}
			}
			if !ready {
				if err := r.deferCandidate(ctx, n, recheck); err != nil {
					return err
				}
				continue
			}
		}
		now := r.now()
		attempt, err := r.Store.MarkAttempted(ctx, n.ID, now, now.Add(outputWindow))
		if errors.Is(err, storage.ErrNotificationSuppressed) {
			continue
		}
		if err != nil {
			return err
		}
		op, cancel := context.WithTimeout(ctx, outputTimeout)
		outcome := r.Sender.Send(op, a, r.Gate)
		cancel()
		// MarkAttempted already suppressed text, even preflight 429/no send.
		// Keep the returned outcome on shutdown without another network call.
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		delivery := deliveryOutcome(outcome, n.Attempts, r.now())
		if outcome.Status == telegram.OutputSent && outcome.MessageID > 0 && a.Kind == notifications.Reply && n.Intent.ResultAttemptID != nil && n.Intent.CaptureFailure == "" {
			delivery.SentReference = &storage.SentReference{ChatID: a.ChatID, MessageID: outcome.MessageID, SourceID: s.ID, Kind: storage.SummaryReference}
		}
		err = r.Store.RecordOutcome(cleanup, attempt, delivery, r.now())
		done()
		if err != nil {
			return err
		}
	}
	return nil
}

// Only the actual rejected-delivery outcome plus its exhausted retry horizon
// proves a permanent clear block. Transient failures with many attempts do not.
func permanentlyRejectedClear(n storage.Notification) bool {
	if n.Intent.Kind != storage.ReactionNotification || n.State != storage.DeliveryFailed || n.Reason != storage.DeliveryReasonRejected || n.Attempts < maxAttempts || n.AttemptedAt == nil {
		return false
	}
	var payload intentPayload
	if json.Unmarshal(n.Intent.Payload, &payload) != nil || !payload.Action.Valid() || stable(payload) != n.Intent.StableKey || payload.Action.Kind != notifications.Reaction || payload.Action.Emoji != "" {
		return false
	}
	return !n.NextAt.Before(n.AttemptedAt.AddDate(100, 0, 0))
}

func (r *Runtime) deferCandidate(ctx context.Context, n storage.Notification, delay time.Duration) error {
	now := r.now().Truncate(time.Microsecond)
	// A wall-clock step after enumeration can make this snapshot no longer
	// due. Leave it recoverable until its due time rather than stopping workers.
	if now.Before(n.NextAt) {
		return nil
	}
	if delay < time.Microsecond {
		delay = time.Microsecond
	}
	err := r.Store.DeferNotification(ctx, n, now, now.Add(delay))
	if errors.Is(err, storage.ErrNotificationSuppressed) {
		return nil
	}
	return err
}

// currentIntent never rescans unrelated historical sources or writes intents.
// This closes changes during a previous Send without O(due * all sources) work.
func (r *Runtime) currentIntent(ctx context.Context, p intentPayload, s contracts.Source) (bool, error) {
	if p.AlbumState != "" {
		if s.MediaGroupID == nil || *s.MediaGroupID == "" {
			return false, nil
		}
		album, err := r.Store.KnownAlbum(ctx, s.Key.ChatID, *s.MediaGroupID)
		if err != nil {
			return false, err
		}
		var states []string
		for _, w := range album.Members {
			if !r.authorized(w.Source) {
				return false, nil
			}
			_, _, _, evidence, err := r.snapshots(ctx, w, storage.InboxEntry{})
			if err != nil {
				return false, err
			}
			states = append(states, sourceID(w.Source.ID)+":"+w.Source.Status+":"+evidence)
		}
		return identity(states) == p.AlbumState, nil
	}
	w, err := r.Store.SourceWork(ctx, s.ID)
	if err != nil {
		return false, err
	}
	ss, rs, _, _, err := r.snapshots(ctx, w, storage.InboxEntry{ChatType: p.Action.ChatType})
	if err != nil {
		return false, err
	}
	for _, a := range notifications.Plan(ss, rs, nil) {
		if p.PDFUpgrade != "" && p.PDFUpgrade == pdfUpgrade(s) && a.Kind == notifications.Reply && a.SourceID == p.Action.SourceID && a.ResultID == p.Action.ResultID && a.ChatID == p.Action.ChatID && a.MessageID == p.Action.MessageID {
			return true, nil
		}
		// A queued notice is current only while the park is (any wording).
		if p.Notice && notice(a) && a.SourceID == p.Action.SourceID && a.ChatID == p.Action.ChatID && a.MessageID == p.Action.MessageID {
			return true, nil
		}
		if a.ID == p.Action.ID {
			return true, nil
		}
	}
	return false, nil
}

func deliveryOutcome(o telegram.OutputOutcome, attempts int, now time.Time) storage.DeliveryOutcome {
	delay := backoff(attempts + 1)
	if o.RetryAfter > delay {
		delay = o.RetryAfter
	}
	if delay > 24*time.Hour {
		delay = 24 * time.Hour
	}
	out := storage.DeliveryOutcome{State: storage.DeliveryFailed, Reason: storage.DeliveryReasonUnavailable, NextAt: now.Add(delay)}
	switch o.Status {
	case telegram.OutputSent:
		out.State, out.Reason = storage.DeliverySent, storage.DeliveryReasonSent
	case telegram.OutputAmbiguous:
		out.State, out.Reason = storage.DeliveryAmbiguous, storage.DeliveryReasonUnknown
	case telegram.OutputRejected:
		out.Reason = storage.DeliveryReasonRejected
		if attempts+1 >= maxAttempts {
			out.NextAt = now.AddDate(100, 0, 0)
		}
	case telegram.OutputRetryable:
		if o.RetryAfter > 0 {
			out.Reason = storage.DeliveryReasonRateLimited
		}
	}
	return out
}
