// Package corrections defines provider-neutral correction values. All text is
// private data. Callers authorize the human/chat before storing or interpreting it.
package corrections

import (
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/korjavin/chekky/internal/currency"
	"github.com/korjavin/chekky/internal/spend"
)

const (
	MaxTextBytes  = 16384
	MaxRawBytes   = 65536
	MaxItems      = 200
	MaxOperations = 200
	Window        = 600 * time.Second
)

var (
	ErrInvalid     = errors.New("invalid_correction")
	ErrConflict    = errors.New("correction_revision_conflict")
	ErrUnavailable = errors.New("effective_receipt_unavailable")
)

// Field distinguishes omission, set, and clear. Present=false requires Value=nil.
// Present=true, Value=nil is an explicit persistent clear.
type Field struct {
	Present bool    `json:"present"`
	Value   *string `json:"value"`
}

type Patch struct {
	Merchant Field           `json:"merchant"`
	Date     Field           `json:"date"`
	Total    Field           `json:"total"`
	Currency Field           `json:"currency"`
	Category Field           `json:"category"`
	Items    []ItemOperation `json:"items,omitempty"`
}

type ItemPatch struct {
	Name      Field `json:"name"`
	Quantity  Field `json:"quantity"`
	UnitPrice Field `json:"unit_price"`
	LineTotal Field `json:"line_total"`
	Category  Field `json:"category"`
}

// Add appends a new named item with ID empty. Change/remove require exactly an
// existing snapshot ID. One operation per existing ID; no ordinal/name matching.
type ItemOperation struct {
	Kind  string    `json:"kind"` // add, change, remove
	ID    string    `json:"id"`
	Patch ItemPatch `json:"patch"`
}

type Item struct {
	ID        string  `json:"id"`
	Name      *string `json:"name"`
	Quantity  *string `json:"quantity"`
	UnitPrice *string `json:"unit_price"`
	LineTotal *string `json:"line_total"`
	Category  *string `json:"category"`
}

// Revision fences BOTH the overlay and active immutable machine binding.
// Trusted callers return this token, never IDs or indices invented by a model.
type Revision struct {
	SourceID            int64  `json:"source_id"`
	Overlay             int64  `json:"overlay"`
	MachineAttemptID    int64  `json:"machine_attempt_id"`
	MachineResultSHA256 string `json:"machine_result_sha256"`
}

type Provenance struct {
	EventID      int64     `json:"event_id"`
	Revision     int64     `json:"revision"`
	AuthorUserID int64     `json:"author_user_id"`
	MessageDate  time.Time `json:"message_date"`
	Cleared      bool      `json:"cleared"`
}

// Snapshot omits private raw interpretation/extraction evidence. Nil fields
// remain nil; CurrencyProjection separately applies the shared EUR default.
// Provenance["currency"].Cleared and CurrencyProjection.Provenance="defaulted"
// coexist. Category nil with user-clear provenance suppresses row inference.
type Snapshot struct {
	Revision           Revision              `json:"revision"`
	Merchant           *string               `json:"merchant"`
	Date               *string               `json:"date"`
	Total              *string               `json:"total"`
	Currency           *string               `json:"currency"`
	Category           *string               `json:"category"`
	Items              []Item                `json:"items"`
	Provenance         map[string]Provenance `json:"provenance"`
	CurrencyProjection currency.Effective    `json:"currency_projection"`
	SpendProjection    *spend.Effective      `json:"spend_projection"`
}

var decimal = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,11})(\.[0-9]{1,6})?$`)
var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)
var itemID = regexp.MustCompile(`^[mu]:[1-9][0-9]*:[1-9][0-9]*$`)

// ValidCategory is the existing categories-v1 closed taxonomy.
func ValidCategory(v string) bool {
	switch v {
	case "groceries", "household", "personal_care", "health", "dining", "transport", "car", "housing_utilities", "clothing", "electronics", "subscriptions", "leisure", "travel", "education", "other":
		return true
	}
	return false
}

func validString(v string) bool {
	return utf8.ValidString(v) && len(v) <= 512 && strings.TrimSpace(v) != ""
}
func validDate(v string) bool {
	t, e := time.Parse("2006-01-02", v)
	return e == nil && t.Year() > 0 && t.Format("2006-01-02") == v
}

func validField(f Field, validate func(string) bool) bool {
	return (f.Present || f.Value == nil) && (f.Value == nil || validate(*f.Value))
}

// Validate checks exact canonical values and operation shapes. ID membership and
// resulting list bounds are checked by ResolveItems against the trusted snapshot.
func (p Patch) Validate() error {
	if !validField(p.Merchant, validString) || !validField(p.Date, validDate) || !validField(p.Total, decimal.MatchString) || !validField(p.Currency, currencyCode.MatchString) || !validField(p.Category, ValidCategory) || len(p.Items) > MaxOperations {
		return ErrInvalid
	}
	changed := p.Merchant.Present || p.Date.Present || p.Total.Present || p.Currency.Present || p.Category.Present || len(p.Items) > 0
	if !changed {
		return ErrInvalid
	}
	seen := map[string]bool{}
	for _, op := range p.Items {
		f := op.Patch
		if !validField(f.Name, validString) || (f.Name.Present && f.Name.Value == nil) || !validField(f.Quantity, decimal.MatchString) || !validField(f.UnitPrice, decimal.MatchString) || !validField(f.LineTotal, decimal.MatchString) || !validField(f.Category, ValidCategory) {
			return ErrInvalid
		}
		hasFields := f.Name.Present || f.Quantity.Present || f.UnitPrice.Present || f.LineTotal.Present || f.Category.Present
		switch op.Kind {
		case "add":
			if op.ID != "" || !f.Name.Present {
				return ErrInvalid
			}
		case "change", "remove":
			if len(op.ID) > 64 || !itemID.MatchString(op.ID) || seen[op.ID] || (op.Kind == "remove" && hasFields) || (op.Kind == "change" && !hasFields) {
				return ErrInvalid
			}
			seen[op.ID] = true
		default:
			return ErrInvalid
		}
	}
	return nil
}

// ResolveItems preserves order and duplicate names, resolving changes by stable
// ID only. Added IDs are assigned by storage from the durable event identity.
func (p Patch) ResolveItems(current []Item, newID func(int) string) ([]Item, error) {
	if e := p.Validate(); e != nil {
		return nil, e
	}
	items := append([]Item(nil), current...)
	known := map[string]bool{}
	for _, item := range current {
		known[item.ID] = true
	}
	for n, op := range p.Items {
		if op.Kind != "add" && !known[op.ID] {
			return nil, ErrInvalid
		}
		if op.Kind == "add" {
			items = append(items, Item{ID: newID(n + 1)})
		}
		index := -1
		for i := range items {
			if (op.Kind == "add" && i == len(items)-1) || (op.Kind != "add" && items[i].ID == op.ID) {
				index = i
				break
			}
		}
		if index < 0 {
			return nil, ErrInvalid
		}
		if op.Kind == "remove" {
			items = append(items[:index], items[index+1:]...)
			continue
		}
		item := &items[index]
		for _, pair := range []struct {
			f   Field
			dst **string
		}{{op.Patch.Name, &item.Name}, {op.Patch.Quantity, &item.Quantity}, {op.Patch.UnitPrice, &item.UnitPrice}, {op.Patch.LineTotal, &item.LineTotal}, {op.Patch.Category, &item.Category}} {
			if pair.f.Present {
				*pair.dst = pair.f.Value
			}
		}
	}
	if len(items) > MaxItems {
		return nil, ErrInvalid
	}
	return items, nil
}
