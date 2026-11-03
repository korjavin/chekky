package haiku

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/korjavin/chekky/internal/extraction/haiku/testdata/pdffixture"
)

func pdfInput(b []byte) Input {
	return Input{SourceSHA256: digest(b), ReferenceDate: "2026-11-03", PreprocessorVersion: PDFOriginalInputVersion, Document: &Document{Bytes: b, MediaType: "application/pdf"}}
}

const pdfRow = `{"ordinal":1,"image_index":null,"name":"Apples","quantity":null,"unit_price":"2.000","line_total":null,"category":"groceries"}`

func TestPDFWholeOriginalOneNativeBlock(t *testing.T) {
	for name, data := range map[string][]byte{"text_multipage": pdffixture.Text(), "scanned_multipage": pdffixture.Scanned()} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			var sent []byte
			c, _ := New(Options{APIKey: "synthetic-only", Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				calls++
				sent, _ = io.ReadAll(req.Body)
				var wire struct {
					Model    string `json:"model"`
					Messages []struct {
						Content []struct {
							Type   string `json:"type"`
							Source struct {
								Type      string `json:"type"`
								MediaType string `json:"media_type"`
								Data      string `json:"data"`
							} `json:"source"`
						} `json:"content"`
					} `json:"messages"`
				}
				if json.Unmarshal(sent, &wire) != nil || wire.Model != Model || len(wire.Messages) != 1 || len(wire.Messages[0].Content) != 2 {
					t.Fatal("unexpected request")
				}
				block := wire.Messages[0].Content[0]
				decoded, err := base64.StdEncoding.DecodeString(block.Source.Data)
				if err != nil || block.Type != "document" || block.Source.Type != "base64" || block.Source.MediaType != "application/pdf" || !bytes.Equal(decoded, data) || digest(decoded) != digest(data) {
					t.Fatal("original replaced or split")
				}
				var keys map[string]json.RawMessage
				_ = json.Unmarshal(sent, &keys)
				if keys["tools"] != nil || bytes.Contains(sent, []byte(`"url"`)) || bytes.Contains(sent, []byte(`"file_id"`)) || bytes.Contains(sent, []byte(`"type":"image"`)) {
					t.Fatal("fetch/tools/images not allowed")
				}
				if !bytes.Contains(keys["output_config"], []byte(`"image_index":{"type":"null"}`)) {
					t.Fatal("PDF schema permits fake image index")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(response(receiptPayload(fullHeaders, pdfRow, true), "end_turn")))}, nil
			})})
			r, err := c.ExtractReceipt(context.Background(), pdfInput(data))
			if err != nil || calls != 1 || !r.Useful() || r.ValidateWrite() != nil || !bytes.Equal(sent, r.RawRequest) || r.PDFRejection != nil {
				t.Fatal("native extraction failed", err)
			}
			p := r.Provenance
			if p.Document == nil || p.Document.SHA256 != digest(data) || p.Document.ByteSize != int64(len(data)) || !p.Document.WholeOriginalIncluded || len(p.Images) != 0 || p.Coverage != (Coverage{}) {
				t.Fatal("fabricated image/page coverage")
			}
			if p.PromptVersion != PDFReceiptPromptVersion || p.SchemaVersion != PDFReceiptSchemaVersion || p.PreprocessorVersion != PDFOriginalInputVersion || p.ReferenceDate != "2026-11-03" || p.PromptSHA256 == digest([]byte(receiptPrompt)) || p.SchemaSHA256 == digest(receiptSchema()) {
				t.Fatal("wrong version/reference binding")
			}
			if len(r.Rows) != 1 || r.Rows[0].Evidence != nil || r.Rows[0].ImageIndex != nil || r.Rows[0].Quantity != nil || r.Rows[0].LineTotal != nil || *r.Rows[0].UnitPrice != "2.000" {
				t.Fatal("unknown/exact evidence changed")
			}
		})
	}
}

func TestPDFReceiptOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, headers, rows, status string
		complete                    bool
		useful                      bool
	}{
		{"full", fullHeaders, pdfRow, "useful", true, true},
		{"partial", nullHeaders, pdfRow, "useful", false, true},
		{"header_only", fullHeaders, "", "useful", false, true},
		{"empty", nullHeaders, "", "empty", true, false},
		{"unknown", nullHeaders, "", "partial", false, false},
		{"fabricated_image", nullHeaders, strings.Replace(pdfRow, `"image_index":null`, `"image_index":1`, 1), "partial", true, false},
		{"bad_header", strings.Replace(nullHeaders, `"total":null`, `"total":"1e3"`, 1), "", "partial", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := clientFor(t, response(receiptPayload(tc.headers, tc.rows, tc.complete), "end_turn"), 200).ExtractReceipt(context.Background(), pdfInput(pdffixture.Text()))
			if err != nil || r.Status != tc.status || r.Useful() != tc.useful || !r.StructuralValid || r.ReportedComplete != tc.complete || r.ValidateWrite() != nil {
				t.Fatalf("outcome %s: %s %v", tc.name, r.Status, err)
			}
			if tc.name == "fabricated_image" && (len(r.Rejected) != 1 || r.Rejected[0].Code != "row_evidence") {
				t.Fatal("invented page evidence accepted")
			}
		})
	}
}

func TestPDFNullNameCandidatesRetainQuarantine(t *testing.T) {
	// Sanitized synthetic shape of the observed smoke: two candidates with null
	// names/amounts, not a PDF image-index/schema failure. Unknown names remain
	// private quarantine evidence exactly as on the existing photo path.
	b, err := os.ReadFile("testdata/pdf-null-names-synthetic.json")
	if err != nil {
		t.Fatal(err)
	}
	r, err := clientFor(t, string(b), 200).ExtractReceipt(context.Background(), pdfInput(pdffixture.Text()))
	if err != nil || !r.Useful() || !r.StructuralValid || r.Status != "useful" || !r.ReportedComplete || r.CandidateRows != 2 || len(r.Rows) != 0 || len(r.Rejected) != 2 || r.PDFRejection != nil {
		t.Fatal("nullable-name smoke shape changed", err)
	}
	if !bytes.Equal(r.RawResponse, b) {
		t.Fatal("raw evidence changed")
	}
	for i, rejected := range r.Rejected {
		if rejected.Code != "row_name" || rejected.Position != i+1 {
			t.Fatal("different local contract failure")
		}
		var row map[string]any
		if json.Unmarshal(rejected.Raw, &row) != nil || row["name"] != nil || row["image_index"] != nil || row["quantity"] != nil || row["unit_price"] != nil || row["line_total"] != nil {
			t.Fatal("unknown fields or raw quarantine lost")
		}
	}
}

func TestPDFProgrammerErrorsAreNotInputRejections(t *testing.T) {
	for _, change := range []func(*Input){
		func(in *Input) { in.Images = testInput().Images },
		func(in *Input) { in.Document = nil },
		func(in *Input) { in.SourceSHA256 = strings.Repeat("f", 64) },
		func(in *Input) { in.ReferenceDate = "invalid" },
		func(in *Input) { in.PreprocessorVersion = OriginalPreprocessorVersion },
		func(in *Input) { in.Coverage.Complete = true },
		func(in *Input) { in.Document.MediaType = "image/png" },
		func(in *Input) { in.Document.Bytes = nil },
	} {
		in := pdfInput(pdffixture.Text())
		change(&in)
		c, _ := New(Options{APIKey: "synthetic-only", Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			t.Fatal("invalid provenance reached transport")
			return nil, nil
		})})
		r, err := c.ExtractReceipt(context.Background(), in)
		if err == nil || r.Status != "error" || r.Failure == nil || r.Failure.Retryable || r.PDFRejection != nil || r.RawRequest != nil || r.Useful() {
			t.Fatal("programmer error became user guidance")
		}
	}
	// Historical item operation cannot select the new contract implicitly.
	r, err := clientFor(t, "unused", 200).Extract(context.Background(), pdfInput(pdffixture.Text()))
	if err == nil || r.Failure.Code != "input_mode" || r.RawRequest != nil {
		t.Fatal("historical operation accepted PDF")
	}
}

func TestPDFOriginalSizeBoundary(t *testing.T) {
	for _, size := range []int{maxPDFOriginalBytes, maxPDFOriginalBytes + 1} {
		in := pdfInput(bytes.Repeat([]byte("x"), size))
		calls := 0
		c, _ := New(Options{APIKey: "synthetic-only", Transport: roundTrip(func(*http.Request) (*http.Response, error) { calls++; return nil, context.DeadlineExceeded })})
		r, err := c.ExtractReceipt(context.Background(), in)
		if err == nil || r.Provenance.Document.SHA256 != in.SourceSHA256 || r.Provenance.Document.ByteSize != int64(size) || r.Useful() || r.ValidateWrite() != nil {
			t.Fatal("size rejection lost binding")
		}
		if size == maxPDFOriginalBytes {
			if calls != 1 || r.PDFRejection != nil || !r.Failure.Retryable || !r.Provenance.Document.WholeOriginalIncluded || len(r.RawRequest) > maxRequestBytes {
				t.Fatal("exact original bound rejected")
			}
		} else if calls != 0 || r.Status != "unsupported" || r.PDFRejection == nil || r.PDFRejection.Reason != PDFRejectRequestSize || r.Failure.Retryable || r.RawRequest != nil || r.Provenance.Document.WholeOriginalIncluded {
			t.Fatal("oversize document sent or misclassified")
		}
	}
}

func TestPDFExactSerializedRequestBoundary(t *testing.T) {
	// The fixed current PDF contract with 20MB originals is below 32MB. Exercise
	// the actual transport guard with additional instructions to prove the exact
	// whole-request boundary, including base64, escaping and schema overhead.
	in := pdfInput(pdffixture.Text())
	var firstSize, calls int
	c, _ := New(Options{APIKey: "synthetic-only", Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		b, _ := io.ReadAll(req.Body)
		if firstSize == 0 {
			firstSize = len(b)
		} else if len(b) != maxRequestBytes {
			t.Fatal("boundary not exact", len(b))
		}
		return nil, context.DeadlineExceeded
	})})
	call := func(instruction string) Result {
		r, _ := c.extract(context.Background(), in, instruction, pdfReceiptSchema(), PDFReceiptPromptVersion, PDFReceiptSchemaVersion, "receipt_contract", func(*Result, string, int) error { return nil })
		return r
	}
	call(pdfReceiptPrompt)
	instruction := pdfReceiptPrompt + strings.Repeat("x", maxRequestBytes-firstSize)
	r := call(instruction)
	if calls != 2 || len(r.RawRequest) != maxRequestBytes || !r.Provenance.Document.WholeOriginalIncluded {
		t.Fatal("exact 32MB rejected")
	}
	r = call(instruction + "x")
	if calls != 2 || r.Failure.Code != "input_request_size" || r.RawRequest != nil || r.Provenance.Document.WholeOriginalIncluded {
		t.Fatal("32MB+1 reached provider")
	}
}

func TestPDFProviderFailuresStayOperatorOnly(t *testing.T) {
	// The official API errors contract documents only generic 400, not stable
	// PDF-specific subcodes. These candidate messages are adversarial examples,
	// NOT captured/claimed provider-specific fixtures. No message matching allowed.
	// https://platform.claude.com/docs/en/api/errors
	for _, tc := range []struct {
		name, body, code string
		status           int
		retry            bool
	}{
		{"unknown400", `{"type":"error","error":{"type":"invalid_request_error","message":"unknown"}}`, "http_invalid_request", 400, false},
		{"invalid", `{"type":"error","error":{"type":"invalid_request_error","message":"Could not process PDF"}}`, "http_invalid_request", 400, false},
		{"encrypted", `{"type":"error","error":{"type":"invalid_request_error","message":"PDF is password protected"}}`, "http_invalid_request", 400, false},
		{"pages", `{"type":"error","error":{"type":"invalid_request_error","message":"Too many PDF pages"}}`, "http_invalid_request", 400, false},
		{"context", `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`, "http_invalid_request", 400, false},
		{"size", `{"type":"error","error":{"type":"request_too_large","message":"Request too large"}}`, "http_request_size", 413, false},
		{"auth", `{}`, "http_auth", 401, false},
		{"rate", `{}`, "http_rate_limit", 429, true},
		{"refusal", response("refused", "refusal"), "refusal", 200, false},
		{"truncated", response("partial", "max_tokens"), "truncated", 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := clientFor(t, tc.body, tc.status).ExtractReceipt(context.Background(), pdfInput(pdffixture.Text()))
			if err == nil || r.Status != "error" || r.PDFRejection != nil || r.Failure.Code != tc.code || r.Failure.Retryable != tc.retry || r.Useful() || !r.Provenance.Document.WholeOriginalIncluded || !bytes.Equal(r.RawResponse, []byte(tc.body)) || r.ValidateWrite() != nil {
				t.Fatal("unverified PDF guidance", err)
			}
		})
	}
}
