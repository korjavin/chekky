package haiku

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
)

func receiptPayload(headers, rows string, complete bool) string {
	b, _ := json.Marshal(complete)
	return `{"complete":` + string(b) + `,` + headers + `,"rows":[` + rows + `]}`
}

const nullHeaders = `"merchant":null,"date":null,"total":null,"currency":null`
const fullHeaders = `"merchant":"Synthetic Shop","date":"2026-11-02","total":"12.300","currency":"EUR"`

func TestReceiptOneCallAndVersionIsolation(t *testing.T) {
	calls := 0
	in := testInput()
	c, err := New(Options{APIKey: "synthetic-only", Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		b, _ := io.ReadAll(req.Body)
		var body map[string]json.RawMessage
		if json.Unmarshal(b, &body) != nil || !bytes.Equal(body["model"], []byte(`"`+Model+`"`)) {
			t.Fatal("wrong request")
		}
		if !bytes.Contains(body["output_config"], []byte(`"merchant"`)) || !bytes.Contains(body["output_config"], []byte(`"rows"`)) || !bytes.Contains(body["messages"], []byte(`"image"`)) {
			t.Fatal("headers and items must share one call")
		}
		if req.Header.Get("anthropic-version") != APIVersion || req.Header.Get("Authorization") != "Bearer synthetic-only" || body["tools"] != nil {
			t.Fatal("unsafe request")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(response(receiptPayload(fullHeaders, syntheticRow, true), "end_turn")))}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	r, err := c.ExtractReceipt(context.Background(), in)
	if err != nil || calls != 1 || !r.Useful() || r.Status != "useful" || !r.StructuralValid || *r.Headers.Total != "12.300" || len(r.Rows) != 1 {
		t.Fatalf("one-call contract: %s %v calls=%d", r.Status, err, calls)
	}
	if r.ValidateWrite() != nil || r.Provenance.SchemaVersion != ReceiptSchemaVersion || r.Provenance.PromptVersion != ReceiptPromptVersion || r.Provenance.SchemaSHA256 == digest(schema()) || r.Provenance.PromptSHA256 == digest([]byte(prompt)) {
		t.Fatal("version/write boundary lost")
	}
	*r.Headers.Total = "999.00"
	if r.ValidateWrite() == nil {
		t.Fatal("edited result accepted")
	}
	// Historical schema still rejects full-receipt fields.
	old, err := clientFor(t, response(receiptPayload(fullHeaders, syntheticRow, true), "end_turn"), 200).Extract(context.Background(), in)
	if err == nil || old.Failure.Code != "item_contract" {
		t.Fatal("old contract silently extended")
	}
}

func TestReceiptPartialUnknownQuarantineAndDuplicates(t *testing.T) {
	for _, tc := range []struct {
		name, headers, rows string
		complete, useful    bool
		status              string
	}{
		{"headers", fullHeaders, "", false, true, "useful"},
		{"items", nullHeaders, syntheticRow, false, true, "useful"},
		{"amount_no_currency", strings.Replace(nullHeaders, `"total":null`, `"total":"0.00"`, 1), "", true, true, "useful"},
		{"currency_no_amount", strings.Replace(nullHeaders, `"currency":null`, `"currency":"TRY"`, 1), "", true, false, "empty"},
		{"empty", nullHeaders, "", true, false, "empty"},
		{"incomplete_empty", nullHeaders, "", false, false, "partial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, e := clientFor(t, response(receiptPayload(tc.headers, tc.rows, tc.complete), "end_turn"), 200).ExtractReceipt(context.Background(), testInput())
			if e != nil || r.Useful() != tc.useful || r.Status != tc.status || !r.StructuralValid || r.ReportedComplete != tc.complete || r.Quality != "machine_prediction_unverified" {
				t.Fatalf("%s %v", r.Status, e)
			}
			if tc.name == "items" && (r.Headers.Total != nil || r.Headers.Currency != nil) {
				t.Fatal("fabricated headers")
			}
		})
	}
	rows := syntheticRow + `,` + strings.Replace(syntheticRow, `"ordinal":1`, `"ordinal":2`, 1) + `,` + strings.ReplaceAll(strings.Replace(syntheticRow, `"ordinal":1`, `"ordinal":3`, 1), `"quantity":"0.500"`, `"quantity":"1e2"`) + `,` + strings.ReplaceAll(strings.Replace(syntheticRow, `"ordinal":1`, `"ordinal":4`, 1), `"groceries"`, `"bogus"`)
	h := `"merchant":"Shop","date":"2026-02-30","total":12.3,"currency":"€"`
	r, e := clientFor(t, response(receiptPayload(h, rows, true), "end_turn"), 200).ExtractReceipt(context.Background(), testInput())
	if e != nil || !r.Useful() || len(r.Rows) != 3 || r.Rows[1].Ordinal != 2 || r.Rows[2].Ordinal != 4 || len(r.Rejected) != 1 || len(r.RejectedHeaders) != 3 || r.Headers.Date != nil || r.Headers.Total != nil || r.Headers.Currency != nil || r.Rows[2].Category != "other" || r.Rows[2].RawCategory != "bogus" {
		t.Fatalf("quarantine lost: %v", e)
	}
	if r.Rejected[0].Code != "row_decimal" || len(r.RejectedHeaders[0].Raw) == 0 {
		t.Fatal("quarantine evidence lost")
	}
	in := testInput()
	in.Coverage.Complete = false
	r, e = clientFor(t, response(receiptPayload(fullHeaders, "", true), "end_turn"), 200).ExtractReceipt(context.Background(), in)
	if e != nil || !r.Useful() || !r.ReportedComplete || r.Provenance.Coverage.Complete {
		t.Fatal("coverage and model flag conflated")
	}
}

func TestReceiptContractAndProviderFailures(t *testing.T) {
	valid := receiptPayload(fullHeaders, syntheticRow, true)
	for _, tc := range []struct {
		name, body, stop, code string
		status                 int
	}{
		{"refusal", valid, "refusal", "refusal", 200},
		{"truncation", valid, "max_tokens", "truncated", 200},
		{"auth", `{"error":"synthetic"}`, "", "http_auth", 401},
		{"outage", `{"error":"synthetic"}`, "", "http_rate_limit", 429},
		{"schema", `{"complete":true,"rows":[]}`, "end_turn", "receipt_contract", 200},
		{"alias", strings.Replace(valid, `"merchant":`, `"Merchant":`, 1), "end_turn", "receipt_contract", 200},
		{"duplicate", strings.Replace(valid, `"merchant":`, `"Merchant":null,"merchant":`, 1), "end_turn", "receipt_contract", 200},
		{"depth", `{"rows":` + strings.Repeat("[", 100_000), "end_turn", "receipt_contract", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if tc.status == 200 {
				body = response(body, tc.stop)
			}
			r, e := clientFor(t, body, tc.status).ExtractReceipt(context.Background(), testInput())
			if e == nil || r.Failure == nil || r.Failure.Code != tc.code || r.Useful() || r.Headers.Merchant != nil || len(r.Rows) > 0 || r.StructuralValid || r.ValidateWrite() != nil {
				t.Fatalf("unsafe failure: %s %v", r.Status, e)
			}
		})
	}
	for _, media := range []string{"application/pdf", "image/webp"} {
		in := testInput()
		in.Images[0].MediaType = media
		r, e := clientFor(t, "must not be called", 200).ExtractReceipt(context.Background(), in)
		if e == nil || r.Status != "unsupported" || r.Useful() || r.RawRequest != nil {
			t.Fatal("unsupported input reached provider")
		}
	}
}

func TestReceiptFixture(t *testing.T) {
	b, e := os.ReadFile("testdata/receipt-synthetic.json")
	if e != nil {
		t.Fatal(e)
	}
	r, e := clientFor(t, string(b), 200).ExtractReceipt(context.Background(), testInput())
	if e != nil || !r.Useful() || r.Headers.Total == nil || len(r.Rows) == 0 {
		t.Fatalf("synthetic fixture %v", e)
	}
}
