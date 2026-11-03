// Package extraction defines source-bound receipt input and compact outcomes.
package extraction

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"time"
	_ "time/tzdata"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/currency"
	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/spend"
)

// AttemptWriter retains raw provider output and fixed source reference date.
// Result parsing, exact amounts, separate header/item statuses and activation
// belong to .6; transport errors stay operator-only, never better-photo replies.
type AttemptWriter interface {
	RecordAttempt(context.Context, contracts.Attempt) (int64, error)
}

const OriginalPreprocessorVersion = haiku.OriginalPreprocessorVersion

// ReferenceDate uses original receive time, including Berlin DST. Reprocessing
// must never replace this date with wall-clock time.
func ReferenceDate(received time.Time) (string, error) {
	if received.IsZero() {
		return "", errors.New("source_received_time_required")
	}
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		return "", errors.New("berlin_timezone_unavailable")
	}
	return received.In(berlin).Format("2006-01-02"), nil
}

// OriginalReceiptInput verifies bytes against the immutable stored source.
// PDFs and other unsupported types still produce an input; ExtractReceipt
// returns unsupported without inference, so originals remain independently saved.
func OriginalReceiptInput(source contracts.Source, original []byte) (haiku.Input, error) {
	if source.ID < 1 || source.Status != "stored" || source.SHA256 == nil || source.ByteSize == nil || int64(len(original)) != *source.ByteSize {
		return haiku.Input{}, errors.New("stored_original_required")
	}
	sum := sha256.Sum256(original)
	if hex.EncodeToString(sum[:]) != *source.SHA256 {
		return haiku.Input{}, errors.New("original_hash_mismatch")
	}
	reference, err := ReferenceDate(source.ReceivedAt)
	if err != nil {
		return haiku.Input{}, err
	}
	return haiku.Input{SourceSHA256: *source.SHA256, ReferenceDate: reference, PreprocessorVersion: OriginalPreprocessorVersion,
		Coverage: haiku.Coverage{ExpectedImages: 1, Complete: true},
		Images:   []haiku.Image{{Bytes: original, MediaType: http.DetectContentType(original), Page: 1, Tile: 1}}}, nil
}

// ReceiptSummary is the .7 reply boundary. Counts mean accepted named rows read,
// never exhaustive item count. All values are tentative machine predictions.
// Currency alone is not useful. Headers remain nullable extraction evidence;
// EffectiveCurrency and EffectiveSpend are derived only for useful results,
// never persisted evidence. Headers.Total retains its extracted sign.
type ReceiptSummary struct {
	Status                string               `json:"status"`
	Headers               haiku.ReceiptHeaders `json:"headers"`
	EffectiveCurrency     *currency.Effective  `json:"effective_currency"`
	EffectiveSpend        *spend.Effective     `json:"effective_spend"`
	AcceptedItems         int                  `json:"accepted_items"`
	QuarantinedItems      int                  `json:"quarantined_items"`
	QuarantinedHeaders    int                  `json:"quarantined_headers"`
	TentativeCategory     *string              `json:"tentative_category"`
	Useful                bool                 `json:"useful"`
	StructuralValid       bool                 `json:"structural_valid"`
	ModelReportedComplete bool                 `json:"model_reported_complete"`
	InputCoverage         haiku.Coverage       `json:"input_coverage"`
	Quality               string               `json:"quality"`
	Failure               *haiku.Failure       `json:"failure"`
}

func SummarizeReceipt(r haiku.ReceiptResult) ReceiptSummary {
	summary := ReceiptSummary{Status: r.Status, Headers: r.Headers, AcceptedItems: len(r.Rows), QuarantinedItems: len(r.Rejected),
		QuarantinedHeaders: len(r.RejectedHeaders), Useful: r.Useful(), StructuralValid: r.StructuralValid, ModelReportedComplete: r.ReportedComplete,
		InputCoverage: r.Provenance.Coverage, Quality: r.Quality, Failure: r.Failure}
	if summary.Useful {
		effective := currency.Resolve(r.Headers.Currency)
		summary.EffectiveCurrency = &effective
		summary.EffectiveSpend = spend.Resolve(r.Headers.Total)
	}
	counts := map[string]int{}
	for _, row := range r.Rows {
		if row.Category != "other" {
			counts[row.Category]++
		}
	}
	best, tied := 0, false
	for category, n := range counts {
		if n > best {
			c := category
			summary.TentativeCategory, best, tied = &c, n, false
		} else if n == best {
			tied = true
		}
	}
	if tied {
		summary.TentativeCategory = nil
	}
	return summary
}
