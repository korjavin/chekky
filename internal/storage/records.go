package storage

import (
	"context"
	"database/sql"
	"fmt"
	"time"
	_ "time/tzdata"

	"github.com/korjavin/chekky/internal/contracts"
)

// RecordSource records metadata only and does no blob I/O. Ingestion must use
// BlobStore.Capture, which creates pending metadata and transitions to stored
// only after durable publication. Do not insert stored metadata directly here.
// A duplicate occurrence returns an error rather than overwriting provenance.
func (s *Store) RecordSource(ctx context.Context, source contracts.Source) (int64, error) {
	return insertSource(ctx, s.db, source)
}

type sourceInserter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertSource(ctx context.Context, db sourceInserter, source contracts.Source) (int64, error) {
	if source.ReceivedAt.IsZero() {
		return 0, fmt.Errorf("source requires received time")
	}
	res, err := db.ExecContext(ctx, `INSERT INTO sources
		(chat_id, message_id, attachment_index, update_id, media_group_id, file_id, file_unique_id, kind, mime_type, received_at, status, sha256, blob_path, byte_size)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		source.Key.ChatID, source.Key.MessageID, source.Key.AttachmentIndex, source.UpdateID,
		source.MediaGroupID, source.FileID, source.FileUniqueID, source.Kind, source.MIMEType,
		source.ReceivedAt.UTC().UnixMicro(), source.Status, source.SHA256, source.BlobPath, source.ByteSize)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) Source(ctx context.Context, id int64) (contracts.Source, error) {
	return readSource(ctx, s.db, id)
}

type sourceReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readSource(ctx context.Context, db sourceReader, id int64) (contracts.Source, error) {
	var source contracts.Source
	var received int64
	err := db.QueryRowContext(ctx, `SELECT id, chat_id, message_id, attachment_index, update_id, media_group_id, file_id, file_unique_id, kind, mime_type, received_at, status, sha256, blob_path, byte_size FROM sources WHERE id = ?`, id).
		Scan(&source.ID, &source.Key.ChatID, &source.Key.MessageID, &source.Key.AttachmentIndex, &source.UpdateID,
			&source.MediaGroupID, &source.FileID, &source.FileUniqueID, &source.Kind, &source.MIMEType,
			&received, &source.Status, &source.SHA256, &source.BlobPath, &source.ByteSize)
	if err != nil {
		return contracts.Source{}, err
	}
	source.ReceivedAt = time.UnixMicro(received).UTC()
	return source, nil
}

// SourceByKey looks up an occurrence without conflating equal blobs or file IDs.
func (s *Store) SourceByKey(ctx context.Context, key contracts.SourceKey) (contracts.Source, error) {
	var id int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM sources WHERE chat_id = ? AND message_id = ? AND attachment_index = ?`, key.ChatID, key.MessageID, key.AttachmentIndex).Scan(&id); err != nil {
		return contracts.Source{}, err
	}
	return s.Source(ctx, id)
}

// Sources enumerates immutable provenance and capture state for local recovery.
func (s *Store) Sources(ctx context.Context) ([]contracts.Source, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM sources ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close() // release the single connection before reading the records
	if err != nil {
		return nil, err
	}
	var sources []contracts.Source
	for _, id := range ids {
		source, err := s.Source(ctx, id)
		if err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	return sources, nil
}

// Only BlobStore calls this after verifying and syncing the published bytes.
// The stored-source trigger remains the final guard against replacement.
func (s *Store) storeSourceBlob(ctx context.Context, id int64, blob blobReceipt) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sources SET status = 'stored', sha256 = ?, blob_path = ?, byte_size = ? WHERE id = ? AND status IN ('pending', 'save_failed')`, blob.SHA256, blobPath(blob.SHA256), blob.Size, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return fmt.Errorf("source is absent or already stored")
	}
	return err
}

func (s *Store) failSourceCapture(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sources SET status = 'save_failed' WHERE id = ? AND status = 'pending'`, id)
	return err
}

// RecordAttempt appends raw execution history. ReferenceDate is computed from
// immutable source receive time, persisted on the first attempt and reused on
// every later call. A supplied conflicting date is rejected. No result activation
// or deduplication is implemented here; .6/.8 own those protocols and migrations.
func (s *Store) RecordAttempt(ctx context.Context, attempt contracts.Attempt) (int64, error) {
	if attempt.CreatedAt.IsZero() {
		return 0, fmt.Errorf("attempt requires creation time")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var received int64
	if err := tx.QueryRowContext(ctx, `SELECT received_at FROM sources WHERE id = ?`, attempt.SourceID).Scan(&received); err != nil {
		return 0, err
	}
	var reference string
	err = tx.QueryRowContext(ctx, `SELECT reference_date FROM attempts WHERE source_id = ? ORDER BY id LIMIT 1`, attempt.SourceID).Scan(&reference)
	if err == sql.ErrNoRows {
		berlin, err := time.LoadLocation("Europe/Berlin")
		if err != nil {
			return 0, err
		}
		reference = time.UnixMicro(received).In(berlin).Format("2006-01-02")
	} else if err != nil {
		return 0, err
	}
	if attempt.ReferenceDate != "" && attempt.ReferenceDate != reference {
		return 0, fmt.Errorf("attempt reference date differs from original receive date")
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO attempts (source_id, model, prompt_version, reference_date, created_at, status, raw_response) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		attempt.SourceID, attempt.Model, attempt.PromptVersion, reference, attempt.CreatedAt.UTC().UnixMicro(), attempt.Status, attempt.RawResponse)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

func (s *Store) Attempt(ctx context.Context, id int64) (contracts.Attempt, error) {
	var attempt contracts.Attempt
	var created int64
	var rawIsNull bool
	err := s.db.QueryRowContext(ctx, `SELECT id, source_id, model, prompt_version, reference_date, created_at, status, raw_response, raw_response IS NULL FROM attempts WHERE id = ?`, id).
		Scan(&attempt.ID, &attempt.SourceID, &attempt.Model, &attempt.PromptVersion, &attempt.ReferenceDate, &created, &attempt.Status, &attempt.RawResponse, &rawIsNull)
	if err != nil {
		return contracts.Attempt{}, err
	}
	// The pinned driver scans both NULL and zero-length BLOBs into nil. Preserve
	// the distinction between no provider response and a received empty response.
	if !rawIsNull && attempt.RawResponse == nil {
		attempt.RawResponse = []byte{}
	}
	attempt.CreatedAt = time.UnixMicro(created).UTC()
	return attempt, nil
}
