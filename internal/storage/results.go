package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/korjavin/chekky/internal/extraction"
	"github.com/korjavin/chekky/internal/extraction/haiku"
)

type ReceiptAttempt struct {
	ID            int64
	SourceID      int64
	AttemptKey    string
	SourceSHA256  string
	ReferenceDate string
	CreatedAt     time.Time
}

// ReceiptRecord includes private evidence; never log or send it to Telegram.
type ReceiptRecord struct {
	Attempt           ReceiptAttempt
	Result            haiku.ReceiptResult
	Summary           extraction.ReceiptSummary
	RawResponseSHA256 *string
	RawRequestSHA256  *string
	ResultSHA256      string
}

var attemptKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// BeginReceiptAttempt is idempotent for (source, key). Reserve BEFORE inference:
// the sequence orders retries even if old calls finish late. Pending journal
// entries survive restart; use a new key for a genuinely new provider attempt.
func (s *Store) BeginReceiptAttempt(ctx context.Context, sourceID int64, key string) (ReceiptAttempt, error) {
	if !attemptKeyPattern.MatchString(key) {
		return ReceiptAttempt{}, errors.New("invalid_receipt_attempt_key")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ReceiptAttempt{}, err
	}
	defer tx.Rollback()
	source, err := readSource(ctx, tx, sourceID)
	if err != nil {
		return ReceiptAttempt{}, err
	}
	if source.Status != "stored" || source.SHA256 == nil {
		return ReceiptAttempt{}, errors.New("receipt_requires_stored_source")
	}
	reference, err := extraction.ReferenceDate(source.ReceivedAt)
	if err != nil {
		return ReceiptAttempt{}, err
	}
	// Reject inherited bad reference dates rather than silently migrating old
	// evidence or altering released foundation migrations.
	var conflicting int
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM attempts WHERE source_id = ? AND reference_date != ?`, sourceID, reference).Scan(&conflicting)
	if err != nil {
		return ReceiptAttempt{}, err
	}
	if conflicting != 0 {
		return ReceiptAttempt{}, errors.New("legacy_reference_date_conflict")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO receipt_attempts(source_id, attempt_key, source_sha256, reference_date, created_at) VALUES(?, ?, ?, ?, ?) ON CONFLICT(source_id, attempt_key) DO NOTHING`, sourceID, key, *source.SHA256, reference, time.Now().UTC().UnixMicro())
	if err != nil {
		return ReceiptAttempt{}, err
	}
	a, err := scanReceiptAttempt(tx.QueryRowContext(ctx, `SELECT id, source_id, attempt_key, source_sha256, reference_date, created_at FROM receipt_attempts WHERE source_id = ? AND attempt_key = ?`, sourceID, key))
	if err != nil {
		return ReceiptAttempt{}, err
	}
	if err = tx.Commit(); err != nil {
		return ReceiptAttempt{}, err
	}
	return a, nil
}

type receiptScanner interface{ Scan(...any) error }

func scanReceiptAttempt(row receiptScanner) (ReceiptAttempt, error) {
	var a ReceiptAttempt
	var micros int64
	err := row.Scan(&a.ID, &a.SourceID, &a.AttemptKey, &a.SourceSHA256, &a.ReferenceDate, &micros)
	a.CreatedAt = time.UnixMicro(micros).UTC()
	return a, err
}

func hashReceipt(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
func nullableHash(b []byte) *string {
	if b == nil {
		return nil
	}
	h := hashReceipt(b)
	return &h
}

// FinishReceiptAttempt atomically appends evidence and advances last useful.
// Empty/error/unsupported results never erase useful data. Repeating exactly
// the same completion is idempotent; different evidence for one start conflicts.
// The validated adapter value is required: edited/untyped predictions fail closed.
func (s *Store) FinishReceiptAttempt(ctx context.Context, attemptID int64, result haiku.ReceiptResult) (ReceiptRecord, error) {
	if err := result.ValidateWrite(); err != nil {
		return ReceiptRecord{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ReceiptRecord{}, err
	}
	defer tx.Rollback()
	a, err := scanReceiptAttempt(tx.QueryRowContext(ctx, `SELECT id, source_id, attempt_key, source_sha256, reference_date, created_at FROM receipt_attempts WHERE id = ?`, attemptID))
	if err != nil {
		return ReceiptRecord{}, err
	}
	p := result.Provenance
	if p.SourceSHA256 != a.SourceSHA256 || p.ReferenceDate != a.ReferenceDate {
		return ReceiptRecord{}, errors.New("receipt_attempt_provenance_mismatch")
	}
	if p.StartedAt.Before(a.CreatedAt) || p.FinishedAt.Before(p.StartedAt) {
		return ReceiptRecord{}, errors.New("receipt_result_predates_attempt")
	}
	switch {
	case p.SchemaVersion == haiku.ReceiptSchemaVersion && p.PromptVersion == haiku.ReceiptPromptVersion:
		if p.Document != nil || result.PDFRejection != nil || p.PreprocessorVersion != extraction.OriginalPreprocessorVersion || len(p.Images) != 1 || p.Images[0].SHA256 != a.SourceSHA256 {
			return ReceiptRecord{}, errors.New("receipt_original_bytes_mismatch")
		}
	case p.SchemaVersion == haiku.PDFReceiptSchemaVersion && p.PromptVersion == haiku.PDFReceiptPromptVersion:
		source, e := readSource(ctx, tx, a.SourceID)
		if e != nil {
			return ReceiptRecord{}, e
		}
		if source.Status != "stored" || source.SHA256 == nil || *source.SHA256 != a.SourceSHA256 || source.ByteSize == nil || p.Document == nil || p.Document.SHA256 != a.SourceSHA256 || p.Document.ByteSize != *source.ByteSize || p.PreprocessorVersion != extraction.PDFOriginalInputVersion || len(p.Images) != 0 || p.Coverage != (haiku.Coverage{}) {
			return ReceiptRecord{}, errors.New("receipt_original_bytes_mismatch")
		}
	default:
		return ReceiptRecord{}, errors.New("receipt_attempt_provenance_mismatch")
	}
	b, err := json.Marshal(result)
	if err != nil {
		return ReceiptRecord{}, errors.New("receipt_encode")
	}
	h := hashReceipt(b)
	var oldHash string
	err = tx.QueryRowContext(ctx, `SELECT result_sha256 FROM receipt_results WHERE attempt_id = ?`, a.ID).Scan(&oldHash)
	if err == nil {
		if oldHash != h {
			return ReceiptRecord{}, errors.New("receipt_attempt_already_finished")
		}
	} else if err == sql.ErrNoRows {
		var messageID *string
		if p.MessageID != "" {
			messageID = &p.MessageID
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO receipt_results(attempt_id, source_id, status, useful, merchant, receipt_date, total, currency, accepted_items, quarantined_items, raw_response, raw_response_sha256, raw_request_sha256, provider_message_id, result_json, result_sha256) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			a.ID, a.SourceID, result.Status, result.Useful(), result.Headers.Merchant, result.Headers.Date, result.Headers.Total, result.Headers.Currency, len(result.Rows), len(result.Rejected), result.RawResponse, nullableHash(result.RawResponse), nullableHash(result.RawRequest), messageID, b, h)
		if err != nil {
			return ReceiptRecord{}, err
		}
		if result.Useful() {
			_, err = tx.ExecContext(ctx, `INSERT INTO active_receipt_results(source_id, attempt_id) VALUES(?, ?) ON CONFLICT(source_id) DO UPDATE SET attempt_id = excluded.attempt_id WHERE excluded.attempt_id > active_receipt_results.attempt_id`, a.SourceID, a.ID)
			if err != nil {
				return ReceiptRecord{}, err
			}
		}
	} else {
		return ReceiptRecord{}, err
	}
	if err = tx.Commit(); err != nil {
		return ReceiptRecord{}, err
	}
	return ReceiptRecord{Attempt: a, Result: result, Summary: extraction.SummarizeReceipt(result), RawResponseSHA256: nullableHash(result.RawResponse), RawRequestSHA256: nullableHash(result.RawRequest), ResultSHA256: h}, nil
}

func (s *Store) ReceiptResult(ctx context.Context, attemptID int64) (ReceiptRecord, error) {
	var r ReceiptRecord
	var micros int64
	var b []byte
	err := s.db.QueryRowContext(ctx, `SELECT a.id, a.source_id, a.attempt_key, a.source_sha256, a.reference_date, a.created_at, r.result_json, r.raw_response_sha256, r.raw_request_sha256, r.result_sha256 FROM receipt_attempts a JOIN receipt_results r ON r.attempt_id = a.id WHERE a.id = ?`, attemptID).
		Scan(&r.Attempt.ID, &r.Attempt.SourceID, &r.Attempt.AttemptKey, &r.Attempt.SourceSHA256, &r.Attempt.ReferenceDate, &micros, &b, &r.RawResponseSHA256, &r.RawRequestSHA256, &r.ResultSHA256)
	if err != nil {
		return ReceiptRecord{}, err
	}
	if hashReceipt(b) != r.ResultSHA256 || json.Unmarshal(b, &r.Result) != nil {
		return ReceiptRecord{}, errors.New("receipt_evidence_corrupt")
	}
	r.Attempt.CreatedAt = time.UnixMicro(micros).UTC()
	r.Summary = extraction.SummarizeReceipt(r.Result)
	return r, nil
}

func (s *Store) ActiveReceiptResult(ctx context.Context, sourceID int64) (ReceiptRecord, error) {
	var id int64
	if err := s.db.QueryRowContext(ctx, `SELECT attempt_id FROM active_receipt_results WHERE source_id = ?`, sourceID).Scan(&id); err != nil {
		return ReceiptRecord{}, err
	}
	return s.ReceiptResult(ctx, id)
}

// PendingReceiptAttempts returns starts without results, including orphaned
// starts left by a crash. Recovery/retry scheduling belongs to the worker.
func (s *Store) PendingReceiptAttempts(ctx context.Context) ([]ReceiptAttempt, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.id, a.source_id, a.attempt_key, a.source_sha256, a.reference_date, a.created_at FROM receipt_attempts a LEFT JOIN receipt_results r ON r.attempt_id = a.id WHERE r.attempt_id IS NULL ORDER BY a.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pending []ReceiptAttempt
	for rows.Next() {
		a, err := scanReceiptAttempt(rows)
		if err != nil {
			return nil, err
		}
		pending = append(pending, a)
	}
	return pending, rows.Err()
}
