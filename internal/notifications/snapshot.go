// Package notifications plans bounded, tentative Russian receipt notifications.
// It has no storage, provider, clock, sender-provenance or network dependency.
//
// Integration contract: construct immutable SourceSnapshot and ResultSnapshot
// values with NewSourceSnapshot(SourceInput) and NewResultSnapshot(ResultInput).
// Constructors copy nullable fields and slices; inputs must describe committed
// source bytes and validated, accepted result fields, never raw model payloads.
// NewAlbumSnapshot(id, []AlbumMember) copies the currently known member set.
// Plan(source, result, optionalAlbum) returns independent per-source text plus a
// shared aggregate reaction. Missing/inconsistent album metadata suppresses the
// reaction. No snapshot asserts final album membership or factual completeness.
//
// The caller (.7) maps durable records, owns the two-second album debounce,
// ordered clearing/recomputation on late members, intent deduplication and
// mark-attempted-before-network. Action.ID is a deterministic content identity,
// not permission to retry text or a ledger key that guarantees exactly-once.
// Snapshots and actions contain private receipt data: do not log them.
package notifications

type CaptureState string

const (
	CapturePending  CaptureState = "pending"
	Captured        CaptureState = "captured"
	CaptureFailed   CaptureState = "failed"
	CaptureOversize CaptureState = "oversize"
)

type InputKind string

const (
	// Photo includes supported raster image documents, not only Telegram photos.
	Photo       InputKind = "photo"
	PDF         InputKind = "pdf"
	Unsupported InputKind = "unsupported"
)

// ReactionType mirrors only the fields needed from Telegram ReactionType.
// Custom and paid reactions never qualify for the two standard output emojis.
type ReactionType struct {
	Type  string `json:"type"`
	Emoji string `json:"emoji,omitempty"`
}

// SourceInput contains local source identity/target metadata, never a sender.
// ReactionsKnown=false defers availability to Sender's current getChat check.
// When known, nil AvailableReactions means the API field was omitted (all
// standard emojis allowed); a non-nil empty slice means none are allowed.
type SourceInput struct {
	ID                 string
	ChatID             int64
	ChatType           string
	MessageID          int64
	AlbumID            string
	Capture            CaptureState
	Kind               InputKind
	ReactionsKnown     bool
	AvailableReactions []ReactionType
}

type SourceSnapshot struct{ data SourceInput }

func NewSourceSnapshot(in SourceInput) SourceSnapshot {
	if in.AvailableReactions != nil {
		in.AvailableReactions = append([]ReactionType{}, in.AvailableReactions...)
	}
	return SourceSnapshot{data: in}
}

type ResultState string

const (
	ResultPending  ResultState = "pending"
	ResultAccepted ResultState = "accepted"
	ResultPartial  ResultState = "partial"
	// ResultEmpty is a validated, completed, genuinely empty extraction only.
	ResultEmpty ResultState = "empty"
	// ResultPDFRejected requires verified, nonretryable typed document rejection.
	ResultPDFRejected ResultState = "pdf_rejected"
	// ResultOperator includes provider/auth/outage/refusal/truncation failures.
	// Such failures never invite the user to take a better photo.
	ResultOperator ResultState = "operator"
	// ResultUnavailable: the selected extraction job is parked for auth/config
	// and has no result. It gets one fixed, content-free notice and no success.
	ResultUnavailable ResultState = "unavailable"
)

// RowInput counts only accepted rows with a nonempty visible name. Values such
// as quantity and line total are deliberately absent: no inferred arithmetic.
type RowInput struct {
	Accepted bool
	Name     *string
	Category string
}

type ResultInput struct {
	ID           string
	SourceID     string
	Durable      bool
	State        ResultState
	Merchant     *string
	Date         *string
	Total        *string
	Currency     *string
	Rows         []RowInput
	PDFRejection PDFRejection
	// PDFDeferredID is reaction-only continuity with an exact historical
	// unsupported PDF job. It never identifies the selected recognition result
	// or grants a reply/success; the caller supplies it only while not useful.
	PDFDeferredID string
	// ItemsMaybeIncomplete: the stored result quarantined rows or the model did
	// not report complete. It only adds a warning; false never claims completeness.
	ItemsMaybeIncomplete bool
}

// PDFRejection is mapped only from the adapter's typed, provenance-bound result,
// never from provider message text. Only request size is emitted by v1.
type PDFRejection string

const (
	PDFRequestSize       PDFRejection = "request_size"
	PDFPageLimit         PDFRejection = "page_limit"
	PDFContextLimit      PDFRejection = "context_limit"
	PDFInvalidDocument   PDFRejection = "invalid_document"
	PDFEncryptedDocument PDFRejection = "encrypted_document"
)

type resultRow struct {
	name, category string
	accepted       bool
}

type ResultSnapshot struct {
	id, sourceID                    string
	durable                         bool
	state                           ResultState
	merchant, date, total, currency string
	rows                            []resultRow
	itemsMaybeIncomplete            bool
	pdfRejection                    PDFRejection
	pdfDeferredID                   string
}

func NewResultSnapshot(in ResultInput) ResultSnapshot {
	value := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	r := ResultSnapshot{id: in.ID, sourceID: in.SourceID, durable: in.Durable, state: in.State,
		merchant: value(in.Merchant), date: value(in.Date), total: value(in.Total), currency: value(in.Currency), itemsMaybeIncomplete: in.ItemsMaybeIncomplete, pdfRejection: in.PDFRejection, pdfDeferredID: in.PDFDeferredID}
	for _, row := range in.Rows {
		r.rows = append(r.rows, resultRow{value(row.Name), row.Category, row.Accepted})
	}
	return r
}

// AlbumMember includes even pending/failed known members. Deleted members
// cannot be a reaction target; they still participate in aggregate status.
type AlbumMember struct {
	Source  SourceSnapshot
	Result  ResultSnapshot
	Deleted bool
}

type AlbumSnapshot struct {
	id      string
	members []AlbumMember
}

func NewAlbumSnapshot(id string, members []AlbumMember) AlbumSnapshot {
	return AlbumSnapshot{id: id, members: append([]AlbumMember(nil), members...)}
}
