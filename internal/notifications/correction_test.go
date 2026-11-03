package notifications

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/korjavin/chekky/internal/corrections"
	"github.com/korjavin/chekky/internal/currency"
	"github.com/korjavin/chekky/internal/spend"
)

func TestEffectiveCorrectionClearsItemsAndBoundedUntrustedText(t *testing.T) {
	merchant := strings.Repeat("<script>@private.example/123 ", 50)
	total := "-23.4000"
	s := corrections.Snapshot{Merchant: &merchant, Items: []corrections.Item{}, CurrencyProjection: currency.Resolve(nil), SpendProjection: spend.Resolve(&total), Provenance: map[string]corrections.Provenance{"currency": {EventID: 1, Cleared: true}, "category": {EventID: 1, Cleared: true}, "items": {EventID: 1}}}
	text := EffectiveReceiptText(s, 1)
	for _, want := range []string{"валюта очищена", "категория очищена", "позиции", "23,4000 EUR (по умолчанию)", "Позиций: 0"} {
		if !strings.Contains(text, want) {
			t.Fatal("missing visible change", want)
		}
	}
	a := NewAction(Action{Kind: Reply, ChatID: -123, ChatType: "group", MessageID: 20, SourceID: "1", Text: text})
	if !a.Valid() || utf8.RuneCountInString(text) > MaxTextRunes || strings.Contains(text, "example/") || strings.Contains(text, "похоже") {
		t.Fatal("unsafe or inferred cleared category", text)
	}
	q := CorrectionQuestion("Какую сумму: 23,40 или 24,50 указать?")
	a = NewAction(Action{Kind: Reply, ChatID: -123, ChatType: "group", MessageID: 20, SourceID: "1", Text: q})
	if !a.Valid() || !strings.Contains(q, "23,40") || strings.Count(q, "?") != 1 {
		t.Fatal("lost bounded question meaning")
	}
}
