// Package haiku extracts machine-predicted rows directly from ordered receipt
// images or one whole original PDF document. Results contain private receipt
// evidence and must never be logged.
package haiku

import "time"

const (
	Model           = "claude-haiku-5-5"
	APIVersion      = "2026-10-21"
	PromptVersion   = "haiku-items-v1"
	SchemaVersion   = "haiku-rows-v1"
	TaxonomyVersion = "categories-v1"
	MaxImages       = 4
	MaxRows         = 200
	MaxOutputTokens = 8192
)

var categories = [...]string{"groceries", "household", "personal_care", "health", "dining", "transport", "car", "housing_utilities", "clothing", "electronics", "subscriptions", "leisure", "travel", "education", "other"}

// Image bytes are local derivatives of the same immutable source. Page/Tile
// are one-based; slice order is source reading order. No URLs are accepted.
type Image struct {
	Bytes     []byte `json:"-"`
	MediaType string `json:"media_type"`
	Page      int    `json:"page"`
	Tile      int    `json:"tile"`
}

type Coverage struct {
	ExpectedImages int  `json:"expected_images"`
	Complete       bool `json:"complete"`
}

type Input struct {
	SourceSHA256        string    `json:"source_sha256"`
	ReferenceDate       string    `json:"reference_date"`
	PreprocessorVersion string    `json:"preprocessor_version"`
	Coverage            Coverage  `json:"coverage"`
	Images              []Image   `json:"-"`
	Document            *Document `json:"-"`
}

// Document is the complete immutable local original, never a URL or file ID.
// Document and Images are mutually exclusive. Only application/pdf is accepted.
type Document struct {
	Bytes     []byte `json:"-"`
	MediaType string `json:"media_type"`
}

// DocumentEvidence describes local transmission, not provider acceptance, page
// coverage, or factual completeness. No PDF pages are represented as images.
type DocumentEvidence struct {
	SHA256                string `json:"sha256"`
	ByteSize              int64  `json:"byte_size"`
	WholeOriginalIncluded bool   `json:"whole_original_included"`
}

type Evidence struct {
	ImageIndex int    `json:"image_index"`
	Page       int    `json:"page"`
	Tile       int    `json:"tile"`
	SHA256     string `json:"sha256"`
}

// Row never contains header fields. Decimal pointers preserve the exact
// provider string, including scale; nil means unknown, never an implicit one.
type Row struct {
	Ordinal     int       `json:"ordinal"`
	ImageIndex  *int      `json:"image_index"`
	Name        *string   `json:"name"`
	Quantity    *string   `json:"quantity"`
	UnitPrice   *string   `json:"unit_price"`
	LineTotal   *string   `json:"line_total"`
	Category    string    `json:"category"`
	RawCategory string    `json:"raw_category"`
	Evidence    *Evidence `json:"evidence"`
}

type RejectedRow struct {
	Position int    `json:"position"`
	Code     string `json:"code"`
	Raw      []byte `json:"raw"`
}

type Usage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

type Provenance struct {
	Provider            string            `json:"provider"`
	RequestedModel      string            `json:"requested_model"`
	ReturnedModel       string            `json:"returned_model"`
	APIVersion          string            `json:"api_version"`
	PromptVersion       string            `json:"prompt_version"`
	SchemaVersion       string            `json:"schema_version"`
	TaxonomyVersion     string            `json:"taxonomy_version"`
	PromptSHA256        string            `json:"prompt_sha256"`
	SchemaSHA256        string            `json:"schema_sha256"`
	SourceSHA256        string            `json:"source_sha256"`
	ReferenceDate       string            `json:"reference_date"`
	PreprocessorVersion string            `json:"preprocessor_version"`
	Coverage            Coverage          `json:"coverage"`
	Images              []Evidence        `json:"images"`
	RequestID           string            `json:"request_id"`
	MessageID           string            `json:"message_id"`
	StopReason          string            `json:"stop_reason"`
	HTTPStatus          int               `json:"http_status"`
	StartedAt           time.Time         `json:"started_at"`
	FinishedAt          time.Time         `json:"finished_at"`
	MaxRows             int               `json:"max_rows"`
	MaxOutputTokens     int               `json:"max_output_tokens"`
	ResponseClipped     bool              `json:"response_clipped"`
	Document            *DocumentEvidence `json:"document,omitempty"`
}

// Failure is safe for operator logs: codes are local constants, never provider
// messages, headers, URLs or transport errors. Retryable means eligible for a
// caller-controlled retry after recovery; this client never retries itself.
type Failure struct {
	Code      string `json:"code"`
	Retryable bool   `json:"retryable"`
}

func (f *Failure) Error() string { return "haiku: " + f.Code }

// Result is PRIVATE, including RawRequest/RawResponse on unsuccessful attempts.
// Complete denotes structurally validated, nontruncated machine predictions,
// not certified factual completeness. Only complete results are activatable.
type Result struct {
	Status            string        `json:"status"`  // complete, partial, empty, error
	Quality           string        `json:"quality"` // always machine_prediction_unverified
	ReportedComplete  bool          `json:"reported_complete"`
	Rows              []Row         `json:"rows"`
	CandidateRows     int           `json:"candidate_rows"`
	Rejected          []RejectedRow `json:"rejected"`
	CategoryFallbacks int           `json:"category_fallbacks"`
	Failure           *Failure      `json:"failure"`
	Usage             Usage         `json:"usage"`
	Provenance        Provenance    `json:"provenance"`
	RawRequest        []byte        `json:"raw_request"`
	RawResponse       []byte        `json:"raw_response"`
}

func (r Result) Activatable() bool {
	return r.Status == "complete" && r.Failure == nil && len(r.Rows) > 0
}
