package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const model = "@cf/cloudflare/clairic"
const contractVersion = "clairic-row-v1-candidate"
const taxonomyVersion = "chekky-categories-v1"
const maxRows = 120
const inputSchemaSHA256 = "a7eb576906972ac78abf2849f9d036ac60e3aff0f5ffb43d9bcfd27883b9443d"
const outputSchemaSHA256 = "036154181988f7b160a291b71e9b8eeddebb948d4de84937fc47f739eaf0d459"

var errRowsPassMissing = errors.New("row extraction pass missing")

var categories = []string{"groceries", "household", "personal_care", "health", "dining", "transport", "car", "housing_utilities", "clothing", "electronics", "subscriptions", "leisure", "travel", "education", "other"}

type Field struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions"`
	Items        string `json:"items,omitempty"`
	Integer      bool   `json:"integer,omitempty"`
	Decimals     *int   `json:"decimals,omitempty"`
}
type EmbeddedImage struct {
	ContentType string `json:"content_type"`
	Base64      string `json:"base64"`
}
type Request struct {
	Model   string           `json:"model"`
	State   string           `json:"state"`
	Fields  map[string]Field `json:"fields"`
	Images  []EmbeddedImage  `json:"images,omitempty"`
	Options map[string]bool  `json:"options"`
}
type Answer struct {
	Type  string          `json:"type"`
	Value json.RawMessage `json:"value"`
}
type Result struct {
	Model     string            `json:"model"`
	Answers   map[string]Answer `json:"answers"`
	Truncated *bool             `json:"truncated"`
	StateText string            `json:"state_text"`
}
type Item struct {
	Row           int     `json:"row"`
	DiscoveryText string  `json:"discovery_text"`
	Name          *string `json:"name"`
	Quantity      *string `json:"quantity"`
	UnitPrice     *string `json:"unit_price"`
	Amount        *string `json:"amount"`
	Category      string  `json:"category"`
}
type Document struct {
	Contract       string  `json:"contract"`
	Taxonomy       string  `json:"taxonomy"`
	Classification string  `json:"classification"`
	Merchant       *string `json:"merchant"`
	Date           *string `json:"date"`
	Total          *string `json:"total"`
	Currency       *string `json:"currency"`
	Items          []Item  `json:"items"`
}

func textField(instructions string) Field { return Field{Type: "text", Instructions: instructions} }
func numberField(instructions string, decimals int) Field {
	return Field{Type: "number", Instructions: instructions, Decimals: &decimals}
}
func request(images []EmbeddedImage, fields map[string]Field) Request {
	return Request{Model: "clairic", Images: images, State: "", Fields: fields, Options: map[string]bool{"return_state_text": true}}
}
func discovery(images []EmbeddedImage) Request {
	return request(images, map[string]Field{
		"document_kind": {Type: "number", Integer: true, Instructions: "Classify these images: 1 = legible purchase receipt or invoice; 2 = legible non-receipt document; 3 = unreadable candidate. Do not infer paid status."},
		"receipt_count": {Type: "number", Integer: true, Instructions: "Number of distinct receipts/invoices. Pages with the same invoice identifier belong to one invoice. Return null if undetermined."},
		"merchant":      textField("Merchant or invoice supplier name. Null if absent."),
		"document_date": {Type: "date", Instructions: "Printed purchase or invoice issue date, not due date. Null if absent; do not use today's date or guess a missing year."},
		"total":         numberField("Printed final total including discounts and deposits, not cash tendered, change, tax, or intermediate subtotal. Null if absent.", 2),
		"currency":      textField("Printed currency code or symbol. Null if absent; do not infer from merchant or language."),
		"rows":          {Type: "list", Items: "text", Instructions: "Every purchased item, discount, and Pfand/deposit row as a full source span, in page order then top-to-bottom order. Include quantity and prices printed with that row. Preserve separate occurrences of identical names; never deduplicate. Exclude headings, taxes, subtotals, total, tender and change. Null if absent."},
	})
}
func rowRequest(images []EmbeddedImage, rows []string) Request {
	fields := map[string]Field{}
	var taxonomy []string
	for i, name := range categories {
		taxonomy = append(taxonomy, fmt.Sprintf("%d=%s", i+1, name))
	}
	for i, row := range rows {
		prefix := fmt.Sprintf("row_%03d_", i+1)
		anchor := fmt.Sprintf("For purchase/discount/deposit row %d (1-based page then top-to-bottom order, counting duplicate names separately), discovered span %s: ", i+1, strconv.Quote(row))
		fields[prefix+"name"] = textField(anchor + "item name only. Null if absent.")
		fields[prefix+"quantity"] = numberField(anchor+"printed quantity, including fractional weight. Null if absent; do not default to 1.", 6)
		fields[prefix+"unit_price"] = numberField(anchor+"printed price per unit/weight. Null if absent; do not compute it.", 6)
		fields[prefix+"amount"] = numberField(anchor+"printed extended line amount, negative for discount or deposit refund. Null if absent.", 2)
		fields[prefix+"category_id"] = Field{Type: "number", Integer: true, Instructions: anchor + "Assign exactly one category integer: " + strings.Join(taxonomy, ", ") + ". Unknown=15. Do not extract a price as the category."}
	}
	return request(images, fields)
}
func checkedResult(r Result) error {
	if r.Model != "clairic" && r.Model != model {
		return errors.New("unexpected response model")
	}
	if r.Truncated == nil || *r.Truncated {
		return errors.New("missing truncation flag or truncated result")
	}
	if r.Answers == nil {
		return errors.New("missing answers")
	}
	return nil
}
func value(r Result, key, typ string) (json.RawMessage, error) {
	a, ok := r.Answers[key]
	if !ok || a.Type != typ || len(a.Value) == 0 {
		return nil, fmt.Errorf("missing or mistyped answer: %s", key)
	}
	return a.Value, nil
}
func stringValue(r Result, key, typ string) (*string, error) {
	raw, err := value(r, key, typ)
	if err != nil {
		return nil, err
	}
	if string(raw) == "null" {
		return nil, nil
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return nil, fmt.Errorf("non-string answer: %s", key)
	}
	return &s, nil
}

var decimalPattern = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?$`)

func decimalValue(r Result, key string, scale int) (*string, error) {
	raw, err := value(r, key, "number")
	if err != nil {
		return nil, err
	}
	s := string(raw)
	if s == "null" {
		return nil, nil
	}
	// Keep the JSON number lexeme, never a float64. Reject exponents and excess scale.
	if !decimalPattern.MatchString(s) {
		return nil, fmt.Errorf("invalid decimal answer: %s", key)
	}
	parts := strings.Split(s, ".")
	if len(parts) == 2 && len(strings.TrimRight(parts[1], "0")) > scale {
		return nil, fmt.Errorf("excess decimal scale: %s", key)
	}
	return &s, nil
}
func intValue(r Result, key string) (*int, error) {
	raw, err := value(r, key, "number")
	if err != nil {
		return nil, err
	}
	if string(raw) == "null" {
		return nil, nil
	}
	var n int
	if json.Unmarshal(raw, &n) != nil {
		return nil, fmt.Errorf("non-integer answer: %s", key)
	}
	return &n, nil
}
func discoverRows(r Result) ([]string, error) {
	raw, err := value(r, "rows", "list")
	if err != nil {
		return nil, err
	}
	var rows []string
	if json.Unmarshal(raw, &rows) != nil {
		return nil, errors.New("rows must be primitive text list")
	}
	if len(rows) > maxRows {
		return nil, errors.New("row limit exceeded; explicit segmentation required")
	}
	for _, s := range rows {
		if strings.TrimSpace(s) == "" {
			return nil, errors.New("empty row span")
		}
	}
	return rows, nil
}
func convert(first Result, second *Result) (Document, error) {
	d := Document{Contract: contractVersion, Taxonomy: taxonomyVersion, Items: []Item{}}
	if err := checkedResult(first); err != nil {
		return d, err
	}
	kind, err := intValue(first, "document_kind")
	if err != nil {
		return d, err
	}
	d.Classification = "unreadable_candidate"
	if kind != nil {
		switch *kind {
		case 1:
			d.Classification = "receipt"
		case 2:
			d.Classification = "non_receipt"
		case 3:
		default:
			return d, errors.New("invalid document classification")
		}
	}
	if d.Classification != "receipt" {
		return d, nil
	}
	count, err := intValue(first, "receipt_count")
	if err != nil {
		return d, err
	}
	if count == nil || *count != 1 {
		return d, errors.New("ambiguous receipt boundaries; explicit segmentation required")
	}
	if d.Merchant, err = stringValue(first, "merchant", "text"); err != nil {
		return d, err
	}
	if d.Date, err = stringValue(first, "document_date", "date"); err != nil {
		return d, err
	}
	if d.Date != nil {
		if _, err = time.Parse("2006-01-02", *d.Date); err != nil {
			return d, errors.New("invalid ISO document date")
		}
	}
	if d.Total, err = decimalValue(first, "total", 2); err != nil {
		return d, err
	}
	currency, err := stringValue(first, "currency", "text")
	if err != nil {
		return d, err
	}
	if currency != nil {
		s := strings.ToUpper(strings.TrimSpace(*currency))
		switch s {
		case "€":
			s = "EUR"
		case "₺":
			s = "TRY"
		case "$":
			s = ""
		}
		if regexp.MustCompile(`^[A-Z]{3}$`).MatchString(s) {
			d.Currency = &s
		}
	}
	rows, err := discoverRows(first)
	if err != nil {
		return d, err
	}
	if len(rows) == 0 {
		return d, nil
	}
	if second == nil {
		return d, errRowsPassMissing
	}
	if err = checkedResult(*second); err != nil {
		return d, err
	}
	for i, row := range rows {
		item := Item{Row: i + 1, DiscoveryText: row, Category: "other"}
		prefix := fmt.Sprintf("row_%03d_", i+1)
		if item.Name, err = stringValue(*second, prefix+"name", "text"); err != nil {
			return d, err
		}
		if item.Quantity, err = decimalValue(*second, prefix+"quantity", 6); err != nil {
			return d, err
		}
		if item.UnitPrice, err = decimalValue(*second, prefix+"unit_price", 6); err != nil {
			return d, err
		}
		if item.Amount, err = decimalValue(*second, prefix+"amount", 2); err != nil {
			return d, err
		}
		category, categoryErr := intValue(*second, prefix+"category_id")
		if categoryErr == nil && category != nil && *category >= 1 && *category <= len(categories) {
			item.Category = categories[*category-1]
		}
		d.Items = append(d.Items, item)
	}
	return d, nil
}
