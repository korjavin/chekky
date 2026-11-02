// Package storage owns SQLite, migrations and the shared durable schema.
package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

type Store struct{ db *sql.DB }

// Open configures EVERY new connection through driver DSN pragmas (not merely
// the first pooled connection). One connection serializes local writes; a second
// process still uses busy_timeout and immediate transactions. No network access.
func Open(ctx context.Context, dataDir string) (*Store, error) {
	if !filepath.IsAbs(dataDir) {
		return nil, fmt.Errorf("data directory must be absolute")
	}
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, "chekky.sqlite")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: path}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(FULL)")
	q.Set("_txlock", "immediate")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// DB exposes the ONE shared schema to later repository adapters. Callers must
// bind values, use transactions for related writes, never disable pragmas, and
// never log SQL arguments/errors that may contain receipt content.
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, sha256 TEXT NOT NULL, applied_at INTEGER NOT NULL) STRICT`); err != nil {
		return err
	}
	entries, err := migrations.ReadDir("migrations")
	if err != nil {
		return err
	}
	var count int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations").Scan(&count); err != nil {
		return err
	}
	if count > len(entries) {
		return fmt.Errorf("database has newer migrations")
	}
	for i, entry := range entries {
		version := i + 1
		if !strings.HasPrefix(entry.Name(), fmt.Sprintf("%03d_", version)) || !strings.HasSuffix(entry.Name(), ".sql") {
			return fmt.Errorf("non-contiguous migrations")
		}
		body, err := migrations.ReadFile("migrations/" + entry.Name())
		if err != nil {
			return err
		}
		hash := fmt.Sprintf("%x", sha256.Sum256(body))
		var existing string
		err = tx.QueryRowContext(ctx, "SELECT sha256 FROM schema_migrations WHERE version = ?", version).Scan(&existing)
		if err == nil {
			if existing != hash {
				return fmt.Errorf("migration %d checksum mismatch", version)
			}
			continue
		}
		if err != sql.ErrNoRows {
			return err
		}
		if count != i {
			return fmt.Errorf("migration ledger contains a gap or unknown version")
		}
		if _, err = tx.ExecContext(ctx, string(body)); err != nil {
			return fmt.Errorf("migration %d: %w", version, err)
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO schema_migrations VALUES (?, ?, ?)", version, hash, time.Now().UTC().UnixMicro()); err != nil {
			return err
		}
		count++
	}
	return tx.Commit()
}
