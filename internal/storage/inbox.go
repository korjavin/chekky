package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"

	"github.com/korjavin/chekky/internal/contracts"
)

const MaxFetchAttempts = 3

// ErrTelegramIntentConflict is a safe input rejection, not a disk/DB failure.
// It deliberately contains no conflicting attachment metadata.
var ErrTelegramIntentConflict = errors.New("Telegram attachment conflicts with existing intent")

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
// getUpdates can confirm the offset. Metadata is captured for NEW sources only;
// nil metadata explicitly captures unknown. Historical rows are never backfilled.
// A nil source advances past ignored input
// without retaining that input. The caller must check chat ID AND chat type.
// expectedOffset detects accidental concurrent pollers in this process; the
// runtime's local lock and Telegram 409 are the cross-process guards.
func (s *Store) AcceptTelegram(ctx context.Context, expectedOffset, nextOffset int64, source *contracts.Source, chatType string, size *int64, metadata *contracts.SourceMetadata) error {
	return s.acceptTelegram(ctx, expectedOffset, nextOffset, source, chatType, size, metadata, nil)
}

// SourceEligibility opts an authorized actual-human photo/PDF into the durable
// next-message slot. Metadata supplies the actual sender; sender_chat is never
// eligible. Ambiguous marks a known multi-source submission. Album members are
// also detected automatically from their immutable media_group_id.
type SourceEligibility struct{ Ambiguous bool }

func (s *Store) AcceptTelegramWithEligibility(ctx context.Context, expectedOffset, nextOffset int64, source *contracts.Source, chatType string, size *int64, metadata *contracts.SourceMetadata, eligibility SourceEligibility) error {
	return s.acceptTelegram(ctx, expectedOffset, nextOffset, source, chatType, size, metadata, &eligibility)
}

func (s *Store) acceptTelegram(ctx context.Context, expectedOffset, nextOffset int64, source *contracts.Source, chatType string, size *int64, metadata *contracts.SourceMetadata, eligibility *SourceEligibility) error {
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
		m := contracts.CaptureSourceMetadata(nil, nil, nil)
		if metadata != nil {
			m = *metadata
		}
		if (chatType != "group" && chatType != "supergroup") || source.Key.ChatID >= 0 {
			return fmt.Errorf("inbox requires group intent")
		}
		var id int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM sources WHERE chat_id = ? AND message_id = ? AND attachment_index = ?`, source.Key.ChatID, source.Key.MessageID, source.Key.AttachmentIndex).Scan(&id)
		if err == sql.ErrNoRows {
			pending := *source
			pending.Status, pending.SHA256, pending.BlobPath, pending.ByteSize = "pending", nil, nil, nil
			id, err = insertSource(ctx, tx, pending)
			if err == nil {
				err = insertSourceMetadata(ctx, tx, id, m)
			}
		} else if err == nil {
			var existing contracts.Source
			existing, err = readSource(ctx, tx, id)
			if err == nil && !sameProvenance(existing, *source) {
				return ErrTelegramIntentConflict
			}
			if err == nil {
				original, metadataErr := readSourceMetadata(ctx, tx, id)
				if metadataErr != nil && metadataErr != sql.ErrNoRows {
					return metadataErr
				}
				if metadataErr == nil && !sameMetadataIdentity(original, m) {
					return ErrTelegramIntentConflict
				}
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
			return ErrTelegramIntentConflict
		}
		if err != nil {
			return err
		}
		if eligibility != nil {
			if err = registerCorrectionSource(ctx, tx, id, eligibility.Ambiguous); err != nil {
				return err
			}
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
// crash/restart cannot create an unbounded retry loop. It sets fetch_failed
// BEFORE the request as a conservative, non-captured state, also covering an
// in-flight/interrupted download or a later local capture failure. It is not a
// terminal fetch outcome until FetchAttempts reaches MaxFetchAttempts. Recovery
// may still verify a stored original and finish its captured inbox handoff.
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
