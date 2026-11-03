package storage

import (
	"bytes"
	"context"
	"database/sql"
	"time"
)

type NotificationKind string

const (
	TextNotification     NotificationKind = "text"
	ReactionNotification NotificationKind = "reaction"
)

type DeliveryState string

const (
	DeliveryPending   DeliveryState = "pending"
	DeliveryAttempted DeliveryState = "attempted"
	DeliverySent      DeliveryState = "sent"
	DeliveryFailed    DeliveryState = "failed"
	DeliveryAmbiguous DeliveryState = "ambiguous"
)

type DeliveryReason string

const (
	DeliveryReasonSent        DeliveryReason = "sent"
	DeliveryReasonTimeout     DeliveryReason = "timeout"
	DeliveryReasonUnavailable DeliveryReason = "unavailable"
	DeliveryReasonRateLimited DeliveryReason = "rate_limited"
	DeliveryReasonDenied      DeliveryReason = "denied"
	DeliveryReasonRejected    DeliveryReason = "rejected"
	DeliveryReasonUnknown     DeliveryReason = "unknown"
)

// NotificationIntent contains private payload/target data. StableKey must be an
// opaque deterministic identity, never receipt text, a credential or a URL.
type NotificationIntent struct {
	StableKey         string
	SourceID          int64
	ResultAttemptID   *int64
	ChatID, MessageID int64
	Kind              NotificationKind
	Payload           []byte
	CaptureFailure    CaptureFailure
}

// CaptureFailure is a closed terminal capture signal, never a saved/extracted
// signal. An empty value belongs only to ordinary stored-source notifications.
type CaptureFailure string

const (
	CaptureFailureOversize    CaptureFailure = "oversize"
	CaptureFailureFetchFailed CaptureFailure = "fetch_failed"
)

// CaptureFailureNotice permits only failure text: no reaction or result slot.
// Payload is the matching serialized .18 text action, mapped by the caller.
type CaptureFailureNotice struct {
	StableKey         string
	SourceID          int64
	ChatID, MessageID int64
	Failure           CaptureFailure
	Payload           []byte
}
type Notification struct {
	ID          int64
	Intent      NotificationIntent
	State       DeliveryState
	Attempts    int
	Token       string
	AttemptedAt *time.Time
	NextAt      time.Time
	Reason      DeliveryReason
}
type DeliveryAttempt struct {
	Notification Notification
	Token        string
}
type DeliveryOutcome struct {
	State  DeliveryState
	Reason DeliveryReason
	NextAt time.Time
	// Optional actual Telegram send result; never fill for failed/ambiguous
	// sends or reactions. Old callers without a sent ID remain unchanged.
	SentReference *SentReference
	// Actual confirmed Telegram Message.date, optional for older transports.
	SentAt time.Time
}

const notificationColumns = `id,stable_key,source_id,result_attempt_id,chat_id,message_id,kind,payload,capture_failure,state,attempts,token,attempted_at,next_at,reason`

func scanNotification(row receiptScanner) (Notification, error) {
	var n Notification
	var token *string
	var attempted *int64
	var next int64
	e := row.Scan(&n.ID, &n.Intent.StableKey, &n.Intent.SourceID, &n.Intent.ResultAttemptID, &n.Intent.ChatID, &n.Intent.MessageID, &n.Intent.Kind, &n.Intent.Payload, &n.Intent.CaptureFailure, &n.State, &n.Attempts, &token, &attempted, &next, &n.Reason)
	if token != nil {
		n.Token = *token
	}
	if attempted != nil {
		t := time.UnixMicro(*attempted).UTC()
		n.AttemptedAt = &t
	}
	n.NextAt = time.UnixMicro(next).UTC()
	return n, e
}
func sameIntent(a, b NotificationIntent) bool {
	return a.StableKey == b.StableKey && a.SourceID == b.SourceID && a.ChatID == b.ChatID && a.MessageID == b.MessageID && a.Kind == b.Kind && a.CaptureFailure == b.CaptureFailure && bytes.Equal(a.Payload, b.Payload) &&
		((a.ResultAttemptID == nil && b.ResultAttemptID == nil) || (a.ResultAttemptID != nil && b.ResultAttemptID != nil && *a.ResultAttemptID == *b.ResultAttemptID))
}
func (s *Store) EnsureNotification(ctx context.Context, in NotificationIntent) (Notification, error) {
	if in.CaptureFailure != "" {
		return Notification{}, ErrWorkInvalid
	}
	return s.ensureNotification(ctx, in)
}

// EnsureCaptureFailureNotification is the sole unstored-source exception.
// A conservative fetch_failed inbox state is terminal only after exhaustion.
func (s *Store) EnsureCaptureFailureNotification(ctx context.Context, notice CaptureFailureNotice) (Notification, error) {
	if notice.Failure != CaptureFailureOversize && notice.Failure != CaptureFailureFetchFailed {
		return Notification{}, ErrWorkInvalid
	}
	return s.ensureNotification(ctx, NotificationIntent{StableKey: notice.StableKey, SourceID: notice.SourceID, ChatID: notice.ChatID, MessageID: notice.MessageID, Kind: TextNotification, Payload: notice.Payload, CaptureFailure: notice.Failure})
}

func captureFailureEvidence(ctx context.Context, tx *sql.Tx, in NotificationIntent) error {
	var id int64
	e := tx.QueryRowContext(ctx, `SELECT s.id FROM sources s JOIN telegram_inbox i ON i.source_id=s.id WHERE s.id=? AND s.chat_id=? AND s.message_id=? AND s.status IN ('pending','save_failed') AND i.outcome=? AND (i.outcome='oversize' OR (i.outcome='fetch_failed' AND i.fetch_attempts>=?))`, in.SourceID, in.ChatID, in.MessageID, in.CaptureFailure, MaxFetchAttempts).Scan(&id)
	if e == sql.ErrNoRows {
		return ErrWorkEvidence
	}
	return safeLedger(ctx, e)
}

func (s *Store) ensureNotification(ctx context.Context, in NotificationIntent) (Notification, error) {
	if !attemptKeyPattern.MatchString(in.StableKey) || len(in.Payload) == 0 || len(in.Payload) > 16384 || (in.Kind != TextNotification && in.Kind != ReactionNotification) {
		return Notification{}, ErrWorkInvalid
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return Notification{}, safeLedger(ctx, e)
	}
	defer tx.Rollback()
	// A key reuse conflicts even when its new source/target would be invalid.
	n, e := scanNotification(tx.QueryRowContext(ctx, `SELECT `+notificationColumns+` FROM work_notifications WHERE stable_key=?`, in.StableKey))
	if e == nil {
		if !sameIntent(n.Intent, in) {
			return Notification{}, ErrNotificationConflict
		}
		if in.CaptureFailure != "" {
			if e = captureFailureEvidence(ctx, tx, in); e != nil {
				return Notification{}, e
			}
		}
		return n, nil
	}
	if e != sql.ErrNoRows {
		return Notification{}, safeLedger(ctx, e)
	}
	if in.CaptureFailure != "" {
		if e = captureFailureEvidence(ctx, tx, in); e != nil {
			return Notification{}, e
		}
	} else {
		var sourceID int64
		if e = tx.QueryRowContext(ctx, `SELECT id FROM sources WHERE id=? AND status='stored' AND chat_id=? AND message_id=?`, in.SourceID, in.ChatID, in.MessageID).Scan(&sourceID); e != nil {
			return Notification{}, lookupError(ctx, e, ErrWorkEvidence)
		}
	}
	if in.ResultAttemptID != nil {
		var id int64
		if e = tx.QueryRowContext(ctx, `SELECT attempt_id FROM receipt_results WHERE attempt_id=? AND source_id=?`, *in.ResultAttemptID, in.SourceID).Scan(&id); e != nil {
			return Notification{}, lookupError(ctx, e, ErrWorkEvidence)
		}
	}
	r, e := tx.ExecContext(ctx, `INSERT INTO work_notifications(stable_key,source_id,result_attempt_id,chat_id,message_id,kind,payload,capture_failure) VALUES(?,?,?,?,?,?,?,?)`, in.StableKey, in.SourceID, in.ResultAttemptID, in.ChatID, in.MessageID, in.Kind, in.Payload, in.CaptureFailure)
	if e != nil {
		return Notification{}, safeLedger(ctx, e)
	}
	id, e := r.LastInsertId()
	if e != nil {
		return Notification{}, safeLedger(ctx, e)
	}
	n, e = scanNotification(tx.QueryRowContext(ctx, `SELECT `+notificationColumns+` FROM work_notifications WHERE id=?`, id))
	if e != nil {
		return Notification{}, safeLedger(ctx, e)
	}
	if e = tx.Commit(); e != nil {
		return Notification{}, safeLedger(ctx, e)
	}
	return n, nil
}
func (s *Store) Notification(ctx context.Context, id int64) (Notification, error) {
	n, e := scanNotification(s.db.QueryRowContext(ctx, `SELECT `+notificationColumns+` FROM work_notifications WHERE id=?`, id))
	return n, lookupError(ctx, e, ErrWorkNotFound)
}

// NotificationByKey reads an immutable intent without creating or reopening it.
// A missing key returns nil, nil; formatter upgrades can retain text suppression.
func (s *Store) NotificationByKey(ctx context.Context, key string) (*Notification, error) {
	n, e := scanNotification(s.db.QueryRowContext(ctx, `SELECT `+notificationColumns+` FROM work_notifications WHERE stable_key=?`, key))
	if e == sql.ErrNoRows {
		return nil, nil
	}
	if e != nil {
		return nil, safeLedger(ctx, e)
	}
	return &n, nil
}

const notificationEligible = `(state='pending' OR (kind='reaction' AND state IN ('attempted','failed','ambiguous'))) AND next_at<=?`
const notificationFailureEligible = `(capture_failure='' OR EXISTS(SELECT 1 FROM sources s JOIN telegram_inbox i ON i.source_id=s.id WHERE s.id=work_notifications.source_id AND s.status IN ('pending','save_failed') AND i.outcome=work_notifications.capture_failure AND (i.outcome='oversize' OR (i.outcome='fetch_failed' AND i.fetch_attempts>=?))))`

// DueNotifications only enumerates candidates. MarkAttempted is the atomic
// gate; enumeration never authorizes delivery. Text leaves this set permanently
// before the network call, including when the process crashes before that call.
func (s *Store) DueNotifications(ctx context.Context, now time.Time, limit int) ([]Notification, error) {
	if !validWorkTime(now) || limit < 1 || limit > 1000 {
		return nil, ErrWorkInvalid
	}
	rows, e := s.db.QueryContext(ctx, `SELECT `+notificationColumns+` FROM work_notifications WHERE `+notificationEligible+` AND `+notificationFailureEligible+` ORDER BY next_at,id LIMIT ?`, now.UnixMicro(), MaxFetchAttempts, limit)
	if e != nil {
		return nil, safeLedger(ctx, e)
	}
	defer rows.Close()
	var ns []Notification
	for rows.Next() {
		n, e := scanNotification(rows)
		if e != nil {
			return nil, safeLedger(ctx, e)
		}
		ns = append(ns, n)
	}
	return ns, safeLedger(ctx, rows.Err())
}

// DeferNotification postpones a due scheduler candidate without attempting
// delivery. Only next_at changes; all mutable snapshot fields fence concurrent
// MarkAttempted, RecordOutcome and deferrals. A deferral grants no send permission
// and never reopens attempted text. The maximum horizon from now is 24 hours.
func (s *Store) DeferNotification(ctx context.Context, expected Notification, now, nextAt time.Time) error {
	nowUS, validNow := notificationMicros(now)
	nextUS, validNext := notificationMicros(nextAt)
	oldUS, validOld := notificationMicros(expected.NextAt)
	if expected.ID <= 0 || expected.Attempts < 0 || !validNow || !validNext || !validOld || nowUS <= 0 || oldUS < 0 ||
		nextUS <= nowUS || nextUS <= oldUS || nextUS-nowUS > int64(24*time.Hour/time.Microsecond) {
		return ErrWorkInvalid
	}
	var token, attempted any
	if expected.Token != "" {
		token = expected.Token
	}
	if expected.AttemptedAt != nil {
		us, valid := notificationMicros(*expected.AttemptedAt)
		if !valid || us <= 0 {
			return ErrWorkInvalid
		}
		attempted = us
	}
	e := changed(s.db.ExecContext(ctx, `UPDATE work_notifications SET next_at=? WHERE id=? AND state=? AND attempts=? AND token IS ? AND attempted_at IS ? AND next_at=? AND reason=? AND `+
		notificationEligible+` AND (kind='reaction' OR (kind='text' AND attempts=0 AND token IS NULL AND attempted_at IS NULL)) AND `+notificationFailureEligible,
		nextUS, expected.ID, expected.State, expected.Attempts, token, attempted, oldUS, expected.Reason, nowUS, MaxFetchAttempts))
	if e == ErrStaleClaim {
		return ErrNotificationSuppressed
	}
	return safeLedger(ctx, e)
}

// UnixMicro alone can wrap for times outside its int64 range. Round-tripping
// the normalized instant rejects overflow without duration arithmetic on times.
func notificationMicros(t time.Time) (int64, bool) {
	normalized := t.UTC().Truncate(time.Microsecond)
	us := normalized.UnixMicro()
	return us, !t.IsZero() && time.UnixMicro(us).Equal(normalized)
}

// MarkAttempted commits before sending. retryAfter is an exclusive attempt
// window for idempotent reactions. It NEVER re-enables attempted text.
func (s *Store) MarkAttempted(ctx context.Context, id int64, now, retryAfter time.Time) (DeliveryAttempt, error) {
	if !validWorkTime(now) || !retryAfter.After(now) {
		return DeliveryAttempt{}, ErrWorkInvalid
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return DeliveryAttempt{}, safeLedger(ctx, e)
	}
	defer tx.Rollback()
	token, e := workToken()
	if e != nil {
		return DeliveryAttempt{}, e
	}
	// A source may have been recovered after intent creation. Suppress a stale
	// not-saved notice atomically with the usual pre-send gate; never reset it.
	e = changed(tx.ExecContext(ctx, `UPDATE work_notifications SET state='attempted',attempts=attempts+1,token=?,attempted_at=?,next_at=?,reason='' WHERE id=? AND `+notificationEligible+` AND `+notificationFailureEligible, token, now.UnixMicro(), retryAfter.UnixMicro(), id, now.UnixMicro(), MaxFetchAttempts))
	if e == ErrStaleClaim {
		return DeliveryAttempt{}, ErrNotificationSuppressed
	}
	if e != nil {
		return DeliveryAttempt{}, safeLedger(ctx, e)
	}
	n, e := scanNotification(tx.QueryRowContext(ctx, `SELECT `+notificationColumns+` FROM work_notifications WHERE id=?`, id))
	if e != nil {
		return DeliveryAttempt{}, safeLedger(ctx, e)
	}
	if e = tx.Commit(); e != nil {
		return DeliveryAttempt{}, safeLedger(ctx, e)
	}
	return DeliveryAttempt{Notification: n, Token: token}, nil
}
func validDeliveryOutcome(o DeliveryOutcome, now time.Time) bool {
	switch o.State {
	case DeliverySent:
		return o.Reason == DeliveryReasonSent
	case DeliveryAmbiguous:
		return (o.Reason == DeliveryReasonTimeout || o.Reason == DeliveryReasonUnknown) && o.NextAt.After(now)
	case DeliveryFailed:
		switch o.Reason {
		case DeliveryReasonUnavailable, DeliveryReasonRateLimited, DeliveryReasonDenied, DeliveryReasonRejected:
			return o.NextAt.After(now)
		}
	}
	return false
}

// RecordOutcome never stores an error string. A superseded reaction attempt
// cannot overwrite a newer outcome; text has no automatic recovery/resend API.
func (s *Store) RecordOutcome(ctx context.Context, a DeliveryAttempt, o DeliveryOutcome, now time.Time) error {
	if !validWorkTime(now) || a.Token == "" || !validDeliveryOutcome(o, now) {
		return ErrWorkInvalid
	}
	next := now
	if o.State != DeliverySent {
		next = o.NextAt
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return safeLedger(ctx, e)
	}
	defer tx.Rollback()
	if r := o.SentReference; r != nil {
		if o.State != DeliverySent {
			return ErrWorkInvalid
		}
		n, e := scanNotification(tx.QueryRowContext(ctx, `SELECT `+notificationColumns+` FROM work_notifications WHERE id=? AND state='attempted' AND token=?`, a.Notification.ID, a.Token))
		if e != nil {
			return lookupError(ctx, e, ErrStaleClaim)
		}
		if n.Intent.Kind != TextNotification || n.Intent.CaptureFailure != "" || r.ChatID != n.Intent.ChatID || r.SourceID != n.Intent.SourceID || r.Kind != SummaryReference || n.Intent.ResultAttemptID == nil {
			return ErrWorkInvalid
		}
		if e = recordSentReference(ctx, tx, *r); e != nil {
			return e
		}
	}
	if e = changed(tx.ExecContext(ctx, `UPDATE work_notifications SET state=?,reason=?,next_at=? WHERE id=? AND state='attempted' AND token=? AND attempted_at<=?`, o.State, o.Reason, next.UnixMicro(), a.Notification.ID, a.Token, now.UnixMicro())); e != nil {
		return safeLedger(ctx, e)
	}
	return safeLedger(ctx, tx.Commit())
}
