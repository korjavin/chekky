package haiku

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var decimal = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,11})(\.[0-9]{1,6})?$`)
var hashPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// Normal envelope and row schemas need fewer than ten container levels.
// Reject hostile nesting before the token walk can grow an unbounded stack.
const maxJSONDepth = 64

// strictJSON also rejects duplicate object keys; encoding/json alone silently
// accepts the last value, which would hide ambiguous provider evidence.
func strictJSON(b []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	if err := uniqueValue(d); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing_json")
	}
	d = json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(out)
}
func uniqueValue(d *json.Decoder) error {
	return uniqueValueAt(d, 0)
}
func uniqueValueAt(d *json.Decoder, depth int) error {
	if depth > maxJSONDepth {
		return errors.New("json_depth")
	}
	t, err := d.Token()
	if err != nil {
		return err
	}
	if delim, ok := t.(json.Delim); ok {
		switch delim {
		case '{':
			seen := map[string]bool{}
			for d.More() {
				k, err := d.Token()
				if err != nil {
					return err
				}
				key, ok := k.(string)
				key = foldedKey(key)
				if !ok || seen[key] {
					return errors.New("duplicate_json_key")
				}
				seen[key] = true
				if err := uniqueValueAt(d, depth+1); err != nil {
					return err
				}
			}
		case '[':
			for d.More() {
				if err := uniqueValueAt(d, depth+1); err != nil {
					return err
				}
			}
		default:
			return errors.New("unexpected_json_delimiter")
		}
		_, err = d.Token()
	}
	return err
}

// encoding/json matches struct fields using Unicode simple case folding.
// Canonicalize the whole fold cycle, including long-s/Kelvin aliases that
// strings.ToLower alone would miss. This is linear in the bounded JSON size.
func foldedKey(key string) string {
	var b strings.Builder
	for _, r := range key {
		minimum := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < minimum {
				minimum = f
			}
		}
		b.WriteRune(minimum)
	}
	return b.String()
}

func validateRows(r *Result, text string, limit int) error {
	var payload struct {
		Complete *bool           `json:"complete"`
		Rows     json.RawMessage `json:"rows"`
	}
	if strictJSON([]byte(text), &payload) != nil || payload.Complete == nil || len(payload.Rows) == 0 || bytes.Equal(bytes.TrimSpace(payload.Rows), []byte("null")) {
		return errors.New("invalid_payload")
	}
	var keys map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &keys) != nil || len(keys) != 2 || keys["complete"] == nil || keys["rows"] == nil {
		return errors.New("invalid_payload_keys")
	}
	var candidates []json.RawMessage
	if json.Unmarshal(payload.Rows, &candidates) != nil {
		return errors.New("invalid_rows")
	}
	r.ReportedComplete = *payload.Complete
	r.CandidateRows = len(candidates)
	if len(candidates) > limit {
		return errors.New("row_limit")
	}
	for i, raw := range candidates {
		row, code := validateRow(raw, i+1, r.Provenance.Images)
		if code != "" {
			r.Rejected = append(r.Rejected, RejectedRow{Position: i + 1, Code: code, Raw: append([]byte(nil), raw...)})
			continue
		}
		if row.Category != row.RawCategory {
			r.CategoryFallbacks++
		}
		r.Rows = append(r.Rows, row)
	}
	r.Status = "complete"
	if !r.ReportedComplete || !r.Provenance.Coverage.Complete || len(r.Rejected) > 0 {
		r.Status = "partial"
	} else if len(r.Rows) == 0 {
		r.Status = "empty"
	}
	return nil
}
func validateRow(raw []byte, position int, evidence []Evidence) (Row, string) {
	var wire struct {
		Ordinal    *int    `json:"ordinal"`
		ImageIndex *int    `json:"image_index"`
		Name       *string `json:"name"`
		Quantity   *string `json:"quantity"`
		UnitPrice  *string `json:"unit_price"`
		LineTotal  *string `json:"line_total"`
		Category   *string `json:"category"`
	}
	var fields map[string]json.RawMessage
	if strictJSON(raw, &wire) != nil || json.Unmarshal(raw, &fields) != nil || len(fields) != 7 {
		return Row{}, "row_schema"
	}
	for _, key := range []string{"ordinal", "image_index", "name", "quantity", "unit_price", "line_total", "category"} {
		if _, ok := fields[key]; !ok {
			return Row{}, "row_schema"
		}
	}
	if wire.Ordinal == nil || *wire.Ordinal != position {
		return Row{}, "row_ordinal"
	}
	if wire.Name == nil || strings.TrimSpace(*wire.Name) == "" || !utf8.ValidString(*wire.Name) || len(*wire.Name) > 512 {
		return Row{}, "row_name"
	}
	for _, value := range []*string{wire.Quantity, wire.UnitPrice, wire.LineTotal} {
		if value != nil && !decimal.MatchString(*value) {
			return Row{}, "row_decimal"
		}
	}
	if wire.Category == nil || len(*wire.Category) > 128 {
		return Row{}, "row_category"
	}
	row := Row{Ordinal: position, ImageIndex: wire.ImageIndex, Name: wire.Name, Quantity: wire.Quantity, UnitPrice: wire.UnitPrice, LineTotal: wire.LineTotal, Category: "other", RawCategory: *wire.Category}
	for _, c := range categories {
		if *wire.Category == c {
			row.Category = c
			break
		}
	}
	if wire.ImageIndex != nil {
		if *wire.ImageIndex < 1 || *wire.ImageIndex > len(evidence) {
			return Row{}, "row_evidence"
		}
		e := evidence[*wire.ImageIndex-1]
		row.Evidence = &e
	}
	return row, ""
}
