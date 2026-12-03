package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

type JobKind string

const (
	ExtractionJob  JobKind = "extraction"
	ArchiveJob     JobKind = "archive"
	ArchiveVersion         = "original-v1"
)

type JobState string

const (
	JobPending JobState = "pending"
	JobRunning JobState = "running"
	JobRetry   JobState = "retry"
	JobParked  JobState = "parked"
	JobDone    JobState = "done"
)

// Reason is a closed, content-free diagnostic vocabulary. Never cast private errors.
type Reason string

const (
	ReasonTimeout            Reason = "timeout"
	ReasonUnavailable        Reason = "unavailable"
	ReasonRateLimited        Reason = "rate_limited"
	ReasonProviderFailure    Reason = "provider_failure"
	ReasonVerificationFailed Reason = "verification_failed"
	ReasonAuth               Reason = "auth"
	ReasonConfig             Reason = "config"
	ReasonScopeRevoked       Reason = "scope_revoked"
	ReasonLeaseExpired       Reason = "lease_expired"
	ReasonOperatorRecovery   Reason = "operator_recovery"
)

var (
	ErrWorkInvalid            = errors.New("work_invalid")
	ErrWorkNotFound           = errors.New("work_not_found")
	ErrStaleClaim             = errors.New("work_stale_claim")
	ErrWorkEvidence           = errors.New("work_evidence_mismatch")
	ErrWorkNonTerminal        = errors.New("work_result_requires_retry_or_park")
	ErrLedger                 = errors.New("work_ledger_failure")
	ErrNotificationConflict   = errors.New("notification_key_conflict")
	ErrNotificationSuppressed = errors.New("notification_suppressed")
)

type Job struct {
	ID, SourceID    int64
	SourceSHA256    string
	Kind            JobKind
	Version         string
	State           JobState
	Attempts        int
	NextAt          time.Time
	Reason          Reason
	ResultAttemptID *int64
	ArchiveKey      *string
	ArchiveSize     *int64
	VerifiedAt      *time.Time
}
type Claim struct {
	Job                   Job
	Token                 string
	ClaimedAt, LeaseUntil time.Time
}
type Retry struct {
	Reason Reason
	NextAt time.Time
}

// VerifiedArchive is an assertion by the trusted caller AFTER remote verification,
// never a PUT acknowledgment. Storage validates binding, not remote authenticity.
type VerifiedArchive struct {
	Verified   bool
	SourceID   int64
	SHA256     string
	Size       int64
	Key        string
	VerifiedAt time.Time
}

func workAttemptPrefix(jobID int64) string { return "work:" + strconv.FormatInt(jobID, 10) + ":" }
func validWorkToken(token string) bool {
	if len(token) != 64 {
		return false
	}
	for _, c := range token {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// ReceiptAttemptKey binds a .6 attempt to this immutable job/version, while a
// new claim gets a distinct provider attempt. Pass it to BeginReceiptAttempt.
func ReceiptAttemptKey(c Claim) (string, error) {
	if c.Job.ID < 1 || c.Job.Kind != ExtractionJob || !validWorkToken(c.Token) {
		return "", ErrWorkInvalid
	}
	return workAttemptPrefix(c.Job.ID) + c.Token, nil
}
func jobAttemptKey(jobID int64, key string) bool {
	prefix := workAttemptPrefix(jobID)
	return strings.HasPrefix(key, prefix) && validWorkToken(strings.TrimPrefix(key, prefix))
}

// JobReceiptResult locates the latest persisted result for exactly this job's
// source/hash/version after a crash before CompleteExtraction. nil means absent.
func (s *Store) JobReceiptResult(ctx context.Context, jobID int64) (*ReceiptRecord, error) {
	j, e := s.Job(ctx, jobID)
	if e != nil {
		return nil, e
	}
	if j.Kind != ExtractionJob {
		return nil, ErrWorkInvalid
	}
	var id int64
	var key string
	e = s.db.QueryRowContext(ctx, `SELECT a.id,a.attempt_key FROM receipt_attempts a JOIN receipt_results r ON r.attempt_id=a.id WHERE a.source_id=? AND a.source_sha256=? AND a.attempt_key GLOB ? ORDER BY a.id DESC LIMIT 1`, j.SourceID, j.SourceSHA256, workAttemptPrefix(j.ID)+"*").Scan(&id, &key)
	if e == sql.ErrNoRows {
		return nil, nil
	}
	if e != nil {
		return nil, safeLedger(ctx, e)
	}
	if !jobAttemptKey(j.ID, key) {
		return nil, ErrWorkEvidence
	}
	r, e := s.ReceiptResult(ctx, id)
	if e != nil {
		return nil, safeLedger(ctx, e)
	}
	return &r, nil
}

func workToken() (string, error) {
	var b [32]byte
	if _, e := rand.Read(b[:]); e != nil {
		return "", ErrLedger
	}
	return hex.EncodeToString(b[:]), nil
}
func validWorkTime(t time.Time) bool { return !t.IsZero() && t.UnixMicro() > 0 }
func safeLedger(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	// Drivers can report an interrupt rather than wrapping the context error.
	if e := ctx.Err(); e != nil {
		return e
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if err == ErrStaleClaim {
		return ErrStaleClaim
	}
	return ErrLedger
}
func lookupError(ctx context.Context, err, missing error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return missing
	}
	return safeLedger(ctx, err)
}
func changed(res sql.Result, err error) error {
	if err != nil {
		return err // caller sanitizes this at the context-aware API boundary
	}
	n, e := res.RowsAffected()
	if e != nil {
		return e
	}
	if n != 1 {
		return ErrStaleClaim
	}
	return nil
}

func ensureWork(ctx context.Context, tx *sql.Tx, sourceID int64, version string) error {
	var hash string
	if e := tx.QueryRowContext(ctx, `SELECT sha256 FROM sources WHERE id=? AND status='stored'`, sourceID).Scan(&hash); e != nil {
		return lookupError(ctx, e, ErrWorkInvalid)
	}
	for _, k := range []JobKind{ExtractionJob, ArchiveJob} {
		v := version
		if k == ArchiveJob {
			v = ArchiveVersion
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO work_jobs(source_id,source_sha256,kind,version) SELECT ?,?,?,? WHERE NOT EXISTS(SELECT 1 FROM work_jobs WHERE source_id=? AND source_sha256=? AND kind=? AND version=?)`, sourceID, hash, k, v, sourceID, hash, k, v); e != nil {
			return safeLedger(ctx, e)
		}
	}
	return nil
}
func (s *Store) EnsureSourceWork(ctx context.Context, sourceID int64, extractionVersion string) error {
	if !attemptKeyPattern.MatchString(extractionVersion) {
		return ErrWorkInvalid
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return safeLedger(ctx, e)
	}
	defer tx.Rollback()
	if e = ensureWork(ctx, tx, sourceID, extractionVersion); e != nil {
		return e
	}
	return safeLedger(ctx, tx.Commit())
}

// ReconcileSavedSources repairs the source-commit/enqueue gap, including old
// metadata-unknown sources. It never rewrites a source or receipt journal.
func (s *Store) ReconcileSavedSources(ctx context.Context, extractionVersion string) error {
	if !attemptKeyPattern.MatchString(extractionVersion) {
		return ErrWorkInvalid
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return safeLedger(ctx, e)
	}
	defer tx.Rollback()
	rows, e := tx.QueryContext(ctx, `SELECT id FROM sources WHERE status='stored' ORDER BY id`)
	if e != nil {
		return safeLedger(ctx, e)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if e = rows.Scan(&id); e != nil {
			rows.Close()
			return safeLedger(ctx, e)
		}
		ids = append(ids, id)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return safeLedger(ctx, e)
	}
	for _, id := range ids {
		if e = ensureWork(ctx, tx, id, extractionVersion); e != nil {
			return e
		}
	}
	return safeLedger(ctx, tx.Commit())
}

const jobColumns = `id,source_id,source_sha256,kind,version,state,attempts,next_at,reason,result_attempt_id,archive_key,archive_size,verified_at`

func scanJob(row receiptScanner) (Job, error) {
	var j Job
	var next int64
	var verified *int64
	e := row.Scan(&j.ID, &j.SourceID, &j.SourceSHA256, &j.Kind, &j.Version, &j.State, &j.Attempts, &next, &j.Reason, &j.ResultAttemptID, &j.ArchiveKey, &j.ArchiveSize, &verified)
	j.NextAt = time.UnixMicro(next).UTC()
	if verified != nil {
		t := time.UnixMicro(*verified).UTC()
		j.VerifiedAt = &t
	}
	return j, e
}
func (s *Store) Job(ctx context.Context, id int64) (Job, error) {
	j, e := scanJob(s.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM work_jobs WHERE id=?`, id))
	return j, lookupError(ctx, e, ErrWorkNotFound)
}

// ClaimDue returns nil when no eligible work exists. One immediate SQLite
// transaction selects and claims one job, across independent Store connections.
func (s *Store) ClaimDue(ctx context.Context, now, leaseUntil time.Time, kinds []JobKind) (*Claim, error) {
	if !validWorkTime(now) || !leaseUntil.After(now) || len(kinds) == 0 || len(kinds) > 2 {
		return nil, ErrWorkInvalid
	}
	args := []any{now.UnixMicro()}
	marks := make([]string, len(kinds))
	for i, k := range kinds {
		if k != ExtractionJob && k != ArchiveJob {
			return nil, ErrWorkInvalid
		}
		args = append(args, k)
		marks[i] = "?"
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return nil, safeLedger(ctx, e)
	}
	defer tx.Rollback()
	j, e := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM work_jobs WHERE state IN ('pending','retry') AND next_at<=? AND kind IN (`+strings.Join(marks, ",")+`) ORDER BY next_at,id LIMIT 1`, args...))
	if e == sql.ErrNoRows {
		return nil, nil
	}
	if e != nil {
		return nil, safeLedger(ctx, e)
	}
	token, e := workToken()
	if e != nil {
		return nil, e
	}
	if e = changed(tx.ExecContext(ctx, `UPDATE work_jobs SET state='running',attempts=attempts+1,token=?,claimed_at=?,lease_until=? WHERE id=? AND state IN ('pending','retry')`, token, now.UnixMicro(), leaseUntil.UnixMicro(), j.ID)); e != nil {
		return nil, safeLedger(ctx, e)
	}
	if e = tx.Commit(); e != nil {
		return nil, safeLedger(ctx, e)
	}
	j.State = JobRunning
	j.Attempts++
	return &Claim{Job: j, Token: token, ClaimedAt: now.UTC(), LeaseUntil: leaseUntil.UTC()}, nil
}
func liveJob(ctx context.Context, tx *sql.Tx, c Claim, now time.Time) (Job, error) {
	if !validWorkTime(now) || c.Token == "" {
		return Job{}, ErrWorkInvalid
	}
	j, e := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM work_jobs WHERE id=? AND state='running' AND token=? AND claimed_at<=? AND lease_until>?`, c.Job.ID, c.Token, now.UnixMicro(), now.UnixMicro()))
	if e == sql.ErrNoRows {
		return Job{}, ErrStaleClaim
	}
	if e != nil {
		return Job{}, safeLedger(ctx, e)
	}
	return j, nil
}
func (s *Store) CompleteExtraction(ctx context.Context, c Claim, attemptID int64, now time.Time) error {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return safeLedger(ctx, e)
	}
	defer tx.Rollback()
	j, e := liveJob(ctx, tx, c, now)
	if e != nil {
		return e
	}
	if j.Kind != ExtractionJob {
		return ErrWorkInvalid
	}
	var status, hash, key string
	var source int64
	e = tx.QueryRowContext(ctx, `SELECT r.status,a.source_id,a.source_sha256,a.attempt_key FROM receipt_results r JOIN receipt_attempts a ON a.id=r.attempt_id WHERE r.attempt_id=?`, attemptID).Scan(&status, &source, &hash, &key)
	if e != nil {
		return lookupError(ctx, e, ErrWorkEvidence)
	}
	if source != j.SourceID || hash != j.SourceSHA256 || !jobAttemptKey(j.ID, key) {
		return ErrWorkEvidence
	}
	if status != "useful" && status != "empty" && status != "unsupported" {
		return ErrWorkNonTerminal
	}
	if e = changed(tx.ExecContext(ctx, `UPDATE work_jobs SET state='done',result_attempt_id=?,token=NULL,claimed_at=NULL,lease_until=NULL,reason='' WHERE id=?`, attemptID, j.ID)); e != nil {
		return safeLedger(ctx, e)
	}
	return safeLedger(ctx, tx.Commit())
}
func validArchiveKey(key string) bool {
	return len(key) > 0 && len(key) <= 1024 && !strings.HasPrefix(key, "/") && !strings.Contains(key, "..") && !strings.ContainsAny(key, "\x00\r\n\\:?")
}

// PrepareArchive binds the deterministic private object key before network I/O.
// It remains immutable through retries and operator recovery.
func (s *Store) PrepareArchive(ctx context.Context, c Claim, key string, now time.Time) error {
	if !validArchiveKey(key) {
		return ErrWorkInvalid
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return safeLedger(ctx, e)
	}
	defer tx.Rollback()
	j, e := liveJob(ctx, tx, c, now)
	if e != nil {
		return e
	}
	if j.Kind != ArchiveJob {
		return ErrWorkInvalid
	}
	if j.ArchiveKey != nil {
		if *j.ArchiveKey != key {
			return ErrWorkEvidence
		}
		return nil
	}
	if e = changed(tx.ExecContext(ctx, `UPDATE work_jobs SET archive_key=? WHERE id=?`, key, j.ID)); e != nil {
		return safeLedger(ctx, e)
	}
	return safeLedger(ctx, tx.Commit())
}
func (s *Store) CompleteArchive(ctx context.Context, c Claim, v VerifiedArchive, now time.Time) error {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return safeLedger(ctx, e)
	}
	defer tx.Rollback()
	j, e := liveJob(ctx, tx, c, now)
	if e != nil {
		return e
	}
	var size, claimed int64
	e = tx.QueryRowContext(ctx, `SELECT s.byte_size,w.claimed_at FROM sources s JOIN work_jobs w ON w.source_id=s.id WHERE w.id=?`, j.ID).Scan(&size, &claimed)
	if e != nil {
		return lookupError(ctx, e, ErrWorkEvidence)
	}
	if j.Kind != ArchiveJob || !v.Verified || v.SourceID != j.SourceID || v.SHA256 != j.SourceSHA256 || v.Size != size || j.ArchiveKey == nil || v.Key != *j.ArchiveKey || !validWorkTime(v.VerifiedAt) || v.VerifiedAt.UnixMicro() < claimed || v.VerifiedAt.After(now) {
		return ErrWorkEvidence
	}
	if e = changed(tx.ExecContext(ctx, `UPDATE work_jobs SET state='done',archive_size=?,verified_at=?,token=NULL,claimed_at=NULL,lease_until=NULL,reason='' WHERE id=?`, v.Size, v.VerifiedAt.UnixMicro(), j.ID)); e != nil {
		return safeLedger(ctx, e)
	}
	return safeLedger(ctx, tx.Commit())
}
func retryReason(r Reason) bool {
	switch r {
	case ReasonTimeout, ReasonUnavailable, ReasonRateLimited, ReasonProviderFailure, ReasonVerificationFailed:
		return true
	}
	return false
}
func parkReason(r Reason) bool {
	return retryReason(r) || r == ReasonAuth || r == ReasonConfig || r == ReasonScopeRevoked
}
func (s *Store) transitionJob(ctx context.Context, c Claim, state JobState, r Reason, next, now time.Time) error {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return safeLedger(ctx, e)
	}
	defer tx.Rollback()
	j, e := liveJob(ctx, tx, c, now)
	if e != nil {
		return e
	}
	if e = changed(tx.ExecContext(ctx, `UPDATE work_jobs SET state=?,reason=?,next_at=?,token=NULL,claimed_at=NULL,lease_until=NULL WHERE id=?`, state, r, next.UnixMicro(), j.ID)); e != nil {
		return safeLedger(ctx, e)
	}
	return safeLedger(ctx, tx.Commit())
}
func (s *Store) RetryJob(ctx context.Context, c Claim, r Retry, now time.Time) error {
	if !retryReason(r.Reason) || !validWorkTime(r.NextAt) || !r.NextAt.After(now) {
		return ErrWorkInvalid
	}
	return s.transitionJob(ctx, c, JobRetry, r.Reason, r.NextAt, now)
}
func (s *Store) ParkJob(ctx context.Context, c Claim, reason Reason, now time.Time) error {
	if !parkReason(reason) {
		return ErrWorkInvalid
	}
	return s.transitionJob(ctx, c, JobParked, reason, now, now)
}
func (s *Store) RecoverJob(ctx context.Context, id int64, now time.Time) error {
	if !validWorkTime(now) {
		return ErrWorkInvalid
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return safeLedger(ctx, e)
	}
	defer tx.Rollback()
	var state JobState
	if e = tx.QueryRowContext(ctx, `SELECT state FROM work_jobs WHERE id=?`, id).Scan(&state); e != nil {
		return lookupError(ctx, e, ErrWorkNotFound)
	}
	if state != JobParked {
		return ErrWorkInvalid
	}
	if e = changed(tx.ExecContext(ctx, `UPDATE work_jobs SET state='retry',reason='operator_recovery',next_at=? WHERE id=? AND state='parked'`, now.UnixMicro(), id)); e != nil {
		return safeLedger(ctx, e)
	}
	return safeLedger(ctx, tx.Commit())
}

// CredentialParkedExtractions lists extraction jobs parked for auth or config,
// the only parks a stack-environment repair can clear. Archive parks are excluded.
func (s *Store) CredentialParkedExtractions(ctx context.Context) ([]Job, error) {
	rows, e := s.db.QueryContext(ctx, `SELECT `+jobColumns+` FROM work_jobs WHERE state='parked' AND kind='extraction' AND reason IN ('auth','config') ORDER BY id`)
	if e != nil {
		return nil, safeLedger(ctx, e)
	}
	defer rows.Close()
	var jobs []Job
	for rows.Next() {
		j, e := scanJob(rows)
		if e != nil {
			return nil, safeLedger(ctx, e)
		}
		jobs = append(jobs, j)
	}
	return jobs, safeLedger(ctx, rows.Err())
}
func (s *Store) ReclaimExpired(ctx context.Context, now time.Time) (int64, error) {
	if !validWorkTime(now) {
		return 0, ErrWorkInvalid
	}
	// An explicit extraction recovery survives an orphaned start, but a result
	// for this exact claim consumes the override even if its job transition was
	// interrupted. Inspect the old token before clearing it in this same UPDATE.
	r, e := s.db.ExecContext(ctx, `UPDATE work_jobs SET state='retry',reason=CASE WHEN reason='operator_recovery' AND kind='extraction' AND NOT EXISTS (
		SELECT 1 FROM receipt_attempts a JOIN receipt_results r ON r.attempt_id=a.id
		WHERE a.source_id=work_jobs.source_id AND a.source_sha256=work_jobs.source_sha256
		AND a.attempt_key='work:' || work_jobs.id || ':' || work_jobs.token
	) THEN 'operator_recovery' ELSE 'lease_expired' END,next_at=?,token=NULL,claimed_at=NULL,lease_until=NULL WHERE state='running' AND lease_until<=?`, now.UnixMicro(), now.UnixMicro())
	if e != nil {
		return 0, safeLedger(ctx, e)
	}
	n, e := r.RowsAffected()
	return n, safeLedger(ctx, e)
}
