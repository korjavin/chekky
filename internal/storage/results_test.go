package storage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/currency"
	"github.com/korjavin/chekky/internal/extraction"
	"github.com/korjavin/chekky/internal/extraction/haiku"
)

type receiptTransport func(*http.Request) (*http.Response, error)

func (f receiptTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const receiptRow = `{"ordinal":1,"image_index":1,"name":"Synthetic apples","quantity":null,"unit_price":null,"line_total":"1.200","category":"groceries"}`
const receiptNulls = `"merchant":null,"date":null,"total":null,"currency":null`

var receiptMessageSequence atomic.Int64

func TestEffectiveCurrencyReopenAndLaterExtractionPreserveEvidence(t *testing.T) {
	for _, rawCurrency := range []string{"null", `"€"`} {
		t.Run(rawCurrency, func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			s := openTest(t, dir)
			sourceID, in := storedReceiptFixture(t, s, dir)
			a, err := s.BeginReceiptAttempt(ctx, sourceID, "fallback")
			if err != nil {
				t.Fatal(err)
			}
			headers := `"merchant":null,"date":null,"total":"12.3000","currency":` + rawCurrency
			result := receiptResultFixture(t, in, headers, "", false, 200, "end_turn")
			before, err := s.FinishReceiptAttempt(ctx, a.ID, result)
			if err != nil {
				t.Fatal(err)
			}
			if rawCurrency != "null" && (len(result.RejectedHeaders) != 1 || string(result.RejectedHeaders[0].Raw) != rawCurrency) {
				t.Fatal("invalid currency quarantine lost")
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			s = openTest(t, dir)
			after, err := s.ReceiptResult(ctx, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			// The adapter's private write seal is intentionally absent on read.
			beforeJSON, _ := json.Marshal(before)
			afterJSON, _ := json.Marshal(after)
			if !bytes.Equal(beforeJSON, afterJSON) || after.Result.Headers.Currency != nil || after.Summary.EffectiveCurrency == nil || *after.Summary.EffectiveCurrency != (currency.Effective{Code: "EUR", Provenance: currency.Defaulted}) {
				t.Fatal("reopen changed evidence/hash or lost derived provenance")
			}
			var storedCurrency *string
			if err = s.db.QueryRow(`SELECT currency FROM receipt_results WHERE attempt_id=?`, a.ID).Scan(&storedCurrency); err != nil || storedCurrency != nil {
				t.Fatal("fallback persisted as extracted currency", err)
			}
			later, err := s.BeginReceiptAttempt(ctx, sourceID, "real-currency")
			if err != nil {
				t.Fatal(err)
			}
			result = receiptResultFixture(t, in, `"merchant":null,"date":null,"total":"12.3000","currency":"USD"`, "", false, 200, "end_turn")
			if _, err = s.FinishReceiptAttempt(ctx, later.ID, result); err != nil {
				t.Fatal(err)
			}
			active, err := s.ActiveReceiptResult(ctx, sourceID)
			if err != nil || active.Attempt.ID != later.ID || active.Summary.EffectiveCurrency == nil || *active.Summary.EffectiveCurrency != (currency.Effective{Code: "USD", Provenance: currency.Extracted}) {
				t.Fatal("later extracted currency did not win", err)
			}
			old, err := s.ReceiptResult(ctx, a.ID)
			if err != nil || !reflect.DeepEqual(after, old) {
				t.Fatal("later result mutated old raw/hash/quarantine evidence", err)
			}
		})
	}
}

func storedReceiptFixture(t *testing.T, s *Store, dir string) (int64, haiku.Input) {
	t.Helper()
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 8, 8)))
	blobs, e := NewBlobStore(dir, s)
	if e != nil {
		t.Fatal(e)
	}
	source, e := blobs.Capture(context.Background(), sourceFixture(), bytes.NewReader(b.Bytes()), BlobCheck{Size: int64(b.Len())})
	if e != nil {
		t.Fatal(e)
	}
	in, e := extraction.OriginalReceiptInput(source, b.Bytes())
	if e != nil {
		t.Fatal(e)
	}
	return source.ID, in
}

func receiptResultFixture(t *testing.T, in haiku.Input, headers, rows string, complete bool, status int, stop string) haiku.ReceiptResult {
	t.Helper()
	return receiptResultWithMessage(t, in, headers, rows, complete, status, stop, "synthetic_"+strconv.FormatInt(receiptMessageSequence.Add(1), 10))
}

func receiptResultWithMessage(t *testing.T, in haiku.Input, headers, rows string, complete bool, status int, stop, message string) haiku.ReceiptResult {
	t.Helper()
	c, e := haiku.New(haiku.Options{APIKey: "synthetic-only", Transport: receiptTransport(func(*http.Request) (*http.Response, error) {
		payload := `{"complete":` + map[bool]string{true: "true", false: "false"}[complete] + `,` + headers + `,"rows":[` + rows + `]}`
		b, _ := json.Marshal(map[string]any{"id": message, "type": "message", "role": "assistant", "model": haiku.Model, "stop_reason": stop, "content": []map[string]string{{"type": "text", "text": payload}}, "usage": map[string]int{"input_tokens": 100, "output_tokens": 80}})
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(b))}, nil
	})})
	if e != nil {
		t.Fatal(e)
	}
	r, _ := c.ExtractReceipt(context.Background(), in)
	if r.ValidateWrite() != nil {
		t.Fatal("fixture not sealed")
	}
	return r
}

func TestReceiptRestartRawNullsVersionsAndLastUseful(t *testing.T) {
	ctx, dir := context.Background(), filepath.Join(t.TempDir(), "private")
	s := openTest(t, dir)
	sourceID, in := storedReceiptFixture(t, s, dir)
	original, _ := s.Source(ctx, sourceID)
	a, e := s.BeginReceiptAttempt(ctx, sourceID, "first")
	if e != nil {
		t.Fatal(e)
	}
	if a.ReferenceDate != "2026-07-02" {
		t.Fatal("original Berlin date lost")
	}
	useful := receiptResultFixture(t, in, `"merchant":"Shop","date":null,"total":"1.200","currency":null`, receiptRow, false, 200, "end_turn")
	record, e := s.FinishReceiptAttempt(ctx, a.ID, useful)
	if e != nil {
		t.Fatal(e)
	}
	if !record.Summary.Useful || record.Summary.AcceptedItems != 1 || record.Result.ReportedComplete || record.Summary.Headers.Currency != nil || record.RawResponseSHA256 == nil || *record.RawResponseSHA256 != hashReceipt(useful.RawResponse) {
		t.Fatal("partial/null/evidence lost")
	}
	if _, e = s.FinishReceiptAttempt(ctx, a.ID, useful); e != nil {
		t.Fatal("same completion not idempotent", e)
	}
	for i, tc := range []struct {
		status        int
		stop, headers string
		complete      bool
	}{
		{200, "end_turn", receiptNulls, true},
		{401, "end_turn", receiptNulls, true},
		{429, "end_turn", receiptNulls, true},
		{200, "refusal", receiptNulls, true},
		{200, "max_tokens", receiptNulls, true},
		{200, "end_turn", receiptNulls, false},
	} {
		next, e := s.BeginReceiptAttempt(ctx, sourceID, string(rune('a'+i)))
		if e != nil {
			t.Fatal(e)
		}
		r := receiptResultFixture(t, in, tc.headers, "", tc.complete, tc.status, tc.stop)
		if _, e = s.FinishReceiptAttempt(ctx, next.ID, r); e != nil {
			t.Fatal(e)
		}
		active, e := s.ActiveReceiptResult(ctx, sourceID)
		if e != nil || active.Attempt.ID != a.ID {
			t.Fatal("retry erased prior useful result", e)
		}
	}
	// Unsupported PDF processing is independent of successfully saved bytes.
	next, e := s.BeginReceiptAttempt(ctx, sourceID, "unsupported")
	if e != nil {
		t.Fatal(e)
	}
	unsupported := in
	unsupported.Images = append([]haiku.Image(nil), in.Images...)
	unsupported.Images[0].MediaType = "application/pdf"
	if _, e = s.FinishReceiptAttempt(ctx, next.ID, receiptResultFixture(t, unsupported, receiptNulls, "", true, 200, "end_turn")); e != nil {
		t.Fatal(e)
	}
	// A transport failure retains SQL NULL, unlike a received empty HTTP body.
	c, _ := haiku.New(haiku.Options{APIKey: "synthetic-only", Transport: receiptTransport(func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded })})
	transport, e := s.BeginReceiptAttempt(ctx, sourceID, "transport")
	if e != nil {
		t.Fatal(e)
	}
	r, _ := c.ExtractReceipt(ctx, in)
	if _, e = s.FinishReceiptAttempt(ctx, transport.ID, r); e != nil {
		t.Fatal(e)
	}
	// Reserve an orphan journal entry and reopen without finishing it.
	orphan, e := s.BeginReceiptAttempt(ctx, sourceID, "orphan")
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s = openTest(t, dir)
	active, e := s.ActiveReceiptResult(ctx, sourceID)
	if e != nil || active.Attempt.ID != a.ID || !reflect.DeepEqual(active.Result.RawResponse, useful.RawResponse) || !reflect.DeepEqual(active.Result.RawRequest, useful.RawRequest) || *active.Summary.Headers.Total != "1.200" || active.Summary.Headers.Currency != nil {
		t.Fatal("restart changed useful evidence", e)
	}
	if active.Result.Provenance.SchemaVersion != haiku.ReceiptSchemaVersion || active.Result.Provenance.PromptVersion != haiku.ReceiptPromptVersion || active.Result.Provenance.PreprocessorVersion != extraction.OriginalPreprocessorVersion || active.Result.Provenance.SourceSHA256 != *original.SHA256 || active.Result.Provenance.ReferenceDate != a.ReferenceDate {
		t.Fatal("version/source binding lost")
	}
	noResponse, e := s.ReceiptResult(ctx, transport.ID)
	if e != nil || noResponse.Result.RawResponse != nil || noResponse.RawResponseSHA256 != nil {
		t.Fatal("absent response became empty", e)
	}
	gotOriginal, _ := s.Source(ctx, sourceID)
	if !reflect.DeepEqual(gotOriginal, original) {
		t.Fatal("original provenance modified")
	}
	pending, e := s.PendingReceiptAttempts(ctx)
	if e != nil || len(pending) != 1 || pending[0].ID != orphan.ID {
		t.Fatal("orphan pending journal lost", e)
	}
	resumed, e := s.BeginReceiptAttempt(ctx, sourceID, "orphan")
	if e != nil || !reflect.DeepEqual(resumed, orphan) {
		t.Fatal("start idempotence lost", e)
	}
	var totalType, currencyType string
	if e = s.db.QueryRow(`SELECT typeof(total),typeof(currency) FROM receipt_results WHERE attempt_id=?`, a.ID).Scan(&totalType, &currencyType); e != nil || totalType != "text" || currencyType != "null" {
		t.Fatal("exact nullable money lost")
	}
	execReject(t, s, `UPDATE receipt_attempts SET reference_date='2000-01-01' WHERE id=?`, a.ID)
	execReject(t, s, `DELETE FROM receipt_attempts WHERE id=?`, orphan.ID)
	execReject(t, s, `UPDATE receipt_results SET total='0' WHERE attempt_id=?`, a.ID)
	execReject(t, s, `DELETE FROM receipt_results WHERE attempt_id=?`, a.ID)
	execReject(t, s, `DELETE FROM active_receipt_results WHERE source_id=?`, sourceID)
	execReject(t, s, `UPDATE active_receipt_results SET attempt_id=? WHERE source_id=?`, transport.ID, sourceID)
}

func TestReceiptLateCompletionAndConcurrentIdempotence(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	first, second := openTest(t, dir), openTest(t, dir)
	sourceID, in := storedReceiptFixture(t, first, dir)
	older, e := first.BeginReceiptAttempt(ctx, sourceID, "older")
	if e != nil {
		t.Fatal(e)
	}
	oldResult := receiptResultFixture(t, in, receiptNulls, receiptRow, false, 200, "end_turn")
	newer, e := second.BeginReceiptAttempt(ctx, sourceID, "newer")
	if e != nil {
		t.Fatal(e)
	}
	r := receiptResultFixture(t, in, receiptNulls, receiptRow, false, 200, "end_turn")
	if _, e = second.FinishReceiptAttempt(ctx, newer.ID, r); e != nil {
		t.Fatal(e)
	}
	if _, e = first.FinishReceiptAttempt(ctx, older.ID, oldResult); e != nil {
		t.Fatal(e)
	}
	active, e := first.ActiveReceiptResult(ctx, sourceID)
	if e != nil || active.Attempt.ID != newer.ID {
		t.Fatal("stale completion overwrote newer result", e)
	}
	execReject(t, first, `UPDATE active_receipt_results SET attempt_id=? WHERE source_id=?`, older.ID, sourceID)
	var wg sync.WaitGroup
	ids := make(chan int64, 2)
	errs := make(chan error, 2)
	for _, s := range []*Store{first, second} {
		wg.Add(1)
		go func(s *Store) {
			defer wg.Done()
			a, e := s.BeginReceiptAttempt(ctx, sourceID, "concurrent")
			ids <- a.ID
			errs <- e
		}(s)
	}
	wg.Wait()
	close(ids)
	close(errs)
	var one int64
	for id := range ids {
		if one != 0 && one != id {
			t.Fatal("concurrent starts duplicated")
		}
		one = id
	}
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	// One provider execution after the shared start; concurrent retries of the
	// same persistence completion are idempotent, not new provider executions.
	r = receiptResultFixture(t, in, receiptNulls, receiptRow, false, 200, "end_turn")
	errs = make(chan error, 2)
	for _, s := range []*Store{first, second} {
		wg.Add(1)
		go func(s *Store) { defer wg.Done(); _, e := s.FinishReceiptAttempt(ctx, one, r); errs <- e }(s)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	var count int
	_ = first.db.QueryRow(`SELECT count(*) FROM receipt_results WHERE attempt_id=?`, one).Scan(&count)
	if count != 1 {
		t.Fatal("concurrent completion duplicated")
	}
}

func TestReceiptRejectsPredatingReusedAndWrongImageEvidence(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	sourceID, in := storedReceiptFixture(t, s, dir)
	first, e := s.BeginReceiptAttempt(ctx, sourceID, "first")
	if e != nil {
		t.Fatal(e)
	}
	old := receiptResultFixture(t, in, receiptNulls, receiptRow, false, 200, "end_turn")
	later, e := s.BeginReceiptAttempt(ctx, sourceID, "later")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.FinishReceiptAttempt(ctx, later.ID, old); e == nil || e.Error() != "receipt_result_predates_attempt" {
		t.Fatal("response from before reservation accepted", e)
	}
	if _, e = s.FinishReceiptAttempt(ctx, first.ID, old); e != nil {
		t.Fatal(e)
	}
	// Both starts exist before execution, but evidence may complete only one.
	a, e := s.BeginReceiptAttempt(ctx, sourceID, "a")
	if e != nil {
		t.Fatal(e)
	}
	b, e := s.BeginReceiptAttempt(ctx, sourceID, "b")
	if e != nil {
		t.Fatal(e)
	}
	r := receiptResultWithMessage(t, in, receiptNulls, receiptRow, true, 200, "end_turn", "same_provider_message")
	if _, e = s.FinishReceiptAttempt(ctx, a.ID, r); e != nil {
		t.Fatal(e)
	}
	if _, e = s.FinishReceiptAttempt(ctx, b.ID, r); e == nil {
		t.Fatal("same result completed two attempts")
	}
	// Even altered execution timestamps cannot reuse a recorded provider message.
	duplicate := receiptResultWithMessage(t, in, receiptNulls, receiptRow, true, 200, "end_turn", "same_provider_message")
	if _, e = s.FinishReceiptAttempt(ctx, b.ID, duplicate); e == nil {
		t.Fatal("provider message counted twice")
	}
	wrong := in
	wrong.Images = append([]haiku.Image(nil), in.Images...)
	var imageBytes bytes.Buffer
	_ = png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 9, 9)))
	wrong.Images[0].Bytes = imageBytes.Bytes()
	r = receiptResultFixture(t, wrong, receiptNulls, receiptRow, true, 200, "end_turn")
	if _, e = s.FinishReceiptAttempt(ctx, b.ID, r); e == nil || e.Error() != "receipt_original_bytes_mismatch" {
		t.Fatal("self-declared source hash hid different image bytes", e)
	}
	wrong = in
	wrong.PreprocessorVersion = "undefined-derivative-v1"
	r = receiptResultFixture(t, wrong, receiptNulls, receiptRow, true, 200, "end_turn")
	if _, e = s.FinishReceiptAttempt(ctx, b.ID, r); e == nil || e.Error() != "receipt_original_bytes_mismatch" {
		t.Fatal("undefined derivatives accepted", e)
	}
	// ck-00h.30: a probe-hinted result on the exact original bytes is never stored.
	c, e := haiku.New(haiku.Options{APIKey: "synthetic-only", Transport: receiptTransport(func(*http.Request) (*http.Response, error) {
		body, _ := json.Marshal(map[string]any{"id": "synthetic_hinted", "type": "message", "role": "assistant", "model": haiku.Model, "stop_reason": "end_turn", "content": []map[string]string{{"type": "text", "text": `{"complete":true,` + receiptNulls + `,"rows":[` + receiptRow + `]}`}}, "usage": map[string]int{"input_tokens": 100, "output_tokens": 80}})
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})})
	if e != nil {
		t.Fatal(e)
	}
	hinted, _ := c.ProbeExtractReceiptRotationHint(ctx, in)
	if hinted.ValidateWrite() != nil {
		t.Fatal("hinted fixture not sealed")
	}
	if _, e = s.FinishReceiptAttempt(ctx, b.ID, hinted); e == nil || e.Error() != "receipt_attempt_provenance_mismatch" {
		t.Fatal("probe-hinted result accepted by production persistence", e)
	}
	active, e := s.ActiveReceiptResult(ctx, sourceID)
	if e != nil || active.Attempt.ID != a.ID {
		t.Fatal("rejected evidence changed active result", e)
	}
}

func TestReceiptTypedAndSourceBoundaries(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	sourceID, in := storedReceiptFixture(t, s, dir)
	a, e := s.BeginReceiptAttempt(ctx, sourceID, "valid")
	if e != nil {
		t.Fatal(e)
	}
	r := receiptResultFixture(t, in, receiptNulls, receiptRow, true, 200, "end_turn")
	changed := r
	changed.Status = "empty"
	if _, e = s.FinishReceiptAttempt(ctx, a.ID, changed); e == nil {
		t.Fatal("modified result accepted")
	}
	var untyped haiku.ReceiptResult
	b, _ := json.Marshal(r)
	_ = json.Unmarshal(b, &untyped)
	if _, e = s.FinishReceiptAttempt(ctx, a.ID, untyped); e == nil {
		t.Fatal("untyped forged result accepted")
	}
	in.SourceSHA256 = strings.Repeat("f", 64)
	wrong := receiptResultFixture(t, in, receiptNulls, receiptRow, true, 200, "end_turn")
	if _, e = s.FinishReceiptAttempt(ctx, a.ID, wrong); e == nil {
		t.Fatal("wrong source accepted")
	}
	in.SourceSHA256 = a.SourceSHA256
	in.ReferenceDate = "2025-01-01"
	wrong = receiptResultFixture(t, in, receiptNulls, receiptRow, true, 200, "end_turn")
	if _, e = s.FinishReceiptAttempt(ctx, a.ID, wrong); e == nil {
		t.Fatal("wrong reference date accepted")
	}
	if _, e = s.FinishReceiptAttempt(ctx, a.ID, r); e != nil {
		t.Fatal(e)
	}
	in.ReferenceDate = a.ReferenceDate
	different := receiptResultFixture(t, in, `"merchant":"Other shop","date":null,"total":null,"currency":null`, "", true, 200, "end_turn")
	if _, e = s.FinishReceiptAttempt(ctx, a.ID, different); e == nil {
		t.Fatal("completion evidence overwritten")
	}
	if _, e = s.ActiveReceiptResult(ctx, 999); e != sql.ErrNoRows {
		t.Fatal("missing active result mishandled")
	}
	pending := sourceFixture()
	pending.Key.MessageID = 2
	pending.Status = "pending"
	pending.SHA256 = nil
	pending.BlobPath = nil
	pending.ByteSize = nil
	pid := recordSource(t, s, pending)
	if _, e = s.BeginReceiptAttempt(ctx, pid, "pending"); e == nil {
		t.Fatal("uncommitted original accepted")
	}
	if _, e = s.BeginReceiptAttempt(ctx, sourceID, "spaces are forbidden"); e == nil {
		t.Fatal("invalid idempotence key accepted")
	}
	// Simulate an inherited legacy bad date. Gate new execution; do not
	// rewrite evidence, sources or checksummed migrations to make it pass.
	legacy := attemptFixture(sourceID)
	legacy.ReferenceDate = "2020-01-01"
	_, e = s.db.Exec(`INSERT INTO attempts(source_id,model,prompt_version,reference_date,created_at,status,raw_response) VALUES(?,?,?,?,?,?,?)`, sourceID, legacy.Model, legacy.PromptVersion, legacy.ReferenceDate, time.Now().UnixMicro(), legacy.Status, legacy.RawResponse)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.BeginReceiptAttempt(ctx, sourceID, "bad-legacy"); e == nil || e.Error() != "legacy_reference_date_conflict" {
		t.Fatal("legacy bad date silently accepted")
	}
}
