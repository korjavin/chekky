package extraction

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/png"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/currency"
	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/spend"
)

func TestOriginalReceiptInput(t *testing.T) {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 8, 8)))
	data := b.Bytes()
	sum := sha256.Sum256(data)
	h := hex.EncodeToString(sum[:])
	size := int64(len(data))
	s := contracts.Source{ID: 1, Status: "stored", SHA256: &h, ByteSize: &size, ReceivedAt: time.Date(2026, 7, 1, 22, 30, 0, 0, time.UTC)}
	in, e := OriginalReceiptInput(s, data)
	if e != nil || in.ReferenceDate != "2026-07-02" || in.Images[0].MediaType != "image/png" || !bytes.Equal(data, in.Images[0].Bytes) || in.PreprocessorVersion != OriginalPreprocessorVersion {
		t.Fatal("original binding/date lost")
	}
	data[0] ^= 1
	if _, e = OriginalReceiptInput(s, data); e == nil {
		t.Fatal("changed original accepted")
	}
	data[0] ^= 1 // Restore matching bytes so this case isolates the status guard.
	s.Status = "pending"
	if _, e = OriginalReceiptInput(s, data); e == nil || e.Error() != "stored_original_required" {
		t.Fatalf("pending original must require stored status: %v", e)
	}
}

func TestSummaryEffectiveCurrencyPreservesEvidenceAndUsefulness(t *testing.T) {
	for _, code := range []string{"", "EUR", "USD", "GBP", "eur", "€", " EUR", "EURO"} {
		t.Run(code, func(t *testing.T) {
			total := "12.3000"
			r := haiku.ReceiptResult{Result: haiku.Result{Status: "useful"}, StructuralValid: true,
				Headers: haiku.ReceiptHeaders{Total: &total}}
			if code != "" {
				r.Headers.Currency = &code
			}
			s := SummarizeReceipt(r)
			want := currency.Effective{Code: "EUR", Provenance: currency.Defaulted}
			if code == "EUR" || code == "USD" || code == "GBP" {
				want = currency.Effective{Code: code, Provenance: currency.Extracted}
			}
			if !s.Useful || s.EffectiveCurrency == nil || *s.EffectiveCurrency != want || s.Headers.Currency != r.Headers.Currency || *s.Headers.Total != total {
				t.Fatalf("wrong derived currency or altered evidence: %+v", s)
			}
		})
	}
	for _, r := range []haiku.ReceiptResult{
		{Result: haiku.Result{Status: "empty"}, StructuralValid: true},
		{Result: haiku.Result{Status: "partial"}, StructuralValid: true},
		{Result: haiku.Result{Status: "unsupported"}},
		{Result: haiku.Result{Status: "error", Failure: &haiku.Failure{Code: "provider"}}},
	} {
		s := SummarizeReceipt(r)
		if s.Useful || s.EffectiveCurrency != nil || s.Headers.Total != nil || s.Headers.Date != nil || s.AcceptedItems != 0 {
			t.Fatal("default fabricated useful data")
		}
	}
	name := "Apples"
	for _, headers := range []haiku.ReceiptHeaders{{}, {Merchant: &name}} {
		r := haiku.ReceiptResult{Result: haiku.Result{Status: "useful"}, StructuralValid: true, Headers: headers}
		if headers.Merchant == nil {
			r.Rows = []haiku.Row{{Name: &name}}
		}
		s := SummarizeReceipt(r)
		if !s.Useful || s.EffectiveCurrency == nil || s.EffectiveCurrency.Provenance != currency.Defaulted || s.Headers.Total != nil || s.Headers.Currency != nil || s.Headers.Date != nil {
			t.Fatal("partial useful result or nullable evidence changed")
		}
	}
}

func TestTentativeCategoryCountsAndTies(t *testing.T) {
	r := haiku.ReceiptResult{Result: haiku.Result{Status: "useful", Rows: []haiku.Row{{Category: "groceries"}, {Category: "groceries"}, {Category: "other"}, {Category: "health"}}, Quality: "machine_prediction_unverified"}, StructuralValid: true}
	s := SummarizeReceipt(r)
	if s.AcceptedItems != 4 || s.TentativeCategory == nil || *s.TentativeCategory != "groceries" || !s.Useful || s.Headers.Currency != nil {
		t.Fatal("wrong compact outcome")
	}
	r.Rows = append(r.Rows, haiku.Row{Category: "health"})
	if SummarizeReceipt(r).TentativeCategory != nil {
		t.Fatal("invented dominant category in tie")
	}
	r.Rows = []haiku.Row{{Category: "other"}}
	if SummarizeReceipt(r).TentativeCategory != nil {
		t.Fatal("other counted as known category")
	}
}

func TestSummaryEffectiveSpendPreservesSignedEvidence(t *testing.T) {
	for _, tc := range []struct {
		total *string
		want  *spend.Effective
	}{
		{summaryTotal("-33.8500"), &spend.Effective{Amount: "33.8500", SignNormalized: true}},
		{summaryTotal("33.8500"), &spend.Effective{Amount: "33.8500"}},
		{summaryTotal("-0.00"), &spend.Effective{Amount: "0.00", SignNormalized: true}},
		{summaryTotal("0.0000"), &spend.Effective{Amount: "0.0000"}},
		{nil, nil}, {summaryTotal("+33.85"), nil}, {summaryTotal("NaN"), nil},
	} {
		name := "Discount"
		r := haiku.ReceiptResult{Result: haiku.Result{Rows: []haiku.Row{{Name: &name, LineTotal: summaryTotal("-1.200")}}}, StructuralValid: true, Headers: haiku.ReceiptHeaders{Total: tc.total}}
		s := SummarizeReceipt(r)
		if (s.EffectiveSpend == nil) != (tc.want == nil) || (tc.want != nil && *s.EffectiveSpend != *tc.want) || s.Headers.Total != tc.total || *r.Rows[0].LineTotal != "-1.200" {
			t.Fatal("projection or signed evidence changed")
		}
		// A valid scalar on a failed/unvalidated result grants no projection.
		r.StructuralValid = false
		if s = SummarizeReceipt(r); s.Useful || s.EffectiveSpend != nil {
			t.Fatal("projection invented useful data")
		}
	}
	for _, r := range []haiku.ReceiptResult{
		{Result: haiku.Result{Status: "empty"}, StructuralValid: true},
		{Result: haiku.Result{Status: "partial"}, StructuralValid: true},
		{Result: haiku.Result{Status: "unsupported"}},
		{Result: haiku.Result{Failure: &haiku.Failure{Code: "provider"}}, StructuralValid: true, Headers: haiku.ReceiptHeaders{Total: summaryTotal("-2.00")}},
	} {
		if s := SummarizeReceipt(r); s.Useful || s.EffectiveSpend != nil {
			t.Fatal("non-useful result acquired spend")
		}
	}
}

func summaryTotal(s string) *string { return &s }
