package haiku

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func testInput() Input {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 8, 8)))
	return Input{SourceSHA256: strings.Repeat("a", 64), ReferenceDate: "2026-11-02", PreprocessorVersion: "synthetic-v1", Coverage: Coverage{ExpectedImages: 1, Complete: true}, Images: []Image{{Bytes: b.Bytes(), MediaType: "image/png", Page: 1, Tile: 1}}}
}

const syntheticRow = `{"ordinal":1,"image_index":1,"name":"Apples","quantity":"0.500","unit_price":"2.40","line_total":"1.20","category":"groceries"}`

func payload(rows string, complete bool) string {
	if complete {
		return `{"complete":true,"rows":[` + rows + `]}`
	}
	return `{"complete":false,"rows":[` + rows + `]}`
}

// Envelope matches the primary API reference, version 2026-10-21:
// https://platform.claude.com/docs/en/api/http/messages/create
// Refusal/max_tokens behavior:
// https://platform.claude.com/docs/en/build-with-claude/structured-outputs
func response(text, stop string) string {
	b, _ := json.Marshal(map[string]any{"id": "msg_synthetic", "type": "message", "role": "assistant", "model": Model, "content": []any{map[string]any{"type": "text", "text": text}}, "stop_reason": stop, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 100, "output_tokens": 80, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens_details": map[string]any{"thinking_tokens": 0}}})
	return string(b)
}
func clientFor(t *testing.T, body string, status int) *Client {
	t.Helper()
	c, e := New(Options{APIKey: "test-secret", Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Request-Id": []string{"req_synthetic"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})})
	if e != nil {
		t.Fatal(e)
	}
	return c
}

func TestRequestAndSafeRows(t *testing.T) {
	rows := syntheticRow + `,` + strings.ReplaceAll(syntheticRow, `"ordinal":1`, `"ordinal":2`) + `,` + `{"ordinal":3,"image_index":null,"name":"Discount","quantity":null,"unit_price":null,"line_total":"-0.20","category":"unexpected"},` + `{"ordinal":4,"image_index":1,"name":"Pfand","quantity":null,"unit_price":null,"line_total":"0.25","category":"other"}`
	c, e := New(Options{APIKey: "test-secret", Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != endpoint || req.Method != "POST" || req.Header.Get("Authorization") != "Bearer test-secret" || req.Header.Get("anthropic-version") != APIVersion {
			t.Error("wrong API contract")
		}
		b, _ := io.ReadAll(req.Body)
		var request map[string]json.RawMessage
		if json.Unmarshal(b, &request) != nil {
			t.Fatal("invalid request")
		}
		for _, forbidden := range []string{"tools", "temperature", "output_format", "top_p"} {
			if _, ok := request[forbidden]; ok {
				t.Errorf("unexpected %s", forbidden)
			}
		}
		if !bytes.Contains(request["output_config"], []byte(`"json_schema"`)) || !bytes.Contains(request["messages"], []byte(`"base64"`)) {
			t.Error("missing structured format or images")
		}
		if bytes.Contains(b, []byte("test-secret")) {
			t.Error("credential in body")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(response(payload(rows, true), "end_turn")))}, nil
	})})
	if e != nil {
		t.Fatal(e)
	}
	r, e := c.Extract(context.Background(), testInput())
	if e != nil || !r.Activatable() || len(r.Rows) != 4 {
		t.Fatalf("status=%s error=%v rows=%d", r.Status, e, len(r.Rows))
	}
	if *r.Rows[0].Quantity != "0.500" || *r.Rows[0].UnitPrice != "2.40" || *r.Rows[0].LineTotal != "1.20" || r.Rows[1].Ordinal != 2 {
		t.Fatal("lost decimal precision or identical occurrence")
	}
	if r.Rows[2].Quantity != nil || r.Rows[2].UnitPrice != nil || *r.Rows[2].LineTotal != "-0.20" || r.Rows[2].Category != "other" || r.Rows[2].RawCategory != "unexpected" || r.CategoryFallbacks != 1 {
		t.Fatal("fabrication or missing fallback provenance")
	}
	if r.Provenance.Images[0].SHA256 == "" || r.Provenance.PromptSHA256 == "" || r.Provenance.SchemaSHA256 == "" || r.Provenance.FinishedAt.IsZero() || len(r.RawRequest) == 0 || len(r.RawResponse) == 0 {
		t.Fatal("missing private provenance")
	}
}

func TestCapturedSyntheticEnvelope(t *testing.T) {
	b, e := os.ReadFile("testdata/message-synthetic.json")
	if e != nil {
		t.Fatal(e)
	}
	r, e := clientFor(t, string(b), 200).Extract(context.Background(), testInput())
	if e != nil || !r.Activatable() || len(r.Rows) != 1 || r.Usage.InputTokens != 100 || r.Usage.OutputTokens != 80 {
		t.Fatalf("captured envelope: %s %v", r.Status, e)
	}
	// stop_details refusal also wins when an envelope says end_turn.
	refusal := strings.Replace(string(b), `"stop_details": null`, `"stop_details": {"type":"refusal"}`, 1)
	r, e = clientFor(t, refusal, 200).Extract(context.Background(), testInput())
	if e == nil || r.Failure.Code != "refusal" || len(r.Rows) != 0 {
		t.Fatal("ignored refusal details")
	}
	truncated := strings.Replace(string(b), `"stop_reason": "end_turn"`, `"stop_reason": "max_tokens"`, 1)
	r, e = clientFor(t, truncated, 200).Extract(context.Background(), testInput())
	if e == nil || r.Failure.Code != "truncated" || r.Usage.OutputTokens != 80 {
		t.Fatal("truncation lost or usage discarded")
	}
}
func TestContractFailures(t *testing.T) {
	tests := []struct{ name, body, stop, code string }{
		{"truncated_valid", payload(syntheticRow, true), "max_tokens", "truncated"},
		{"truncated_json", `{"rows":[`, "max_tokens", "truncated"},
		{"refused", "I cannot comply", "refusal", "refusal"},
		{"other_stop", payload(syntheticRow, true), "stop_sequence", "incomplete_stop"},
		{"malformed", `{"rows":`, "end_turn", "item_contract"},
		{"header", `{"complete":true,"rows":[],"total":"1.00"}`, "end_turn", "item_contract"},
		{"missing_complete", `{"rows":[]}`, "end_turn", "item_contract"},
		{"null_rows", `{"complete":true,"rows":null}`, "end_turn", "item_contract"},
		{"duplicate", `{"complete":false,"complete":true,"rows":[]}`, "end_turn", "item_contract"},
		{"case_duplicate", `{"complete":false,"Complete":true,"rows":[` + syntheticRow + `]}`, "end_turn", "item_contract"},
		{"nonexact_payload_key", `{"Complete":true,"rows":[` + syntheticRow + `]}`, "end_turn", "item_contract"},
		{"trailing", payload(syntheticRow, true) + `{}`, "end_turn", "item_contract"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, e := clientFor(t, response(tt.body, tt.stop), 200).Extract(context.Background(), testInput())
			if e == nil || r.Failure == nil || r.Failure.Code != tt.code || r.Status != "error" || len(r.Rows) != 0 || r.Activatable() {
				t.Fatalf("wrong failure: %s %v", r.Status, e)
			}
		})
	}
}

func TestEnvelopeCaseAliasesCannotOverrideFailure(t *testing.T) {
	for _, key := range []string{"Stop_reason", "ſtop_reason"} {
		body := strings.Replace(response(payload(syntheticRow, true), "refusal"), `"stop_reason":"refusal"`, `"stop_reason":"refusal","`+key+`":"end_turn"`, 1)
		r, e := clientFor(t, body, 200).Extract(context.Background(), testInput())
		if e == nil || r.Activatable() || r.Failure.Code != "response_json" {
			t.Fatalf("case alias escaped guard: %s %v", key, e)
		}
	}
	if foldedKey("input_tokens") != foldedKey("input_toKens") {
		t.Fatal("Kelvin case folding differs from decoder")
	}
}
func TestQuarantineAndPartial(t *testing.T) {
	for _, bad := range []string{
		strings.Replace(syntheticRow, `"0.500"`, `0.5`, 1), strings.Replace(syntheticRow, `"0.500"`, `"1e3"`, 1), strings.Replace(syntheticRow, `"2.40"`, `"1,20"`, 1), strings.Replace(syntheticRow, `"2.40"`, `"1000000000000"`, 1), strings.Replace(syntheticRow, `"0.500"`, `"0.1234567"`, 1), strings.Replace(syntheticRow, `"ordinal":1`, `"ordinal":0`, 1), strings.Replace(syntheticRow, `"image_index":1`, `"image_index":2`, 1), strings.Replace(syntheticRow, `"Apples"`, `null`, 1), strings.Replace(syntheticRow, `"quantity":"0.500",`, "", 1), strings.Replace(syntheticRow, `"category":"groceries"`, `"category":null`, 1),
	} {
		valid := strings.Replace(syntheticRow, `"ordinal":1`, `"ordinal":2`, 1)
		r, e := clientFor(t, response(payload(bad+`,`+valid, true), "end_turn"), 200).Extract(context.Background(), testInput())
		if e != nil || r.Status != "partial" || r.CandidateRows != 2 || len(r.Rejected) != 1 || len(r.Rows) != 1 || r.Rows[0].Ordinal != 2 || r.Activatable() {
			t.Fatalf("unsafe quarantine: %s %v", r.Status, e)
		}
	}
	for _, complete := range []bool{true, false} {
		in := testInput()
		in.Coverage.Complete = complete
		r, e := clientFor(t, response(payload(syntheticRow, false), "end_turn"), 200).Extract(context.Background(), in)
		if e != nil || r.Status != "partial" {
			t.Fatal("partial lost")
		}
	}
	r, e := clientFor(t, response(payload("", true), "end_turn"), 200).Extract(context.Background(), testInput())
	if e != nil || r.Status != "empty" || r.Activatable() {
		t.Fatal("empty became complete")
	}
}
func TestBoundedHTTPAndPrivacy(t *testing.T) {
	for _, status := range []int{302, 400, 401, 402, 403, 404, 413, 429, 500, 529} {
		r, e := clientFor(t, `{"type":"error","error":{"message":"test-secret PRIVATE RECEIPT"}}`, status).Extract(context.Background(), testInput())
		if e == nil || strings.Contains(e.Error(), "secret") || strings.Contains(e.Error(), "PRIVATE") || bytes.Contains(r.RawResponse, []byte("test-secret")) || len(r.RawRequest) == 0 {
			t.Fatal("provider failure leaked or lost evidence")
		}
		if r.Failure.Retryable != (status == 429 || status >= 500) {
			t.Fatal("retry classification")
		}
	}
	c, _ := New(Options{APIKey: "test-secret", Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("test-secret PRIVATE RECEIPT https://secret")
	})})
	_, e := c.Extract(context.Background(), testInput())
	if e.Error() != "haiku: transport" {
		t.Fatal("transport error leaked")
	}
	r, e := clientFor(t, strings.Repeat("x", maxResponseBytes+1), 200).Extract(context.Background(), testInput())
	if e == nil || !r.Provenance.ResponseClipped || r.Failure.Code != "response_limit" {
		t.Fatal("unbounded response")
	}
	c = clientFor(t, response(payload(syntheticRow, true), "end_turn"), 200)
	c.rows = 1
	r, e = c.Extract(context.Background(), testInput())
	if e != nil || !r.Activatable() {
		t.Fatal("bounded valid row rejected")
	}
	c = clientFor(t, response(payload(syntheticRow+`,`+strings.Replace(syntheticRow, `"ordinal":1`, `"ordinal":2`, 1), true), "end_turn"), 200)
	c.rows = 1
	r, e = c.Extract(context.Background(), testInput())
	if e == nil || r.Activatable() {
		t.Fatal("row overflow silently completed")
	}
}
func TestInputAndDeadline(t *testing.T) {
	c, _ := New(Options{APIKey: "test-secret", Timeout: time.Second, Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, e := c.Extract(ctx, testInput())
	if e == nil {
		t.Fatal("cancellation lost")
	}
	for _, mutate := range []func(*Input){func(i *Input) { i.Coverage.ExpectedImages = 0 }, func(i *Input) { i.Images[0].Page = 0 }, func(i *Input) { i.Images[0].Bytes = []byte("not image") }, func(i *Input) { i.Images[0].MediaType = "image/jpeg" }, func(i *Input) { i.SourceSHA256 = "" }, func(i *Input) { i.ReferenceDate = "bad" }, func(i *Input) { i.Images = append(i.Images, i.Images[0]); i.Coverage.ExpectedImages = 2 }} {
		in := testInput()
		mutate(&in)
		r, e := c.Extract(context.Background(), in)
		if e == nil || !strings.HasPrefix(r.Failure.Code, "input_") || len(r.RawRequest) > 0 {
			t.Fatal("bad input reached network")
		}
	}
}
