package notifications

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func row(name, category string) RowInput {
	return RowInput{Accepted: true, Name: ptr(name), Category: category}
}

func TestItemsReplyExactTexts(t *testing.T) {
	headers := func(r *ResultInput) {
		r.Total, r.Currency, r.Merchant, r.Date = ptr("-33.85"), ptr("EUR"), ptr("Synthetic Shop"), ptr("2026-11-02")
	}
	rows := []RowInput{row("Milk", "groceries"), row("Soap", "household"), row("123", "groceries"), row("Bread", "groceries"), row("Gum", "made-up"), row("Tea", "groceries"), row("Cup", "household")}
	for _, tc := range []struct {
		name   string
		kind   InputKind
		change func(*ResultInput)
		want   string
	}{
		{"photo named rows", Photo, func(r *ResultInput) { headers(r); r.Rows = rows },
			"Прочитано позиций: 7. Например: Milk, Soap, Bread. Категории: продукты 4, товары для дома 2, другое 1. Сумма 33,85 EUR, магазин: Synthetic Shop, дата 2026-11-02."},
		{"pdf named rows", PDF, func(r *ResultInput) { headers(r); r.Rows = rows },
			"Прочитано позиций: 7. Например: Milk, Soap, Bread. Категории: продукты 4, товары для дома 2, другое 1. Сумма 33,85 EUR, магазин: Synthetic Shop, дата 2026-11-02."},
		{"count tie keeps taxonomy order", Photo, func(r *ResultInput) {
			r.Rows = []RowInput{row("Fuel", "car"), row("Gum", "other"), row("Milk", "groceries")}
		}, "Прочитано позиций: 3. Например: Fuel, Gum, Milk. Категории: продукты 1, автомобиль 1, другое 1."},
		{"photo header only", Photo, headers,
			"Названия покупок прочитать не удалось. Сумма 33,85 EUR, магазин: Synthetic Shop, дата 2026-11-02. Пришлите более чёткое фото чека, чтобы учесть покупки."},
		{"pdf header only", PDF, headers,
			"Названия покупок прочитать не удалось. Сумма 33,85 EUR, магазин: Synthetic Shop, дата 2026-11-02. Пришлите фото чека, чтобы учесть покупки."},
		{"warning from quarantine or incomplete", Photo, func(r *ResultInput) { r.Rows = rows[:1]; r.ItemsMaybeIncomplete = true },
			"Прочитано позиций: 1. Например: Milk. Возможно, видны не все позиции. Категории: продукты 1."},
		{"no warning without named rows", Photo, func(r *ResultInput) { headers(r); r.ItemsMaybeIncomplete = true },
			"Названия покупок прочитать не удалось. Сумма 33,85 EUR, магазин: Synthetic Shop, дата 2026-11-02. Пришлите более чёткое фото чека, чтобы учесть покупки."},
		{"no readable name means names not read", Photo, func(r *ResultInput) {
			headers(r)
			r.ItemsMaybeIncomplete = true
			r.Rows = []RowInput{row("123", "groceries"), row("+49 ,", "other")}
		}, "Названия покупок прочитать не удалось. Сумма 33,85 EUR, магазин: Synthetic Shop, дата 2026-11-02. Пришлите более чёткое фото чека, чтобы учесть покупки."},
		{"pdf with no readable name", PDF, func(r *ResultInput) { r.Rows = []RowInput{row("4006381333931", "groceries")} },
			"Названия покупок прочитать не удалось. Пришлите фото чека, чтобы учесть покупки."},
		{"hostile names skipped or sanitized", Photo, func(r *ResultInput) {
			r.Rows = []RowInput{row("@admin", "other"), row("https://evil.example/x?#$+", "other"), row("[click](tg://user?id=1) <b>", "other"), row("+49 123 456", "other"), row("`*_`", "other")}
		}, "Прочитано позиций: 4. Например: admin, https evil example x?, click tg user?id= b. Категории: другое 4."}, // markup-only row has no visible name
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, r := sourceInput(), resultInput()
			s.Kind = tc.kind
			r.State = ResultPartial
			tc.change(&r)
			actions := Plan(NewSourceSnapshot(s), NewResultSnapshot(r), nil)
			if got := textOf(actions); got != tc.want {
				t.Fatalf("got  %q\nwant %q", got, tc.want)
			}
			if emojiOf(actions) != ExtractedEmoji {
				t.Fatal("useful reply changed the reaction")
			}
			for _, a := range actions {
				if !a.Valid() {
					t.Fatalf("invalid action %+v", a)
				}
			}
		})
	}
}

func TestItemsReplyBoundedWithHostileLongRows(t *testing.T) {
	r := resultInput()
	r.ItemsMaybeIncomplete = true
	r.Total, r.Merchant = ptr("12.30"), ptr(strings.Repeat("Ж", 200))
	for i := 0; i < 200; i++ {
		r.Rows = append(r.Rows, row("‮@x <b>"+strings.Repeat("Длинное название ", 20), categoryOrder[i%len(categoryOrder)]))
	}
	a := Plan(NewSourceSnapshot(sourceInput()), NewResultSnapshot(r), nil)
	text := textOf(a)
	if utf8.RuneCountInString(text) > MaxTextRunes || !a[0].Valid() {
		t.Fatalf("unbounded or invalid: %q", text)
	}
	if !strings.HasPrefix(text, "Прочитано позиций: 200. Например: ") || !strings.Contains(text, " Возможно, видны не все позиции. Категории: ") {
		t.Fatalf("items line or warning displaced: %q", text)
	}
}

func TestItemsReplyIdentityIsDeterministic(t *testing.T) {
	r := resultInput()
	for _, c := range []string{"car", "groceries", "health", "household", "car", "health", "other", "travel"} {
		r.Rows = append(r.Rows, row("Item", c))
	}
	first := Plan(NewSourceSnapshot(sourceInput()), NewResultSnapshot(r), nil)[0]
	for i := 0; i < 200; i++ {
		if got := Plan(NewSourceSnapshot(sourceInput()), NewResultSnapshot(r), nil)[0]; got.ID != first.ID {
			t.Fatalf("identity changed: %q vs %q", got.Text, first.Text)
		}
	}
	if !strings.Contains(first.Text, "Категории: здоровье 2, автомобиль 2, продукты 1, товары для дома 1, путешествия 1, другое 1.") {
		t.Fatalf("category order: %q", first.Text)
	}
}

func TestFrozenSpendSummaryIsHistorical(t *testing.T) {
	// Literal released wording, not derived from the formatter.
	const released = "Удалось прочитать часть данных: позиций: 1, сумма 1,200 EUR (по умолчанию), похоже: продукты, магазин: Synthetic Shop, дата 2026-11-02."
	r := resultInput()
	r.Total, r.Merchant, r.Date = ptr("1.200"), ptr("Synthetic Shop"), ptr("2026-11-02")
	r.Rows = []RowInput{row("Apples", "groceries")}
	s, rs := NewSourceSnapshot(sourceInput()), NewResultSnapshot(r)
	historical := HistoricalReplies(s, rs)
	if len(historical) != 3 || historical[0].Text != released || !historical[0].Valid() {
		t.Fatalf("frozen format lost: %+v", historical)
	}
	if textOf(Plan(s, rs, nil)) == released {
		t.Fatal("current format still uses the frozen wording")
	}
}
