package storage

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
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

func execOK(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func execReject(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(query, args...); err == nil {
		t.Fatalf("accepted invalid write: %s", query)
	}
}

func seed(t *testing.T, s *Store) {
	t.Helper()
	// Two album attachments and a repeated upload retain identical content/file
	// identities but distinct immutable occurrences. All fixtures are synthetic.
	for id := 1; id <= 3; id++ {
		execOK(t, s, `INSERT INTO sources (id, chat_id, message_id, attachment_index, update_id, media_group_id, file_id, file_unique_id, kind, sha256, blob_path, byte_size, received_at)
		VALUES (?, -100123, ?, 0, ?, 'album-test', 'synthetic-file', 'synthetic-unique', 'photo', ?, ?, 123, ?)`,
			id, id, 100+id, strings.Repeat("a", 64), "originals/"+string(rune('a'+id)), int64(1782864000123456+id))
	}
	execOK(t, s, `INSERT INTO documents VALUES (1, 1782864000123457), (2, 1782864000123457)`)
	execOK(t, s, `INSERT INTO document_sources VALUES (1, 1, 0, 1, 1), (1, 2, 1, 1, 1), (2, 1, 0, 1, 1)`)
}

func attempt() contracts.ExtractionAttempt {
	return contracts.ExtractionAttempt{
		DocumentID: 1, Status: "success", Provider: "cloudflare-workers-ai", Model: "@cf/cloudflare/clairic",
		PromptVersion: "prompt-v1", SchemaVersion: "schema-v1", TaxonomyVersion: "taxonomy-v1",
		CreatedAt:   time.UnixMicro(1782864000123456).UTC(),
		RawResponse: []byte("synthetic raw\x00response"), StructuredJSON: ptr(`{"synthetic":true}`),
		Total: ptr(contracts.Decimal("9007199254740993.00000000001")), Currency: ptr("TRY"),
		Sources: []contracts.AttemptSource{{SourceID: 1, PageStart: 1, PageEnd: 1}, {SourceID: 2, PageStart: 1, PageEnd: 1}},
		Items:   []contracts.LineItem{{Name: ptr("synthetic item"), Quantity: ptr(contracts.Decimal("0.3750")), UnitPrice: ptr(contracts.Decimal("-0.0100")), Category: "unknown-provider-category"}},
	}
}

func TestFreshReopenedExactValuesAndProvenance(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	s := openTest(t, dir)
	seed(t, s)
	a := attempt()
	id, err := s.CommitAttempt(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	// Failed reprocessing is history, never replacement of a successful result.
	failure := attempt()
	failure.Status, failure.PreviousAttemptID = "failed", &id
	failure.Total, failure.Currency, failure.StructuredJSON, failure.Items = nil, nil, nil, nil
	failure.RawResponse, failure.ErrorCode = nil, ptr("provider_unavailable")
	failedID, err := s.CommitAttempt(context.Background(), failure)
	if err != nil {
		t.Fatal(err)
	}
	// A new success switches active atomically while preserving both older rows.
	next := attempt()
	next.PreviousAttemptID, next.Currency = &failedID, ptr("USD")
	next.Total = ptr(contracts.Decimal("12.30"))
	nextID, err := s.CommitAttempt(context.Background(), next)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, dir)
	assertPragmas(t, s)
	var total, currency, raw, structured string
	var merchant, date sql.NullString
	var created int64
	err = s.db.QueryRow(`SELECT total, currency, raw_response, structured_json, merchant, document_date, created_at FROM extraction_attempts WHERE id = ?`, id).
		Scan(&total, &currency, &raw, &structured, &merchant, &date, &created)
	if err != nil {
		t.Fatal(err)
	}
	if total != string(*a.Total) || currency != "TRY" || raw != string(a.RawResponse) || structured != *a.StructuredJSON || merchant.Valid || date.Valid || created != a.CreatedAt.UnixMicro() {
		t.Fatal("exact values/nulls/raw output/timestamp did not survive reopen")
	}
	var qty, price, category string
	var itemTotal sql.NullString
	if err := s.db.QueryRow(`SELECT quantity, unit_price, total, category_id FROM line_items WHERE attempt_id = ?`, id).Scan(&qty, &price, &itemTotal, &category); err != nil {
		t.Fatal(err)
	}
	if qty != "0.3750" || price != "-0.0100" || itemTotal.Valid || category != "other" {
		t.Fatal("fraction, null or category lost")
	}
	var active, attempts, inputs, sourceCount int64
	if err := s.db.QueryRow(`SELECT attempt_id FROM active_results WHERE document_id = 1`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM extraction_attempts`).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM attempt_sources WHERE attempt_id = ?`, id).Scan(&inputs); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM sources`).Scan(&sourceCount); err != nil {
		t.Fatal(err)
	}
	if active != nextID || attempts != 3 || inputs != 2 || sourceCount != 3 {
		t.Fatal("history, active result or provenance lost")
	}
	var chat, message, received int64
	var hash, path string
	if err := s.db.QueryRow(`SELECT chat_id, message_id, received_at, sha256, blob_path FROM sources WHERE id = 1`).Scan(&chat, &message, &received, &hash, &path); err != nil {
		t.Fatal(err)
	}
	if chat != -100123 || message != 1 || received != 1782864000123457 || hash != strings.Repeat("a", 64) || path != "originals/b" {
		t.Fatal("source provenance changed")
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
	// Closing every idle connection forces subsequent pragmas onto new handles.
	s.db.SetMaxIdleConns(0)
	assertPragmas(t, s)
	execReject(t, s, `INSERT INTO document_sources VALUES(99, 1, 0, 1, 1)`)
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

func TestRejectedRelationshipsAndAppendOnlyHistory(t *testing.T) {
	s := openTest(t, t.TempDir())
	seed(t, s)
	id, err := s.CommitAttempt(context.Background(), attempt())
	if err != nil {
		t.Fatal(err)
	}
	execReject(t, s, `INSERT INTO sources SELECT 4, chat_id, message_id, attachment_index, update_id, media_group_id, file_id, file_unique_id, kind, mime_type, sha256, blob_path, byte_size, received_at FROM sources WHERE id = 1`)
	execReject(t, s, `UPDATE sources SET sha256 = ? WHERE id = 1`, strings.Repeat("b", 64))
	execReject(t, s, `DELETE FROM sources WHERE id = 3`)
	execReject(t, s, `UPDATE extraction_attempts SET total = '0' WHERE id = ?`, id)
	execReject(t, s, `DELETE FROM extraction_attempts WHERE id = ?`, id)
	execReject(t, s, `UPDATE line_items SET quantity = '9' WHERE attempt_id = ?`, id)
	execReject(t, s, `DELETE FROM line_items WHERE attempt_id = ?`, id)
	execReject(t, s, `INSERT INTO line_items (attempt_id, ordinal, category_id) VALUES (?, 99, 'other')`, id)
	execReject(t, s, `INSERT INTO attempt_sources VALUES (?, 99, 1, NULL, 1, 1)`, id)
	execReject(t, s, `DELETE FROM sealed_attempts WHERE attempt_id = ?`, id)
	execReject(t, s, `UPDATE attempt_sources SET source_id = 3 WHERE attempt_id = ?`, id)
	execReject(t, s, `DELETE FROM attempt_sources WHERE attempt_id = ?`, id)
	execReject(t, s, `INSERT INTO active_results VALUES(2, ?)`, id)
	other := attempt()
	other.DocumentID, other.PreviousAttemptID = 2, &id
	other.Sources = other.Sources[:1]
	if _, err := s.CommitAttempt(context.Background(), other); err == nil {
		t.Fatal("cross-document revision accepted")
	}
	missing := int64(999)
	other.DocumentID, other.PreviousAttemptID = 1, &missing
	if _, err := s.CommitAttempt(context.Background(), other); err == nil {
		t.Fatal("missing previous revision accepted")
	}
	execReject(t, s, `INSERT INTO extraction_attempts (id, document_id, previous_attempt_id, status, provider, model, prompt_version, schema_version, taxonomy_version, created_at) VALUES (50, 1, 50, 'failed', 'p', 'm', 'p1', 's1', 't1', 1)`)
	failed := attempt()
	failed.Status, failed.Total, failed.Currency, failed.StructuredJSON, failed.Items = "failed", nil, nil, nil, nil
	failedID, err := s.CommitAttempt(context.Background(), failed)
	if err != nil {
		t.Fatal(err)
	}
	execReject(t, s, `UPDATE active_results SET attempt_id = ? WHERE document_id = 1`, failedID)
	execReject(t, s, `INSERT INTO active_results VALUES(2, ?)`, failedID)
	var active int64
	if err := s.db.QueryRow(`SELECT attempt_id FROM active_results WHERE document_id = 1`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != id {
		t.Fatal("failure overwrote prior good result")
	}
}

func TestAttemptRollbackAndInputValidation(t *testing.T) {
	s := openTest(t, t.TempDir())
	seed(t, s)
	a := attempt()
	a.Sources[1].SourceID = 3 // saved occurrence, but not mapped to this document
	if _, err := s.CommitAttempt(context.Background(), a); err == nil {
		t.Fatal("unmapped source accepted")
	}
	var attempts, inputs, items, active int
	if err := s.db.QueryRow(`SELECT (SELECT count(*) FROM extraction_attempts), (SELECT count(*) FROM attempt_sources), (SELECT count(*) FROM line_items), (SELECT count(*) FROM active_results)`).Scan(&attempts, &inputs, &items, &active); err != nil {
		t.Fatal(err)
	}
	if attempts+inputs+items+active != 0 {
		t.Fatal("partial attempt committed")
	}
	for _, mutate := range []func(*contracts.ExtractionAttempt){
		func(a *contracts.ExtractionAttempt) { a.Total = ptr(contracts.Decimal("1e3")) },
		func(a *contracts.ExtractionAttempt) { a.Items[0].Quantity = ptr(contracts.Decimal("NaN")) },
		func(a *contracts.ExtractionAttempt) { a.DocumentDate = ptr("2026-02-30") },
		func(a *contracts.ExtractionAttempt) { a.Currency = ptr("eur") },
		func(a *contracts.ExtractionAttempt) { a.StructuredJSON = ptr("not-json") },
		func(a *contracts.ExtractionAttempt) { a.Sources = nil },
		func(a *contracts.ExtractionAttempt) { a.Sources[0].PageEnd = 2 },
		func(a *contracts.ExtractionAttempt) { a.Sources[0].DerivativeID = ptr(int64(99)) },
	} {
		a := attempt()
		mutate(&a)
		if _, err := s.CommitAttempt(context.Background(), a); err == nil {
			t.Fatal("invalid attempt accepted")
		}
	}
	// Each source can have separately versioned derivatives, never cross-wired.
	execOK(t, s, `INSERT INTO derivatives VALUES(1, 2, 'image', 'v1', 1, ?, 'derived/test', 1)`, strings.Repeat("b", 64))
	a = attempt()
	a.Sources[0].DerivativeID = ptr(int64(1))
	if _, err := s.CommitAttempt(context.Background(), a); err == nil {
		t.Fatal("cross-source derivative accepted")
	}
	a.Sources[0].DerivativeID = nil
	a.Sources[1].DerivativeID = ptr(int64(1))
	if _, err := s.CommitAttempt(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

func TestDurableInboxJobsBatchesAndOutbox(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	seed(t, s)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO inbox VALUES(42, -100123, 1, '{"synthetic":true}', 1, 'queued')`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE telegram_cursor SET next_offset = 43 WHERE singleton = 1`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	execOK(t, s, `INSERT INTO reprocess_batches VALUES(1, 100, 200, 'Europe/Berlin', 300, 'queued')`)
	execOK(t, s, `INSERT INTO reprocess_members(batch_id, document_id) VALUES(1, 1)`)
	execOK(t, s, `INSERT INTO jobs(id, kind, dedupe_key, inbox_update_id, document_id, batch_id, state, available_at, lease_owner, lease_until, created_at) VALUES(1, 'reprocess', 'batch-1-doc-1', 42, 1, 1, 'running', 1, 'worker-test', 5, 1)`)
	execOK(t, s, `INSERT INTO notification_outbox(id, dedupe_key, chat_id, message_id, source_id, kind, available_at, created_at) VALUES(1, 'stored-1', -100123, 1, 1, 'stored', 1, 1)`)
	execReject(t, s, `INSERT INTO inbox VALUES(43, 123, 1, '{}', 1, 'queued')`)
	execReject(t, s, `INSERT INTO jobs(kind, dedupe_key, state, available_at, created_at) VALUES('extract', 'unleased', 'running', 1, 1)`)
	execReject(t, s, `INSERT INTO jobs(kind, dedupe_key, available_at, created_at) VALUES('extract', 'batch-1-doc-1', 1, 1)`)
	execReject(t, s, `INSERT INTO jobs(kind, dedupe_key, document_id, batch_id, available_at, created_at) VALUES('reprocess', 'not-member', 2, 1, 1, 1)`)
	execReject(t, s, `INSERT INTO reprocess_batches VALUES(2, 200, 100, 'Europe/Berlin', 300, 'queued')`)
	execReject(t, s, `INSERT INTO notification_outbox(dedupe_key, chat_id, message_id, kind, available_at, created_at) VALUES('invalid', -100123, 1, 'extracted', 1, 1)`)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, dir)
	var cursor, update, batch, job, outbox, lease int64
	err = s.db.QueryRow(`SELECT (SELECT next_offset FROM telegram_cursor), (SELECT update_id FROM inbox), (SELECT batch_id FROM reprocess_members), (SELECT id FROM jobs), (SELECT id FROM notification_outbox), (SELECT lease_until FROM jobs)`).Scan(&cursor, &update, &batch, &job, &outbox, &lease)
	if err != nil {
		t.Fatal(err)
	}
	if cursor != 43 || update != 42 || batch != 1 || job != 1 || outbox != 1 || lease != 5 {
		t.Fatal("durable work lost on reopen")
	}
}

func TestBusyWriterWaitsAndRecovers(t *testing.T) {
	dir := t.TempDir()
	first, second := openTest(t, dir), openTest(t, dir)
	tx, err := first.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO documents VALUES(1, 1)`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := second.db.Exec(`INSERT INTO documents VALUES(2, 2)`)
		done <- err
	}()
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

func TestMigrationLedgerRejectsChangedAndNewerSchema(t *testing.T) {
	for _, query := range []string{
		`UPDATE schema_migrations SET sha256 = 'tampered' WHERE version = 1`,
		`INSERT INTO schema_migrations VALUES(2, 'future', 1)`,
		`UPDATE schema_migrations SET version = 3 WHERE version = 1`,
	} {
		t.Run(query, func(t *testing.T) {
			dir := t.TempDir()
			s := openTest(t, dir)
			execOK(t, s, query)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if reopened, err := Open(context.Background(), dir); err == nil {
				reopened.Close()
				t.Fatal("incompatible migration ledger accepted")
			}
		})
	}
}
