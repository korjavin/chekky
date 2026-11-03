package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/korjavin/chekky/internal/spend"
)

func TestSpendReopenPreservesSignedEvidenceAndOldAttempts(t *testing.T) {
	for _, tc := range []struct {
		raw, signed, amount string
		normalized          bool
	}{
		{`"-33.8500"`, "-33.8500", "33.8500", true},
		{`"33.8500"`, "33.8500", "33.8500", false},
		{`"-0.00"`, "-0.00", "0.00", true}, {`"0.000000"`, "0.000000", "0.000000", false},
		{"null", "", "", false}, {`"+33.85"`, "", "", false}, {`"NaN"`, "", "", false},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			s := openTest(t, dir)
			sourceID, in := storedReceiptFixture(t, s, dir)
			source, err := s.Source(ctx, sourceID)
			if err != nil {
				t.Fatal(err)
			}
			a, err := s.BeginReceiptAttempt(ctx, sourceID, "signed-header")
			if err != nil {
				t.Fatal(err)
			}
			rows := `{"ordinal":1,"image_index":1,"name":"Discount","quantity":"-1.00","unit_price":"2.000","line_total":"-2.000","category":"other"}`
			result := receiptResultFixture(t, in, `"merchant":null,"date":null,"total":`+tc.raw+`,"currency":null`, rows, false, 200, "end_turn")
			before, err := s.FinishReceiptAttempt(ctx, a.ID, result)
			if err != nil {
				t.Fatal(err)
			}
			// Pin the persisted evidence directly to the signed adapter output,
			// not a projected or newly serialized summary.
			encoded, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			type evidence struct {
				Total, Currency                  *string
				Raw, JSON                        []byte
				RawHash, RequestHash, ResultHash string
			}
			readEvidence := func() evidence {
				var e evidence
				if err := s.db.QueryRow(`SELECT total,currency,raw_response,result_json,raw_response_sha256,raw_request_sha256,result_sha256 FROM receipt_results WHERE attempt_id=?`, a.ID).Scan(&e.Total, &e.Currency, &e.Raw, &e.JSON, &e.RawHash, &e.RequestHash, &e.ResultHash); err != nil {
					t.Fatal(err)
				}
				return e
			}
			original := readEvidence()
			if !bytes.Equal(original.JSON, encoded) || !bytes.Equal(original.Raw, result.RawResponse) || original.RawHash != hashReceipt(result.RawResponse) || original.RequestHash != hashReceipt(result.RawRequest) || original.ResultHash != hashReceipt(encoded) || original.Currency != nil {
				t.Fatal("persisted signed/raw/hash evidence differs from adapter")
			}
			if (original.Total == nil) != (tc.signed == "") || (original.Total != nil && *original.Total != tc.signed) {
				t.Fatal("SQL total altered or fabricated")
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = openTest(t, dir)
			after, err := s.ReceiptResult(ctx, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			beforeJSON, _ := json.Marshal(before)
			afterJSON, _ := json.Marshal(after)
			if !bytes.Equal(beforeJSON, afterJSON) || !reflect.DeepEqual(original, readEvidence()) {
				t.Fatal("reopen changed raw/request/result/hash evidence")
			}
			if tc.amount == "" {
				if after.Summary.EffectiveSpend != nil || after.Summary.Headers.Total != nil {
					t.Fatal("absent/rejected header fabricated spend")
				}
			} else if after.Summary.EffectiveSpend == nil || *after.Summary.EffectiveSpend != (spend.Effective{Amount: tc.amount, SignNormalized: tc.normalized}) || *after.Summary.Headers.Total != tc.signed {
				t.Fatal("reopen lost spend/provenance or extracted sign")
			}
			if *after.Result.Rows[0].Quantity != "-1.00" || *after.Result.Rows[0].UnitPrice != "2.000" || *after.Result.Rows[0].LineTotal != "-2.000" || !reflect.DeepEqual(after.Result.Provenance, result.Provenance) {
				t.Fatal("signed items or source/version provenance changed")
			}
			// New extraction is a new immutable attempt, never a rewrite of the
			// previous signed result (even when the effective magnitude agrees).
			later, err := s.BeginReceiptAttempt(ctx, sourceID, "later-positive")
			if err != nil {
				t.Fatal(err)
			}
			positive := receiptResultFixture(t, in, `"merchant":null,"date":null,"total":"33.8500","currency":"USD"`, "", false, 200, "end_turn")
			if _, err := s.FinishReceiptAttempt(ctx, later.ID, positive); err != nil {
				t.Fatal(err)
			}
			active, err := s.ActiveReceiptResult(ctx, sourceID)
			if err != nil || active.Attempt.ID != later.ID || active.Summary.EffectiveSpend == nil || active.Summary.EffectiveSpend.SignNormalized {
				t.Fatal("later attempt lost separate interpretation", err)
			}
			old, err := s.ReceiptResult(ctx, a.ID)
			if err != nil || !reflect.DeepEqual(after, old) || !reflect.DeepEqual(original, readEvidence()) {
				t.Fatal("later attempt rewrote old evidence", err)
			}
			gotSource, err := s.Source(ctx, sourceID)
			if err != nil || !reflect.DeepEqual(source, gotSource) {
				t.Fatal("source evidence changed", err)
			}
		})
	}
}
