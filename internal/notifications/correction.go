package notifications

import (
	"fmt"
	"strings"

	"github.com/korjavin/chekky/internal/corrections"
	"github.com/korjavin/chekky/internal/currency"
)

const CorrectionGuidance = "Не могу определить, к какому чеку относится ваше сообщение. Ответьте через reply на сообщение бота."

// CorrectionQuestion keeps the interpreter's one bounded plain question within
// the existing output transport's stricter no-entity/no-markup contract.
func CorrectionQuestion(question string) string {
	question = strings.Map(func(r rune) rune {
		if strings.ContainsRune(".#$+", r) {
			return ' '
		}
		return r
	}, question)
	return strings.TrimSuffix(clean(question, MaxTextRunes-1), "?") + "?"
}

// EffectiveReceiptText reads the application snapshot, never machine summaries.
// Mention changed fields first so even omitted/cleared/truncated values and item
// edits receive a visible bounded acknowledgement. No arithmetic/completeness claim.
func EffectiveReceiptText(s corrections.Snapshot, eventID int64) string {
	var changed []string
	for _, field := range []struct{ key, label string }{{"merchant", "магазин"}, {"date", "дата"}, {"total", "сумма"}, {"currency", "валюта"}, {"category", "категория"}, {"items", "позиции"}} {
		if p, ok := s.Provenance[field.key]; ok && p.EventID == eventID {
			label := field.label
			if p.Cleared {
				label += " очищена"
				if field.key == "merchant" {
					label = "магазин очищен"
				}
			}
			changed = append(changed, label)
		}
	}
	var parts []string
	if len(changed) > 0 {
		parts = append(parts, "Обновлено: "+strings.Join(changed, ", ")+".")
	} else {
		parts = append(parts, "Исправления сохранены.")
	}
	if s.SpendProjection != nil {
		amount := "сумма " + strings.ReplaceAll(s.SpendProjection.Amount, ".", ",") + " " + s.CurrencyProjection.Code
		if s.CurrencyProjection.Provenance == currency.Defaulted {
			amount += " (по умолчанию)"
		}
		parts = append(parts, amount+".")
	} else if s.Currency != nil {
		parts = append(parts, "Валюта "+*s.Currency+".")
	}
	count := 0
	for _, item := range s.Items {
		if item.Name != nil && strings.TrimSpace(*item.Name) != "" {
			count++
		}
	}
	parts = append(parts, fmt.Sprintf("Позиций: %d.", count))
	if s.Category != nil {
		label := labels[*s.Category]
		if *s.Category == "other" {
			label = "другое"
		}
		if label != "" {
			parts = append(parts, "Категория: "+label+".")
		}
	}
	if s.Merchant != nil {
		if merchant := cleanMerchant(*s.Merchant); merchant != "" {
			parts = append(parts, "Магазин: "+merchant+".")
		}
	}
	if s.Date != nil && validDate(*s.Date) {
		parts = append(parts, "Дата "+*s.Date+".")
	}
	return plain(strings.Join(parts, " "), MaxTextRunes)
}
