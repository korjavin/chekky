package corrections

import (
	"strings"
	"time"
	"unicode"
)

// Proposal binds a complete validated patch to its original effective baseline.
// A different current revision requires a new decision, never a replacement token.
type Proposal struct {
	Snapshot Snapshot `json:"snapshot"`
	Patch    Patch    `json:"patch"`
}

// AnswerContext is private durable evidence for a NEW answer, not an event replay.
type AnswerContext struct {
	Question     string    `json:"question"`
	OriginalText string    `json:"original_text"`
	OriginalTime time.Time `json:"original_time"`
	Proposal     *Proposal `json:"proposal,omitempty"`
	// Trusted history guard for legacy recovery without an original baseline.
	RecoveryUnsafe bool `json:"recovery_unsafe,omitempty"`
	// True only for a durable question from the released v1 interpreter contract.
	Legacy bool `json:"legacy,omitempty"`
}

// Affirmative accepts only a whole affirmative token with surrounding punctuation.
// Extra words, negation and changed instructions must be interpreted separately.
func Affirmative(text string) bool {
	text = strings.TrimFunc(strings.ToLower(text), func(r rune) bool { return unicode.IsSpace(r) || unicode.IsPunct(r) })
	switch text {
	case "да", "ок", "ага", "ла", "yes":
		return true
	}
	return false
}

// CategoryAlias is deliberately closed: numbers and free text never imply a field.
func CategoryAlias(text string) (string, bool) {
	text = strings.TrimFunc(strings.ToLower(text), func(r rune) bool { return unicode.IsSpace(r) || unicode.IsPunct(r) })
	aliases := map[string]string{"одежда": "clothing", "продукты": "groceries", "аптека": "health", "здоровье": "health", "электроника": "electronics", "транспорт": "transport", "образование": "education", "подписки": "subscriptions"}
	v, ok := aliases[text]
	return v, ok
}
