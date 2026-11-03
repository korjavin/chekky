package storage

import (
	"context"
	"database/sql"

	"github.com/korjavin/chekky/internal/contracts"
)

// SourceWorkSnapshot is a consistent database view, not an album generation or
// send authorization. .7 maps IDs/results to output DTOs and rechecks scope.
type SourceWorkSnapshot struct {
	Source                contracts.Source
	Jobs                  []Job
	LatestResultAttemptID *int64
	LatestResultStatus    string
	UsefulResultAttemptID *int64
}
type AlbumSnapshot struct {
	ChatID       int64
	MediaGroupID string
	Members      []SourceWorkSnapshot
}

func sourceWork(ctx context.Context, tx *sql.Tx, id int64) (SourceWorkSnapshot, error) {
	var out SourceWorkSnapshot
	source, e := readSource(ctx, tx, id)
	if e != nil {
		return out, lookupError(ctx, e, ErrWorkNotFound)
	}
	out.Source = source
	rows, e := tx.QueryContext(ctx, `SELECT `+jobColumns+` FROM work_jobs WHERE source_id=? ORDER BY id`, id)
	if e != nil {
		return out, safeLedger(ctx, e)
	}
	for rows.Next() {
		j, e := scanJob(rows)
		if e != nil {
			rows.Close()
			return out, safeLedger(ctx, e)
		}
		out.Jobs = append(out.Jobs, j)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return out, safeLedger(ctx, e)
	}
	e = tx.QueryRowContext(ctx, `SELECT attempt_id,status FROM receipt_results WHERE source_id=? ORDER BY attempt_id DESC LIMIT 1`, id).Scan(&out.LatestResultAttemptID, &out.LatestResultStatus)
	if e != nil && e != sql.ErrNoRows {
		return out, safeLedger(ctx, e)
	}
	e = tx.QueryRowContext(ctx, `SELECT attempt_id FROM active_receipt_results WHERE source_id=?`, id).Scan(&out.UsefulResultAttemptID)
	if e != nil && e != sql.ErrNoRows {
		return out, safeLedger(ctx, e)
	}
	return out, nil
}
func (s *Store) SourceWork(ctx context.Context, id int64) (SourceWorkSnapshot, error) {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return SourceWorkSnapshot{}, safeLedger(ctx, e)
	}
	defer tx.Rollback()
	out, e := sourceWork(ctx, tx, id)
	if e != nil {
		return out, e
	}
	return out, safeLedger(ctx, tx.Commit())
}

// KnownAlbum returns ONLY currently persisted members, including pending saves.
// It does not assert completeness, wait for late members or merge receipts.
func (s *Store) KnownAlbum(ctx context.Context, chatID int64, mediaGroupID string) (AlbumSnapshot, error) {
	out := AlbumSnapshot{ChatID: chatID, MediaGroupID: mediaGroupID}
	if chatID >= 0 || mediaGroupID == "" {
		return out, ErrWorkInvalid
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return out, safeLedger(ctx, e)
	}
	defer tx.Rollback()
	rows, e := tx.QueryContext(ctx, `SELECT id FROM sources WHERE chat_id=? AND media_group_id=? ORDER BY message_id,attachment_index,id`, chatID, mediaGroupID)
	if e != nil {
		return out, safeLedger(ctx, e)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if e = rows.Scan(&id); e != nil {
			rows.Close()
			return out, safeLedger(ctx, e)
		}
		ids = append(ids, id)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return out, safeLedger(ctx, e)
	}
	for _, id := range ids {
		member, e := sourceWork(ctx, tx, id)
		if e != nil {
			return out, e
		}
		out.Members = append(out.Members, member)
	}
	return out, safeLedger(ctx, tx.Commit())
}
