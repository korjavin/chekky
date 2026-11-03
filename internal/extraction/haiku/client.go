package haiku

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"strings"
	"time"
)

const endpoint = "https://api.anthropic.com/v1/messages"
const maxResponseBytes = 2 * 1024 * 1024
const maxImageEncodedBytes = 10_000_000
const maxRequestBytes = 32_000_000 // deliberately below the provider's 128 MB

// Options is supplied by the application. The adapter never retrieves credentials
// from stash or the process environment.
// Nil Transport uses a private clone of the standard transport with environment
// proxies disabled. A supplied Transport is a trusted caller override for
// networking/tests: it receives credentials/images and must not log, proxy or
// redirect them. All requests have an independent hard deadline.
type Options struct {
	APIKey          string
	Transport       http.RoundTripper
	Timeout         time.Duration
	MaxRows         int
	MaxOutputTokens int
}
type Client struct {
	key          string
	http         *http.Client
	timeout      time.Duration
	rows, tokens int
}

func New(o Options) (*Client, error) {
	if strings.TrimSpace(o.APIKey) == "" || strings.ContainsAny(o.APIKey, "\r\n") {
		return nil, &Failure{Code: "credential_required"}
	}
	if o.Timeout == 0 {
		o.Timeout = 90 * time.Second
	}
	if o.MaxRows == 0 {
		o.MaxRows = MaxRows
	}
	if o.MaxOutputTokens == 0 {
		o.MaxOutputTokens = MaxOutputTokens
	}
	if o.Timeout < time.Second || o.Timeout > 180*time.Second || o.MaxRows < 1 || o.MaxRows > MaxRows || o.MaxOutputTokens < 256 || o.MaxOutputTokens > MaxOutputTokens {
		return nil, &Failure{Code: "invalid_options"}
	}
	transport := o.Transport
	if transport == nil {
		direct := http.DefaultTransport.(*http.Transport).Clone()
		direct.Proxy = nil
		transport = direct
	}
	return &Client{key: o.APIKey, timeout: o.Timeout, rows: o.MaxRows, tokens: o.MaxOutputTokens, http: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func digest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func (c *Client) Extract(ctx context.Context, input Input) (r Result, err error) {
	return c.extract(ctx, input, prompt, schema(), PromptVersion, SchemaVersion, "item_contract", validateRows)
}

// extract is the common bounded transport. Operations supply independently
// versioned contracts; the historical item operation keeps its original bytes.
func (c *Client) extract(ctx context.Context, input Input, instruction string, contract []byte, promptVersion, schemaVersion, contractCode string, validate func(*Result, string, int) error) (r Result, err error) {
	r = Result{Status: "error", Quality: "machine_prediction_unverified", Rows: []Row{}, Rejected: []RejectedRow{}, Provenance: Provenance{
		Provider: "anthropic", RequestedModel: Model, APIVersion: APIVersion, PromptVersion: promptVersion, SchemaVersion: schemaVersion, TaxonomyVersion: TaxonomyVersion,
		PromptSHA256: digest([]byte(instruction)), SchemaSHA256: digest(contract), SourceSHA256: input.SourceSHA256, ReferenceDate: input.ReferenceDate, PreprocessorVersion: input.PreprocessorVersion, Coverage: input.Coverage, StartedAt: time.Now().UTC(), MaxRows: c.rows, MaxOutputTokens: c.tokens,
	}}
	defer func() { r.Provenance.FinishedAt = time.Now().UTC() }()
	if input.Document != nil {
		r.Provenance.Document = &DocumentEvidence{SHA256: digest(input.Document.Bytes), ByteSize: int64(len(input.Document.Bytes))}
	}
	fail := func(code string, retry bool) (Result, error) {
		r.Status = "error"
		r.Rows = []Row{}
		r.Failure = &Failure{Code: code, Retryable: retry}
		return r, r.Failure
	}
	if !hashPattern.MatchString(input.SourceSHA256) || input.PreprocessorVersion == "" || len(input.PreprocessorVersion) > 128 {
		return fail("input_provenance", false)
	}
	if _, e := time.Parse("2006-01-02", input.ReferenceDate); e != nil {
		return fail("input_reference_date", false)
	}
	if input.Document != nil && (len(input.Images) != 0 || schemaVersion != PDFReceiptSchemaVersion) || input.Document == nil && schemaVersion == PDFReceiptSchemaVersion {
		return fail("input_mode", false)
	}
	content := []any{}
	if input.Document != nil {
		doc := input.Document
		if input.PreprocessorVersion != PDFOriginalInputVersion || input.Coverage != (Coverage{}) || doc.MediaType != "application/pdf" || r.Provenance.Document.SHA256 != input.SourceSHA256 || len(doc.Bytes) == 0 {
			return fail("input_document_provenance", false)
		}
		if len(doc.Bytes) > maxPDFOriginalBytes {
			return fail("input_pdf_size", false)
		}
		content = append(content, map[string]any{"type": "document", "source": map[string]any{"type": "base64", "media_type": "application/pdf", "data": base64.StdEncoding.EncodeToString(doc.Bytes)}}, map[string]any{"type": "text", "text": fmt.Sprintf("Read the whole original PDF in order. Return at most %d rows. reference_date=%s. image_index must be null; page association is unknown.", c.rows, input.ReferenceDate)})
	} else {
		if len(input.Images) < 1 || len(input.Images) > MaxImages || input.Coverage.ExpectedImages < len(input.Images) || input.Coverage.ExpectedImages > MaxImages || (input.Coverage.Complete && input.Coverage.ExpectedImages != len(input.Images)) {
			return fail("input_coverage", false)
		}
		previousPage, previousTile := 0, 0
		encodedTotal := 0
		for i, img := range input.Images {
			if img.Page < 1 || img.Page > 4 || img.Tile < 1 || img.Tile > 4 || img.Page < previousPage || (img.Page == previousPage && img.Tile <= previousTile) {
				return fail("input_order", false)
			}
			previousPage, previousTile = img.Page, img.Tile
			if len(img.Bytes) == 0 || base64.StdEncoding.EncodedLen(len(img.Bytes)) > maxImageEncodedBytes {
				return fail("input_image_size", false)
			}
			if img.MediaType != "image/jpeg" && img.MediaType != "image/png" {
				return fail("input_image_format", false)
			}
			cfg, format, e := image.DecodeConfig(bytes.NewReader(img.Bytes))
			if e != nil || "image/"+format != img.MediaType || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 8000 || cfg.Height > 8000 {
				return fail("input_image_dimensions", false)
			}
			encodedTotal += base64.StdEncoding.EncodedLen(len(img.Bytes))
			if encodedTotal > maxRequestBytes-16384 {
				return fail("input_request_size", false)
			}
			r.Provenance.Images = append(r.Provenance.Images, Evidence{ImageIndex: i + 1, Page: img.Page, Tile: img.Tile, SHA256: digest(img.Bytes)})
			content = append(content, map[string]any{"type": "text", "text": fmt.Sprintf("Image %d, page %d, tile %d:", i+1, img.Page, img.Tile)}, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": img.MediaType, "data": base64.StdEncoding.EncodeToString(img.Bytes)}})
		}
		content = append(content, map[string]any{"type": "text", "text": fmt.Sprintf("Read these images in order. Return at most %d rows. reference_date=%s. Input coverage complete=%t.", c.rows, input.ReferenceDate, input.Coverage.Complete)})
	}
	body, _ := json.Marshal(map[string]any{"model": Model, "max_tokens": c.tokens, "stream": false, "system": instruction, "messages": []any{map[string]any{"role": "user", "content": content}}, "output_config": map[string]any{"format": map[string]any{"type": "json_schema", "schema": json.RawMessage(contract)}}})
	if len(body) > maxRequestBytes {
		return fail("input_request_size", false)
	}
	r.RawRequest = body
	if r.Provenance.Document != nil {
		r.Provenance.Document.WholeOriginalIncluded = true
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if e != nil {
		return fail("request", false)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", APIVersion)
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, e := c.http.Do(req)
	if e != nil {
		return fail("transport", true)
	} // never wrap e: it can include URL/key/body
	defer resp.Body.Close()
	r.Provenance.HTTPStatus = resp.StatusCode
	r.Provenance.RequestID = c.redact(resp.Header.Get("request-id"))
	raw, e := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if len(raw) > maxResponseBytes {
		r.Provenance.ResponseClipped = true
		raw = raw[:maxResponseBytes]
	}
	// Even an upstream error echoing a credential must not persist that value.
	r.RawResponse = []byte(c.redact(string(raw)))
	if e != nil {
		return fail("response_read", true)
	}
	if r.Provenance.ResponseClipped {
		return fail("response_limit", false)
	}
	if resp.StatusCode != http.StatusOK {
		return fail(httpCode(resp.StatusCode), resp.StatusCode == 429 || resp.StatusCode == 408 || resp.StatusCode == 409 || resp.StatusCode >= 500)
	}
	var envelope struct {
		ID          string `json:"id"`
		Type        string `json:"type"`
		Role        string `json:"role"`
		Model       string `json:"model"`
		StopReason  string `json:"stop_reason"`
		StopDetails struct {
			Type string `json:"type"`
		} `json:"stop_details"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage *struct {
			Input         *int64 `json:"input_tokens"`
			Output        *int64 `json:"output_tokens"`
			CacheCreation int64  `json:"cache_creation_input_tokens"`
			CacheRead     int64  `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	// The envelope is extensible, unlike our row schema. Check duplicate keys
	// separately, then accept documented future envelope/usage additions.
	d := json.NewDecoder(bytes.NewReader(r.RawResponse))
	if uniqueValue(d) != nil {
		return fail("response_json", false)
	}
	if _, e = d.Token(); e != io.EOF || json.Unmarshal(r.RawResponse, &envelope) != nil {
		return fail("response_json", false)
	}
	r.Provenance.MessageID = envelope.ID
	r.Provenance.ReturnedModel = envelope.Model
	r.Provenance.StopReason = envelope.StopReason
	if envelope.Usage != nil && envelope.Usage.Input != nil && envelope.Usage.Output != nil {
		r.Usage = Usage{InputTokens: *envelope.Usage.Input, OutputTokens: *envelope.Usage.Output, CacheCreationInputTokens: envelope.Usage.CacheCreation, CacheReadInputTokens: envelope.Usage.CacheRead}
	}
	if envelope.StopReason == "refusal" || envelope.StopDetails.Type == "refusal" {
		return fail("refusal", false)
	}
	if envelope.StopReason == "max_tokens" {
		return fail("truncated", true)
	}
	if envelope.StopReason != "end_turn" {
		return fail("incomplete_stop", true)
	}
	if envelope.Type != "message" || envelope.Role != "assistant" || envelope.ID == "" || envelope.Model == "" || envelope.Usage == nil || envelope.Usage.Input == nil || envelope.Usage.Output == nil || r.Usage.InputTokens < 0 || r.Usage.OutputTokens < 0 || r.Usage.CacheCreationInputTokens < 0 || r.Usage.CacheReadInputTokens < 0 {
		return fail("response_envelope", false)
	}
	text := ""
	texts := 0
	for _, block := range envelope.Content {
		switch block.Type {
		case "text":
			text = block.Text
			texts++
		case "thinking", "redacted_thinking":
		default:
			return fail("response_content", false)
		}
	}
	if texts != 1 {
		return fail("response_content", false)
	}
	if validate(&r, text, c.rows) != nil {
		return fail(contractCode, false)
	}
	return r, nil
}
func (c *Client) redact(s string) string { return strings.ReplaceAll(s, c.key, "[REDACTED]") }
func httpCode(status int) string {
	switch status {
	case 400:
		return "http_invalid_request"
	case 401:
		return "http_auth"
	case 402:
		return "http_billing"
	case 403:
		return "http_permission"
	case 404:
		return "http_not_found"
	case 413:
		return "http_request_size"
	case 429:
		return "http_rate_limit"
	}
	if status >= 500 {
		return "http_unavailable"
	}
	return "http_error"
}
