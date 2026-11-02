package storage

import (
	"context"
	"fmt"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
)

// CommitAttempt appends a COMPLETED attempt, its exact input snapshot and items
// in one transaction. Only a successful revision moves the active pointer. A
// provider/network failure may have a nil raw response but must retain versions
// and source provenance. Callers must not retry this non-idempotent operation
// blindly; the owning durable job coordinates crash recovery in the jobs child.
func (s *Store) CommitAttempt(ctx context.Context, a contracts.ExtractionAttempt) (int64, error) {
	if len(a.Sources) == 0 || a.CreatedAt.IsZero() {
		return 0, fmt.Errorf("attempt requires sources and creation time")
	}
	if a.DocumentDate != nil {
		if _, err := time.Parse("2006-01-02", *a.DocumentDate); err != nil {
			return 0, fmt.Errorf("invalid document date")
		}
	}
	if err := validateDecimal(a.Total); err != nil {
		return 0, err
	}
	for _, item := range a.Items {
		for _, value := range []*contracts.Decimal{item.Quantity, item.UnitPrice, item.Total} {
			if err := validateDecimal(value); err != nil {
				return 0, err
			}
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO extraction_attempts
		(document_id, previous_attempt_id, status, provider, model, prompt_version, schema_version, taxonomy_version,
		created_at, raw_response, structured_json, error_code, merchant, document_date, total, currency)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.DocumentID, a.PreviousAttemptID, a.Status, a.Provider, a.Model, a.PromptVersion, a.SchemaVersion, a.TaxonomyVersion,
		a.CreatedAt.UTC().UnixMicro(), a.RawResponse, a.StructuredJSON, a.ErrorCode, a.Merchant, a.DocumentDate, a.Total, a.Currency)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	for i, input := range a.Sources {
		if _, err = tx.ExecContext(ctx, `INSERT INTO attempt_sources (attempt_id, ordinal, source_id, derivative_id, page_start, page_end) VALUES (?, ?, ?, ?, ?, ?)`,
			id, i, input.SourceID, input.DerivativeID, input.PageStart, input.PageEnd); err != nil {
			return 0, err
		}
	}
	for i, item := range a.Items {
		if _, err = tx.ExecContext(ctx, `INSERT INTO line_items (attempt_id, ordinal, name, quantity, unit_price, total, category_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, i, item.Name, item.Quantity, item.UnitPrice, item.Total, contracts.CategoryID(item.Category)); err != nil {
			return 0, err
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO sealed_attempts VALUES (?)`, id); err != nil {
		return 0, err
	}
	if a.Status == "success" {
		if _, err = tx.ExecContext(ctx, `INSERT INTO active_results (document_id, attempt_id) VALUES (?, ?) ON CONFLICT(document_id) DO UPDATE SET attempt_id = excluded.attempt_id`, a.DocumentID, id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

func validateDecimal(d *contracts.Decimal) error {
	if d == nil {
		return nil
	}
	return d.Validate()
}
