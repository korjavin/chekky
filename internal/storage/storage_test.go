package storage

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
)

func ptr[T any](v T) *T { return &v }

func openTest(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func sourceFixture() contracts.Source {
	return contracts.Source{
		Key: contracts.SourceKey{ChatID: -100123, MessageID: 1}, UpdateID: 101,
		MediaGroupID: ptr("synthetic-album"), FileID: "synthetic-file", FileUniqueID: "synthetic-unique",
		Kind: "photo", ReceivedAt: time.Date(2026, 7, 1, 22, 30, 0, 123456000, time.UTC),
		Status: "stored", SHA256: ptr(strings.Repeat("a", 64)), BlobPath: ptr("originals/synthetic"), ByteSize: ptr(int64(123)),
	}
}

func attemptFixture(sourceID int64) contracts.Attempt {
	return contracts.Attempt{SourceID: sourceID, Model: "@cf/cloudflare/clairic", PromptVersion: "v1",
		CreatedAt: time.Date(2026, 7, 2, 1, 0, 0, 123456000, time.UTC), Status: "completed", RawResponse: []byte("synthetic raw\x00output")}
}

func recordSource(t *testing.T, s *Store, source contracts.Source) int64 {
	t.Helper()
	id, err := s.RecordSource(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func execReject(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(query, args...); err == nil {
		t.Fatalf("accepted invalid write: %s", query)
	}
}

func assertPragmas(t *testing.T, s *Store) {
	t.Helper()
	for name, want := range map[string]string{"foreign_keys": "1", "journal_mode": "wal", "synchronous": "2", "busy_timeout": "5000"} {
		var got string
		if err := s.db.QueryRow("PRAGMA " + name).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s = %s, want %s", name, got, want)
		}
	}
}

func TestFreshReopenedSourcesAttemptsAndNulls(t *testing.T) {
	ctx, dir := context.Background(), filepath.Join(t.TempDir(), "private")
	s := openTest(t, dir)
	assertPragmas(t, s)
	source := sourceFixture()
	id := recordSource(t, s, source)
	source.ID = id
	// Same album, file IDs and bytes are distinct submissions in other messages.
	repeated := sourceFixture()
	repeated.Key.MessageID = 2
	repeatedID := recordSource(t, s, repeated)
	if _, err := s.RecordSource(ctx, repeated); err == nil {
		t.Fatal("duplicate source key accepted")
	}
	input := attemptFixture(id)
	attemptID, err := s.RecordAttempt(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	input.ID, input.ReferenceDate = attemptID, "2026-07-02" // Berlin date, not UTC day
	failed := attemptFixture(id)
	failed.PromptVersion, failed.Status, failed.RawResponse = "v2", "provider_error", nil
	failedID, err := s.RecordAttempt(ctx, failed)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, dir)
	actual, err := s.Source(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, source) {
		t.Fatal("source provenance/nulls changed on reopen")
	}
	result, err := s.Attempt(ctx, attemptID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result, input) {
		t.Fatal("attempt/raw output changed on reopen")
	}
	failure, err := s.Attempt(ctx, failedID)
	if err != nil {
		t.Fatal(err)
	}
	if failure.RawResponse != nil || failure.ReferenceDate != input.ReferenceDate {
		t.Fatal("null response or persisted reference date lost")
	}
	// A malformed completed call is provider_error; retain its raw bytes too.
	failed.RawResponse = []byte("synthetic malformed payload")
	if _, err := s.RecordAttempt(ctx, failed); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Source(ctx, repeatedID); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{dir, filepath.Join(dir, "chekky.sqlite")} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0077 != 0 {
			t.Fatal("private data has group/other permissions")
		}
	}
	// Each query now uses a fresh connection, not the initially configured handle.
	s.db.SetMaxIdleConns(0)
	assertPragmas(t, s)
	execReject(t, s, `INSERT INTO attempts(source_id, model, prompt_version, reference_date, created_at, status) VALUES(999, 'm', 'v1', '2026-07-02', 1, 'provider_error')`)
}

func TestProviderResponseAbsentVersusEmpty(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	sourceID := recordSource(t, s, sourceFixture())
	responses := [][]byte{nil, {}, {0, 0xff, 1}}
	ids := make([]int64, len(responses))
	for i, raw := range responses {
		a := attemptFixture(sourceID)
		a.Status, a.RawResponse = "provider_error", raw
		var err error
		ids[i], err = s.RecordAttempt(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
	}
	for pass := 0; pass < 2; pass++ {
		for i, id := range ids {
			actual, err := s.Attempt(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(actual.RawResponse, responses[i]) {
				t.Fatalf("pass %d response %d: got %#v, want %#v", pass, i, actual.RawResponse, responses[i])
			}
		}
		if pass == 0 {
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = openTest(t, dir)
		}
	}
}

func TestSourceAndAttemptConstraints(t *testing.T) {
	s, ctx := openTest(t, t.TempDir()), context.Background()
	id := recordSource(t, s, sourceFixture())
	a := attemptFixture(id)
	attemptID, err := s.RecordAttempt(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	execReject(t, s, `UPDATE sources SET received_at = 0 WHERE id = ?`, id)
	execReject(t, s, `UPDATE sources SET sha256 = ? WHERE id = ?`, strings.Repeat("b", 64), id)
	execReject(t, s, `UPDATE attempts SET prompt_version = 'v9' WHERE id = ?`, attemptID)
	execReject(t, s, `DELETE FROM attempts WHERE id = ?`, attemptID)
	execReject(t, s, `INSERT INTO attempts SELECT * FROM attempts WHERE id = ?`, attemptID)
	execReject(t, s, `INSERT INTO attempts(source_id, model, prompt_version, reference_date, created_at, status, raw_response) VALUES(?, 'm', 'v1', '2026-07-03', 1, 'completed', x'01')`, id)
	for _, raw := range [][]byte{nil, {}} {
		a.RawResponse = raw
		if _, err := s.RecordAttempt(ctx, a); err == nil {
			t.Fatal("completed attempt without output accepted")
		}
	}
	a = attemptFixture(id)
	a.ReferenceDate = "2026-07-03"
	if _, err := s.RecordAttempt(ctx, a); err == nil {
		t.Fatal("conflicting reference date accepted")
	}
	pending := sourceFixture()
	pending.Key.MessageID, pending.Status = 2, "pending"
	pending.SHA256, pending.BlobPath, pending.ByteSize = nil, nil, nil
	pendingID := recordSource(t, s, pending)
	// No attempt references this source: only sources_no_delete prevents removal.
	execReject(t, s, `DELETE FROM sources WHERE id = ?`, pendingID)
	execReject(t, s, `UPDATE sources SET received_at = 0 WHERE id = ?`, pendingID)
	if _, err := s.RecordAttempt(ctx, attemptFixture(pendingID)); err == nil {
		t.Fatal("unstored input accepted")
	}
	pending.Key.MessageID, pending.Status = 3, "stored"
	if _, err := s.RecordSource(ctx, pending); err == nil {
		t.Fatal("stored without durable metadata accepted")
	}
	if _, err := s.Source(ctx, 999); err != sql.ErrNoRows {
		t.Fatalf("missing source: %v", err)
	}
}

func TestReferenceDateBerlinAndReplay(t *testing.T) {
	for _, tc := range []struct{ received, date string }{
		{"2026-01-01T23:30:00Z", "2026-01-02"},
		{"2026-03-29T22:30:00Z", "2026-03-30"},
		{"2026-10-25T22:30:00Z", "2026-10-25"},
	} {
		t.Run(tc.received, func(t *testing.T) {
			s := openTest(t, t.TempDir())
			source := sourceFixture()
			var err error
			source.ReceivedAt, err = time.Parse(time.RFC3339, tc.received)
			if err != nil {
				t.Fatal(err)
			}
			id := recordSource(t, s, source)
			a := attemptFixture(id)
			a.CreatedAt = source.ReceivedAt.AddDate(1, 0, 0) // replay must not use now
			for i := 0; i < 2; i++ {
				attemptID, err := s.RecordAttempt(context.Background(), a)
				if err != nil {
					t.Fatal(err)
				}
				result, err := s.Attempt(context.Background(), attemptID)
				if err != nil {
					t.Fatal(err)
				}
				if result.ReferenceDate != tc.date {
					t.Fatalf("reference = %s, want %s", result.ReferenceDate, tc.date)
				}
			}
		})
	}
}

func TestBusyWriterWaitsAndRecovers(t *testing.T) {
	dir := t.TempDir()
	first, second := openTest(t, dir), openTest(t, dir)
	tx, err := first.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	done := make(chan error, 1)
	go func() { _, err := second.RecordSource(context.Background(), sourceFixture()); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("writer did not wait: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(7 * time.Second):
		t.Fatal("writer did not recover")
	}
}

func TestMigrationLedgerRejectsChangedOrNewerSchema(t *testing.T) {
	for _, query := range []string{
		`UPDATE schema_migrations SET sha256 = 'tampered' WHERE version = 1`,
		`INSERT INTO schema_migrations VALUES(6, 'future', 1)`,
		`UPDATE schema_migrations SET version = 6 WHERE version = 1`,
	} {
		t.Run(query, func(t *testing.T) {
			dir := t.TempDir()
			s := openTest(t, dir)
			if _, err := s.db.Exec(query); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if reopened, err := Open(context.Background(), dir); err == nil {
				reopened.Close()
				t.Fatal("incompatible schema accepted")
			}
		})
	}
}
