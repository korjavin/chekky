// Package currency derives application currency without changing extraction evidence.
package currency

import "regexp"

type Provenance string

const (
	Extracted    Provenance = "extracted"
	Defaulted    Provenance = "defaulted"
	UserSelected Provenance = "user_selected"
)

type Effective struct {
	Code       string     `json:"code"`
	Provenance Provenance `json:"provenance"`
}

var codePattern = regexp.MustCompile(`^[A-Z]{3}$`)

// Resolve accepts only validated extraction codes, never normalizes raw evidence.
// Call after accepted/useful classification: a default is not useful evidence.
// Month/replay consumers must use this same policy, with no FX conversion.
func Resolve(extracted *string) Effective {
	if extracted != nil && codePattern.MatchString(*extracted) {
		return Effective{Code: *extracted, Provenance: Extracted}
	}
	return Effective{Code: "EUR", Provenance: Defaulted}
}
