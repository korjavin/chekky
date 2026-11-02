package storage

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"

	"github.com/korjavin/chekky/internal/contracts"
)

const MaxFetchAttempts = 3

// InboxEntry holds only accepted attachment intent and capture outcome. It is
// not an extraction job or a notification acknowledgment.
type InboxEntry struct {
	SourceID      int64
	ChatType      string
	DeclaredSize  *int64
	Outcome       string
	FetchAttempts int
}

func (s *Store) TelegramOffset(ctx context.Context) (int64, error) {
	var offset int64
	err := s.db.QueryRowContext(ctx, `SELECT next_offset FROM telegram_cursor WHERE singleton = 1`).Scan(&offset)
	return offset, err
}

// AcceptTelegram atomically commits pending source/inbox intent BEFORE a later
// getUpdates can confirm the offset. A nil source advances past ignored input
// without retaining that input. The caller must check chat ID AND chat type.
// expectedOffset detects accidental concurrent pollers in this process; the
// runtime's local lock and Telegram 409 are the cross-process guards.
func (s *Store) AcceptTelegram(ctx context.Context, expectedOffset, nextOffset int64, source *contracts.Source, chatType string, size *int64) error {
	if nextOffset < 0 || expectedOffset < 0 {
		return fmt.Errorf("invalid Telegram offset")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var current int64
	if err := tx.QueryRowContext(ctx, `SELECT next_offset FROM telegram_cursor WHERE singleton = 1`).Scan(&current); err != nil {
		return err
	}
	if current != expectedOffset {
		return fmt.Errorf("Telegram cursor changed concurrently")
	}
	if source != nil {
		if (chatType != "group" && chatType != "supergroup") || source.Key.ChatID >= 0 {
			return fmt.Errorf("inbox requires group intent")
		}
		var id int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM sources WHERE chat_id = ? AND message_id = ? AND attachment_index = ?`, source.Key.ChatID, source.Key.MessageID, source.Key.AttachmentIndex).Scan(&id)
		if err == sql.ErrNoRows {
			pending := *source
			pending.Status, pending.SHA256, pending.BlobPath, pending.ByteSize = "pending", nil, nil, nil
			id, err = insertSource(ctx, tx, pending)
		} else if err == nil {
			var existing contracts.Source
			existing, err = readSource(ctx, tx, id)
			if err == nil && !sameProvenance(existing, *source) {
				return fmt.Errorf("inbox provenance conflict")
			}
		}
		if err != nil {
			return err
		}
		var oldType string
		var oldSize *int64
		err = tx.QueryRowContext(ctx, `SELECT chat_type, declared_size FROM telegram_inbox WHERE source_id = ?`, id).Scan(&oldType, &oldSize)
		if err == sql.ErrNoRows {
			_, err = tx.ExecContext(ctx, `INSERT INTO telegram_inbox(source_id, chat_type, declared_size) VALUES (?, ?, ?)`, id, chatType, size)
		} else if err == nil && (oldType != chatType || !reflect.DeepEqual(oldSize, size)) {
			return fmt.Errorf("inbox metadata conflict")
		}
		if err != nil {
			return err
		}
	}
	// Telegram may choose a new random update ID after a week without updates;
	// do not derive this offset from a historical max(update_id).
	if _, err := tx.ExecContext(ctx, `UPDATE telegram_cursor SET next_offset = ? WHERE singleton = 1`, nextOffset); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) TelegramInbox(ctx context.Context) ([]InboxEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT source_id, chat_type, declared_size, outcome, fetch_attempts FROM telegram_inbox ORDER BY source_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []InboxEntry
	for rows.Next() {
		var entry InboxEntry
		if err := rows.Scan(&entry.SourceID, &entry.ChatType, &entry.DeclaredSize, &entry.Outcome, &entry.FetchAttempts); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

// BeginTelegramFetch persists the bounded attempt before network activity so a
// crash/restart cannot create an unbounded retry loop.
func (s *Store) BeginTelegramFetch(ctx context.Context, sourceID int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE telegram_inbox SET fetch_attempts = fetch_attempts + 1, outcome = 'fetch_failed' WHERE source_id = ? AND outcome IN ('pending', 'fetch_failed') AND fetch_attempts < ?`, sourceID, MaxFetchAttempts)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return fmt.Errorf("inbox fetch is exhausted or terminal")
	}
	return err
}

func (s *Store) FinishTelegramCapture(ctx context.Context, sourceID int64, outcome string) error {
	if outcome != "captured" && outcome != "oversize" && outcome != "fetch_failed" {
		return fmt.Errorf("invalid capture outcome")
	}
	// 'captured' is written only after BlobStore.Capture/VerifiedSource succeeds;
	// this extra predicate prevents claiming durability from an unstored source.
	res, err := s.db.ExecContext(ctx, `UPDATE telegram_inbox SET outcome = ? WHERE source_id = ? AND (? != 'captured' OR EXISTS(SELECT 1 FROM sources WHERE id = ? AND status = 'stored'))`, outcome, sourceID, outcome, sourceID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return fmt.Errorf("inbox capture not durable")
	}
	return err
}
