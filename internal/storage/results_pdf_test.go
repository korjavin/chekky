package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/extraction"
	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/extraction/haiku/testdata/pdffixture"
)

func storedPDFFixture(t *testing.T, s *Store, dir string, data []byte) (int64, haiku.Input) {
	t.Helper()
	blobs, err := NewBlobStore(dir, s)
	if err != nil {
		t.Fatal(err)
	}
	source := sourceFixture()
	source.Kind = "document"
	mime := "application/pdf"
	source.MIMEType = &mime
	source, err = blobs.Capture(context.Background(), source, bytes.NewReader(data), BlobCheck{Size: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	in, err := extraction.OriginalPDFReceiptInput(source, data)
	if err != nil {
		t.Fatal(err)
	}
	return source.ID, in
}

func TestPDFResultsPersistReopenLastUsefulAndAppendOnly(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	sourceID, in := storedPDFFixture(t, s, dir, pdffixture.Text())
	original, _ := s.Source(ctx, sourceID)
	a, err := s.BeginReceiptAttempt(ctx, sourceID, "pdf-useful")
	if err != nil {
		t.Fatal(err)
	}
	row := strings.Replace(receiptRow, `"image_index":1`, `"image_index":null`, 1)
	r := receiptResultFixture(t, in, `"merchant":null,"date":null,"total":"1.2000","currency":null`, row, false, 200, "end_turn")
	before, err := s.FinishReceiptAttempt(ctx, a.ID, r)
	if err != nil {
		t.Fatal(err)
	}
	if !before.Result.Useful() || before.Result.Rows[0].Evidence != nil || before.Result.Provenance.Document == nil || len(before.Result.Provenance.Images) != 0 || before.Result.Provenance.Coverage != (haiku.Coverage{}) {
		t.Fatal("stored PDF has fabricated evidence")
	}
	if _, err = s.FinishReceiptAttempt(ctx, a.ID, r); err != nil {
		t.Fatal("not idempotent", err)
	}
	var attemptIDs []int64
	for i, tc := range []struct {
		status   int
		stop     string
		complete bool
	}{
		{200, "end_turn", true}, {200, "end_turn", false}, {400, "end_turn", true}, {401, "end_turn", true}, {429, "end_turn", true}, {200, "refusal", true}, {200, "max_tokens", true},
	} {
		next, err := s.BeginReceiptAttempt(ctx, sourceID, fmt.Sprintf("pdf-later-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		attemptIDs = append(attemptIDs, next.ID)
		failed := receiptResultFixture(t, in, receiptNulls, "", tc.complete, tc.status, tc.stop)
		if _, err = s.FinishReceiptAttempt(ctx, next.ID, failed); err != nil {
			t.Fatal(err)
		}
		active, err := s.ActiveReceiptResult(ctx, sourceID)
		if err != nil || active.Attempt.ID != a.ID {
			t.Fatal("failure/empty erased useful result", err)
		}
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, dir)
	after, err := s.ReceiptResult(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := json.Marshal(before)
	b2, _ := json.Marshal(after)
	if !bytes.Equal(b1, b2) || *after.Result.Headers.Total != "1.2000" || after.Result.Headers.Currency != nil || after.Result.ValidateWrite() == nil {
		t.Fatal("PDF evidence/hash/read seal changed")
	}
	for _, id := range attemptIDs {
		record, err := s.ReceiptResult(ctx, id)
		if err != nil || record.Result.Provenance.Document == nil || record.Result.Useful() {
			t.Fatal("failure/empty evidence lost", err)
		}
	}
	gotOriginal, _ := s.Source(ctx, sourceID)
	if !reflect.DeepEqual(original, gotOriginal) {
		t.Fatal("original modified")
	}
	execReject(t, s, `UPDATE receipt_results SET result_json='{}' WHERE attempt_id=?`, a.ID)
	execReject(t, s, `DELETE FROM receipt_results WHERE attempt_id=?`, a.ID)
	execReject(t, s, `UPDATE receipt_attempts SET reference_date='2000-01-01' WHERE id=?`, a.ID)
	changed := r
	changed.Status = "empty"
	if _, err = s.FinishReceiptAttempt(ctx, a.ID, changed); err == nil {
		t.Fatal("tampered seal accepted")
	}
}

func TestPDFStorageStrictBindingAndContractDispatch(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	sourceID, in := storedPDFFixture(t, s, dir, pdffixture.Scanned())
	a, err := s.BeginReceiptAttempt(ctx, sourceID, "pdf-binding")
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*haiku.Input){
		func(in *haiku.Input) { in.SourceSHA256 = strings.Repeat("f", 64) },
		func(in *haiku.Input) { in.ReferenceDate = "2020-01-01" },
		func(in *haiku.Input) { in.PreprocessorVersion = "unknown-input-v1" },
		func(in *haiku.Input) { in.Document.Bytes = pdffixture.Text() },
		func(in *haiku.Input) { in.Document = nil },
	} {
		bad := in
		doc := *in.Document
		bad.Document = &doc
		change(&bad)
		r := receiptResultFixture(t, bad, receiptNulls, "", true, 200, "end_turn")
		if _, err := s.FinishReceiptAttempt(ctx, a.ID, r); err == nil {
			t.Fatal("wrong source/reference/contract accepted")
		}
	}
	// A sealed photo operation for the same PDF bytes remains the historical
	// unsupported path; the document contract cannot be smuggled into it.
	photo, err := extraction.OriginalReceiptInput(mustSource(t, s, sourceID), in.Document.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	legacy := receiptResultFixture(t, photo, receiptNulls, "", true, 200, "end_turn")
	if legacy.Status != "unsupported" || legacy.PDFRejection != nil || legacy.Provenance.Document != nil {
		t.Fatal("legacy photo behavior changed")
	}
	if _, err = s.FinishReceiptAttempt(ctx, a.ID, legacy); err != nil {
		t.Fatal("legacy contract no longer readable/writable", err)
	}
	// Mutation of either new field invalidates the same write seal.
	a, err = s.BeginReceiptAttempt(ctx, sourceID, "pdf-seal")
	if err != nil {
		t.Fatal(err)
	}
	r := receiptResultFixture(t, in, receiptNulls, "", true, 200, "end_turn")
	for _, change := range []func(*haiku.ReceiptResult){
		func(r *haiku.ReceiptResult) { r.Provenance.SchemaVersion = "unknown-pdf-v2" },
		func(r *haiku.ReceiptResult) { r.Provenance.PromptVersion = haiku.ReceiptPromptVersion },
		func(r *haiku.ReceiptResult) {
			r.PDFRejection = &haiku.PDFInputRejection{Reason: haiku.PDFRejectInvalidDocument}
		},
		func(r *haiku.ReceiptResult) {
			d := *r.Provenance.Document
			d.WholeOriginalIncluded = false
			r.Provenance.Document = &d
		},
	} {
		bad := r
		change(&bad)
		if _, err := s.FinishReceiptAttempt(ctx, a.ID, bad); err == nil {
			t.Fatal("modified sealed PDF accepted")
		}
	}
	if _, err = s.FinishReceiptAttempt(ctx, a.ID, r); err != nil {
		t.Fatal(err)
	}
}

func mustSource(t *testing.T, s *Store, id int64) contracts.Source {
	t.Helper()
	source, err := s.Source(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return source
}

func TestPDFLocalRejectionRetainsOriginalBinding(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	data := bytes.Repeat([]byte("x"), 20_000_001)
	sourceID, in := storedPDFFixture(t, s, dir, data)
	a, err := s.BeginReceiptAttempt(ctx, sourceID, "pdf-local-limit")
	if err != nil {
		t.Fatal(err)
	}
	r := receiptResultFixture(t, in, receiptNulls, "", true, 200, "end_turn")
	if r.Status != "unsupported" || r.PDFRejection == nil || r.PDFRejection.Reason != haiku.PDFRejectRequestSize || r.Provenance.Document.WholeOriginalIncluded || r.RawRequest != nil || r.Failure == nil || r.Failure.Retryable || r.Useful() {
		t.Fatal("invalid rejection contract")
	}
	if _, err = s.FinishReceiptAttempt(ctx, a.ID, r); err != nil {
		t.Fatal("local rejection not persistable", err)
	}
	other, err := s.BeginReceiptAttempt(ctx, sourceID, "pdf-local-wrong")
	if err != nil {
		t.Fatal(err)
	}
	wrong := in
	d := *in.Document
	wrong.Document = &d
	wrong.Document.Bytes = append([]byte(nil), data...)
	wrong.Document.Bytes[0] = 'y'
	wrong.SourceSHA256 = hashReceipt(wrong.Document.Bytes)
	r = receiptResultFixture(t, wrong, receiptNulls, "", true, 200, "end_turn")
	if r.PDFRejection == nil {
		t.Fatal("fixture should isolate rejected source binding")
	}
	if _, err = s.FinishReceiptAttempt(ctx, other.ID, r); err == nil {
		t.Fatal("rejected result bypassed original hash binding")
	}
	// Same declared source hash, altered bytes: programmer error, never guidance.
	wrong.SourceSHA256 = in.SourceSHA256
	r = receiptResultFixture(t, wrong, receiptNulls, "", true, 200, "end_turn")
	if r.PDFRejection != nil {
		t.Fatal("mismatched bytes became invalid-PDF guidance")
	}
	if _, err = s.FinishReceiptAttempt(ctx, other.ID, r); err == nil {
		t.Fatal("local error bypassed actual document hash")
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, dir)
	stored, err := s.ReceiptResult(ctx, a.ID)
	if err != nil || stored.Result.PDFRejection == nil || stored.Result.Provenance.Document.SHA256 != in.SourceSHA256 || stored.Result.Provenance.Document.WholeOriginalIncluded {
		t.Fatal("rejected original binding lost on reopen", err)
	}
}
