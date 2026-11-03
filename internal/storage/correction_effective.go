package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/korjavin/chekky/internal/corrections"
	"github.com/korjavin/chekky/internal/currency"
	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/spend"
)

// Cumulative overrides are private append-only revision evidence. Header-only
// patches leave ItemsPresent false until a user actually edits the item list.
type correctionOverlay struct {
	Fields       map[string]corrections.Field      `json:"fields"`
	ItemsPresent bool                              `json:"items_present"`
	Items        []corrections.Item                `json:"items"`
	Provenance   map[string]corrections.Provenance `json:"provenance"`
}

func effectiveReceipt(ctx context.Context, db sourceReader, sourceID int64) (corrections.Snapshot, correctionOverlay, error) {
	var snapshot corrections.Snapshot
	overlay := correctionOverlay{Fields: map[string]corrections.Field{}, Provenance: map[string]corrections.Provenance{}}
	var raw []byte
	snapshot.Revision.SourceID = sourceID
	e := db.QueryRowContext(ctx, `SELECT r.attempt_id,r.result_sha256,r.result_json FROM active_receipt_results a JOIN receipt_results r ON r.attempt_id=a.attempt_id AND r.source_id=a.source_id WHERE a.source_id=?`, sourceID).Scan(&snapshot.Revision.MachineAttemptID, &snapshot.Revision.MachineResultSHA256, &raw)
	if e == sql.ErrNoRows {
		return snapshot, overlay, corrections.ErrUnavailable
	}
	if e != nil {
		return snapshot, overlay, safeLedger(ctx, e)
	}
	var result haiku.ReceiptResult
	if hashReceipt(raw) != snapshot.Revision.MachineResultSHA256 || json.Unmarshal(raw, &result) != nil {
		return snapshot, overlay, ErrWorkEvidence
	}
	e = db.QueryRowContext(ctx, `SELECT revision,overlay_json FROM correction_revisions WHERE source_id=? ORDER BY revision DESC LIMIT 1`, sourceID).Scan(&snapshot.Revision.Overlay, &raw)
	if e == nil {
		if json.Unmarshal(raw, &overlay) != nil || overlay.Fields == nil || overlay.Provenance == nil {
			return snapshot, overlay, ErrWorkEvidence
		}
	} else if e != sql.ErrNoRows {
		return snapshot, overlay, safeLedger(ctx, e)
	}
	snapshot.Merchant, snapshot.Date, snapshot.Total, snapshot.Currency = result.Headers.Merchant, result.Headers.Date, result.Headers.Total, result.Headers.Currency
	for i, row := range result.Rows {
		category := row.Category
		snapshot.Items = append(snapshot.Items, corrections.Item{ID: fmt.Sprintf("m:%d:%d", snapshot.Revision.MachineAttemptID, i+1), Name: row.Name, Quantity: row.Quantity, UnitPrice: row.UnitPrice, LineTotal: row.LineTotal, Category: &category})
	}
	if overlay.ItemsPresent {
		snapshot.Items = overlay.Items
	}
	snapshot.Category = inferCorrectionCategory(snapshot.Items)
	for _, pair := range []struct {
		name string
		dst  **string
	}{{"merchant", &snapshot.Merchant}, {"date", &snapshot.Date}, {"total", &snapshot.Total}, {"currency", &snapshot.Currency}, {"category", &snapshot.Category}} {
		if field, ok := overlay.Fields[pair.name]; ok {
			*pair.dst = field.Value
		}
	}
	snapshot.Provenance = overlay.Provenance
	snapshot.CurrencyProjection = currency.Resolve(snapshot.Currency)
	if p, ok := overlay.Provenance["currency"]; ok && !p.Cleared {
		snapshot.CurrencyProjection.Provenance = currency.UserSelected
	}
	snapshot.SpendProjection = spend.Resolve(snapshot.Total)
	return snapshot, overlay, nil
}

func inferCorrectionCategory(items []corrections.Item) *string {
	counts := map[string]int{}
	for _, item := range items {
		if item.Category != nil && *item.Category != "other" {
			counts[*item.Category]++
		}
	}
	best, tied := 0, false
	var category *string
	for c, n := range counts {
		if n > best {
			v := c
			category, best, tied = &v, n, false
		} else if n == best {
			tied = true
		}
	}
	if tied {
		return nil
	}
	return category
}

// EffectiveReceipt is the shared summary/interpreter/month read. It returns
// ErrUnavailable while no useful machine baseline exists, even with a saved
// source. It never fabricates an empty receipt or changes signed evidence.
func (s *Store) EffectiveReceipt(ctx context.Context, sourceID int64) (corrections.Snapshot, error) {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return corrections.Snapshot{}, safeLedger(ctx, e)
	}
	defer tx.Rollback()
	snapshot, _, e := effectiveReceipt(ctx, tx, sourceID)
	if e != nil {
		return snapshot, e
	}
	if e = tx.Commit(); e != nil {
		return corrections.Snapshot{}, safeLedger(ctx, e)
	}
	return snapshot, nil
}

// InterpretationEvidence is bounded private execution evidence, deliberately
// separate from immutable extraction. Version is an opaque adapter version.
type InterpretationEvidence struct {
	Version string
	Raw     []byte
}

func validInterpretation(e InterpretationEvidence) bool {
	return attemptKeyPattern.MatchString(e.Version) && len(e.Raw) <= corrections.MaxRawBytes
}

// ApplyCorrection appends one revision and one confirmation intent atomically.
// A duplicate terminal event returns its existing outcome without applying again.
// Any changed overlay OR active machine binding returns ErrConflict. The claim
// must still be live; workers cannot commit after their lease was reclaimed.
func (s *Store) ApplyCorrection(ctx context.Context, claim CorrectionClaim, expected corrections.Revision, patch corrections.Patch, evidence InterpretationEvidence, now time.Time) (CorrectionOutcome, error) {
	if !validInterpretation(evidence) || !validWorkTime(now) {
		return CorrectionOutcome{}, corrections.ErrInvalid
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return CorrectionOutcome{}, safeLedger(ctx, e)
	}
	defer tx.Rollback()
	old, e := readCorrectionOutcome(ctx, tx, claim.EventID)
	if e == nil {
		return old, nil
	}
	if e != sql.ErrNoRows {
		return CorrectionOutcome{}, safeLedger(ctx, e)
	}
	event, e := liveCorrectionClaim(ctx, tx, claim, now)
	if e != nil {
		return CorrectionOutcome{}, e
	}
	if event.SourceID == nil || expected.SourceID != *event.SourceID {
		return CorrectionOutcome{}, corrections.ErrInvalid
	}
	snapshot, overlay, e := effectiveReceipt(ctx, tx, *event.SourceID)
	if e != nil {
		return CorrectionOutcome{}, e
	}
	if snapshot.Revision != expected {
		return CorrectionOutcome{}, corrections.ErrConflict
	}
	if e = patch.Validate(); e != nil {
		return CorrectionOutcome{}, e
	}
	revision := expected.Overlay + 1
	provenance := corrections.Provenance{EventID: event.ID, Revision: revision, AuthorUserID: event.Message.AuthorUserID, MessageDate: event.Message.Date}
	for _, pair := range []struct {
		name  string
		field corrections.Field
	}{{"merchant", patch.Merchant}, {"date", patch.Date}, {"total", patch.Total}, {"currency", patch.Currency}, {"category", patch.Category}} {
		if pair.field.Present {
			overlay.Fields[pair.name] = pair.field
			p := provenance
			p.Cleared = pair.field.Value == nil
			overlay.Provenance[pair.name] = p
		}
	}
	if len(patch.Items) > 0 {
		items, e := patch.ResolveItems(snapshot.Items, func(n int) string { return fmt.Sprintf("u:%d:%d", event.ID, n) })
		if e != nil {
			return CorrectionOutcome{}, e
		}
		overlay.ItemsPresent, overlay.Items = true, items
		overlay.Provenance["items"] = provenance
	}
	patchJSON, e := json.Marshal(patch)
	if e != nil {
		return CorrectionOutcome{}, corrections.ErrInvalid
	}
	overlayJSON, e := json.Marshal(overlay)
	if e != nil {
		return CorrectionOutcome{}, corrections.ErrInvalid
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO correction_revisions(source_id,revision,event_id,machine_attempt_id,machine_result_sha256,patch_json,overlay_json,version,raw_interpretation) VALUES(?,?,?,?,?,?,?,?,?)`, *event.SourceID, revision, event.ID, expected.MachineAttemptID, expected.MachineResultSHA256, patchJSON, overlayJSON, evidence.Version, evidence.Raw)
	if e != nil {
		return CorrectionOutcome{}, safeLedger(ctx, e)
	}
	if e = finishCorrection(ctx, tx, event.ID, "confirmation", &revision, nil, evidence); e != nil {
		return CorrectionOutcome{}, e
	}
	out, e := readCorrectionOutcome(ctx, tx, event.ID)
	if e != nil {
		return CorrectionOutcome{}, safeLedger(ctx, e)
	}
	if e = tx.Commit(); e != nil {
		return CorrectionOutcome{}, safeLedger(ctx, e)
	}
	return out, nil
}
