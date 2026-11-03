// Package spend derives expense magnitude without changing signed extraction evidence.
package spend

import (
	"regexp"
	"strings"
)

// Effective is the expense-only application interpretation of a header total.
// SignNormalized records removal of a minus, including negative zero. It does
// not classify transaction direction or establish that a credit is a purchase.
type Effective struct {
	Amount         string `json:"amount"`
	SignNormalized bool   `json:"sign_normalized"`
}

var decimal = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,11})(\.[0-9]{1,6})?$`)

// Resolve accepts the existing exact decimal grammar and preserves precision.
// Call only after accepted/useful classification; absent/rejected totals must
// stay absent. No item amounts or extraction evidence are modified.
func Resolve(extracted *string) *Effective {
	if extracted == nil || !decimal.MatchString(*extracted) {
		return nil
	}
	return &Effective{Amount: strings.TrimPrefix(*extracted, "-"), SignNormalized: strings.HasPrefix(*extracted, "-")}
}
