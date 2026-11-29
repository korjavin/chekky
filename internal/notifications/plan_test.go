package notifications

import (
	"reflect"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

func ptr(s string) *string { return &s }
func sourceInput() SourceInput {
	return SourceInput{ID: "s1", ChatID: -100, ChatType: "supergroup", MessageID: 10, Capture: Captured, Kind: Photo}
}
func resultInput() ResultInput {
	return ResultInput{ID: "r1", SourceID: "s1", Durable: true, State: ResultAccepted}
}
func named(category string) RowInput {
	return RowInput{Accepted: true, Name: ptr("synthetic row"), Category: category}
}
func textOf(actions []Action) string {
	for _, a := range actions {
		if a.Kind == Reply {
			return a.Text
		}
	}
	return ""
}
func emojiOf(actions []Action) string {
	for _, a := range actions {
		if a.Kind == Reaction {
			return a.Emoji
		}
	}
	return ""
}

func TestReceiptPolicies(t *testing.T) {
	for _, tc := range []struct {
		name         string
		changeSource func(*SourceInput)
		changeResult func(*ResultInput)
		contains     []string
		excludes     []string
		emoji        string
		quiet        bool
	}{
		{name: "nullable accepted fields", emoji: StoredEmoji, quiet: true},
		{name: "pending", changeSource: func(s *SourceInput) { s.Capture = CapturePending }, changeResult: func(r *ResultInput) { r.Total = ptr("5.00") }, quiet: true},
		{name: "not yet durable", changeResult: func(r *ResultInput) { r.Durable = false; r.Total = ptr("5.00") }, emoji: StoredEmoji, quiet: true},
		{name: "wrong source", changeResult: func(r *ResultInput) { r.SourceID = "another"; r.Total = ptr("5.00") }, emoji: StoredEmoji, quiet: true},
		{name: "missing result identity", changeResult: func(r *ResultInput) { r.ID = ""; r.Total = ptr("5.00") }, emoji: StoredEmoji, quiet: true},
		{name: "useful partial items", changeResult: func(r *ResultInput) {
			r.State = ResultPartial
			r.Rows = []RowInput{named("groceries"), named("groceries"), {Accepted: false, Name: ptr("rejected"), Category: "car"}, {Accepted: true, Name: nil, Category: "car"}, {Accepted: true, Name: ptr("\u202e\x00\t"), Category: "car"}}
		}, contains: []string{"Прочитано позиций: 2.", "Например: synthetic row, synthetic row.", "Категории: продукты 2."}, excludes: []string{"EUR", "Сумма", "rejected", "Возможно", "всё", "полностью"}, emoji: ExtractedEmoji},
		{name: "header amount no currency", changeResult: func(r *ResultInput) { r.Total = ptr("12.3000") }, contains: []string{"Сумма 12,3000 EUR (по умолчанию)"}, excludes: []string{"валюта неизвестна", "позиций:", "похоже:"}, emoji: ExtractedEmoji},
		{name: "header amount invalid currency", changeResult: func(r *ResultInput) { r.Total = ptr("12.30"); r.Currency = ptr("€") }, contains: []string{"Сумма 12,30 EUR (по умолчанию)"}, excludes: []string{"€"}, emoji: ExtractedEmoji},
		{name: "explicit zero retained", changeResult: func(r *ResultInput) { r.Total = ptr("0.00"); r.Currency = ptr("USD") }, contains: []string{"Сумма 0,00 USD"}, excludes: []string{"по умолчанию"}, emoji: ExtractedEmoji},
		{name: "exact negative magnitude", changeResult: func(r *ResultInput) { r.Total = ptr("-123456789012.000001"); r.Currency = ptr("EUR") }, contains: []string{"Сумма 123456789012,000001 EUR"}, excludes: []string{"по умолчанию", "Сумма -"}, emoji: ExtractedEmoji},
		{name: "negative zero magnitude", changeResult: func(r *ResultInput) { r.Total = ptr("-0.00") }, contains: []string{"Сумма 0,00 EUR (по умолчанию)"}, excludes: []string{"Сумма -"}, emoji: ExtractedEmoji},
		{name: "plus sign rejected", changeResult: func(r *ResultInput) { r.Total = ptr("+1.00") }, quiet: true, emoji: StoredEmoji},
		{name: "currency only", changeResult: func(r *ResultInput) { r.Currency = ptr("GBP") }, contains: []string{"Валюта GBP"}, excludes: []string{"Сумма", "0", "EUR"}, emoji: ExtractedEmoji},
		{name: "date only", changeResult: func(r *ResultInput) { r.Date = ptr("2026-11-03") }, contains: []string{"Дата 2026-11-03"}, excludes: []string{"Сумма", "EUR"}, emoji: ExtractedEmoji},
		{name: "merchant only", changeResult: func(r *ResultInput) { r.Merchant = ptr("Synthetic shop") }, contains: []string{"Магазин: Synthetic shop"}, emoji: ExtractedEmoji},
		{name: "invalid scalar fields cannot invent usefulness", changeResult: func(r *ResultInput) { r.Total = ptr("NaN"); r.Currency = ptr("eur"); r.Date = ptr("2026-02-30") }, quiet: true, emoji: StoredEmoji},
		{name: "scientific amount omitted", changeResult: func(r *ResultInput) { r.Total = ptr("1e3"); r.Rows = []RowInput{named("other")} }, contains: []string{"позиций: 1", "Категории: другое 1."}, excludes: []string{"Сумма", "1e3", "EUR", "похоже:"}, emoji: ExtractedEmoji},
		{name: "empty completed", changeResult: func(r *ResultInput) { r.State = ResultEmpty }, contains: []string{"более чёткое фото"}, emoji: StoredEmoji},
		{name: "partial without useful data is not empty", changeResult: func(r *ResultInput) { r.State = ResultPartial }, quiet: true, emoji: StoredEmoji},
		{name: "inconsistent empty is quiet", changeResult: func(r *ResultInput) { r.State = ResultEmpty; r.Rows = []RowInput{named("groceries")} }, quiet: true, emoji: StoredEmoji},
		{name: "provider auth refusal truncation outage", changeResult: func(r *ResultInput) {
			r.State = ResultOperator
			r.Total = ptr("12.30")
			r.Rows = []RowInput{named("groceries")}
		}, quiet: true, emoji: StoredEmoji},
		{name: "pending result", changeResult: func(r *ResultInput) { r.State = ResultPending }, quiet: true, emoji: StoredEmoji},
		{name: "saved PDF pending", changeSource: func(s *SourceInput) { s.Kind = PDF }, emoji: StoredEmoji, quiet: true},
		{name: "saved unsupported", changeSource: func(s *SourceInput) { s.Kind = Unsupported }, contains: []string{"Файл сохранён", "пока не поддерживается"}, emoji: StoredEmoji},
		{name: "oversize", changeSource: func(s *SourceInput) { s.Capture = CaptureOversize }, contains: []string{"не сохранён", "меньшего размера"}},
		{name: "capture failed", changeSource: func(s *SourceInput) { s.Capture = CaptureFailed }, contains: []string{"Не удалось сохранить", "ещё раз"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, r := sourceInput(), resultInput()
			if tc.changeSource != nil {
				tc.changeSource(&s)
			}
			if tc.changeResult != nil {
				tc.changeResult(&r)
			}
			actions := Plan(NewSourceSnapshot(s), NewResultSnapshot(r), nil)
			text := textOf(actions)
			if tc.quiet && text != "" {
				t.Fatalf("expected quiet text, got %q", text)
			}
			for _, want := range tc.contains {
				if !strings.Contains(text, want) {
					t.Errorf("%q lacks %q", text, want)
				}
			}
			for _, bad := range tc.excludes {
				if strings.Contains(text, bad) {
					t.Errorf("%q contains %q", text, bad)
				}
			}
			if emojiOf(actions) != tc.emoji {
				t.Errorf("emoji %q want %q", emojiOf(actions), tc.emoji)
			}
			for _, a := range actions {
				if !a.Valid() || a.MessageID != s.MessageID || a.ChatID != s.ChatID {
					t.Fatalf("invalid or incorrectly targeted action: %+v", a)
				}
			}
		})
	}
}

func TestCategoryMajorityAmongAcceptedKnownNamedRows(t *testing.T) {
	for _, tc := range []struct {
		name       string
		categories []string
		want       string
	}{
		{"unknown excluded", []string{"groceries", "other", "other", "untrusted-category"}, "продукты"},
		{"tie", []string{"groceries", "car", "other"}, ""},
		{"plurality not majority", []string{"groceries", "groceries", "car", "health"}, ""},
		{"majority", []string{"groceries", "groceries", "car"}, "продукты"},
		{"all unknown", []string{"other", "other", "made-up"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := resultInput()
			for _, c := range tc.categories {
				r.Rows = append(r.Rows, named(c))
			}
			r.Rows = append(r.Rows, RowInput{Accepted: false, Name: ptr("not accepted"), Category: "car"}, RowInput{Accepted: true, Category: "car"})
			count, category := acceptedRows(NewResultSnapshot(r))
			if count != len(tc.categories) || category != tc.want {
				t.Fatalf("count=%d category=%q", count, category)
			}
		})
	}
	for category, label := range labels {
		r := resultInput()
		r.Rows = []RowInput{named(category)}
		if text := textOf(Plan(NewSourceSnapshot(sourceInput()), NewResultSnapshot(r), nil)); !strings.Contains(text, "Категории: "+label+" 1.") {
			t.Errorf("missing fixed translation %s", category)
		}
	}
}

func TestUntrustedStringsAreBoundedAndNotCommands(t *testing.T) {
	s := NewSourceSnapshot(sourceInput())
	r := resultInput()
	r.Merchant = ptr("\u202e\u2066\x00\x1b[31m<b>SHOP</b> [click](tg://user?id=1) @everyone `x` **x**\n" + strings.Repeat("Ж", 10000))
	r.Total = ptr("12.30\u202e")
	r.Currency = ptr("EUR<script>")
	r.Date = ptr("tomorrow @owner")
	r.Rows = []RowInput{named("groceries")}
	text := textOf(Plan(s, NewResultSnapshot(r), nil))
	if utf8.RuneCountInString(text) > MaxTextRunes || !utf8.ValidString(text) {
		t.Fatal("unbounded output")
	}
	if strings.ContainsAny(text, "<>[]{}*_`@&/\\|") || strings.Contains(text, "сумма") || strings.Contains(text, "EUR") || strings.Contains(text, "tomorrow") {
		t.Fatalf("injected text: %q", text)
	}
	for _, ch := range text {
		if unicode.IsControl(ch) || unicode.In(ch, unicode.Cf) {
			t.Fatal("control/bidi leaked")
		}
	}
	if !strings.HasPrefix(text, "Прочитано позиций: 1. Например: synthetic row. Категории: продукты 1.") {
		t.Fatalf("low priority free text displaced count/category: %q", text)
	}
}

func TestMerchantAutomaticEntitySyntaxIsRemoved(t *testing.T) {
	for _, tc := range []struct{ merchant, want string }{
		{"rewe.de", "rewe de"},
		{"evil-shop.ru", "evil-shop ru"},
		{"#promo", "promo"},
		{"$BTC", "BTC"},
		{"Shop +49 123456789", "Shop"},
		{"Shop 0049-123456789", "Shop -"},
		{"Shop １２３４５６７８９", "Shop"},
	} {
		t.Run(tc.merchant, func(t *testing.T) {
			r := resultInput()
			r.Merchant = ptr(tc.merchant)
			actions := Plan(NewSourceSnapshot(sourceInput()), NewResultSnapshot(r), nil)
			if text := textOf(actions); text != "Названия покупок прочитать не удалось. Магазин: "+tc.want+". Пришлите более чёткое фото чека, чтобы учесть покупки." {
				t.Fatalf("automatic entity syntax retained: %q", text)
			}
			for _, a := range actions {
				if !a.Valid() {
					t.Fatal("sanitized action invalid")
				}
			}
		})
	}
	r := resultInput()
	r.Merchant = ptr("+49 123456789")
	if actions := Plan(NewSourceSnapshot(sourceInput()), NewResultSnapshot(r), nil); textOf(actions) != "" || emojiOf(actions) != StoredEmoji {
		t.Fatal("phone-only merchant became a useful reply")
	}
	// A digits-only accepted name is still useful, but no purchase name was read.
	r.Rows = []RowInput{{Accepted: true, Name: ptr("123"), Category: "other"}}
	if text := textOf(Plan(NewSourceSnapshot(sourceInput()), NewResultSnapshot(r), nil)); text != "Названия покупок прочитать не удалось. Пришлите более чёткое фото чека, чтобы учесть покупки." {
		t.Fatal("merchant policy affected accepted row counting")
	}
}

func TestSnapshotsCopyAndActionsHaveStableIdentity(t *testing.T) {
	si, ri := sourceInput(), resultInput()
	si.ReactionsKnown = true
	si.AvailableReactions = []ReactionType{{Type: "emoji", Emoji: StoredEmoji}}
	name, merchant := "Milk", "Shop"
	ri.Merchant = &merchant
	ri.Rows = []RowInput{{Accepted: true, Name: &name, Category: "groceries"}}
	s, r := NewSourceSnapshot(si), NewResultSnapshot(ri)
	before := Plan(s, r, nil)
	name = ""
	merchant = ""
	ri.Rows[0].Category = "car"
	si.AvailableReactions[0].Emoji = ExtractedEmoji
	if after := Plan(s, r, nil); !reflect.DeepEqual(before, after) {
		t.Fatal("constructor retained mutable input")
	}
	a := before[0]
	a.Text += " altered"
	if a.Valid() {
		t.Fatal("altered action identity accepted")
	}
	a = before[0]
	a.ID = ""
	if NewAction(a).ID != before[0].ID {
		t.Fatal("identity is not deterministic")
	}
	for _, f := range []func(*Action){func(a *Action) { a.MessageID++ }, func(a *Action) { a.SourceID = "different" }, func(a *Action) { a.ResultID = "different" }, func(a *Action) { a.Kind = Reaction }} {
		a = before[0]
		f(&a)
		if NewAction(a).ID == before[0].ID {
			t.Fatal("identity missed action field")
		}
	}
}

func TestReactionAvailable(t *testing.T) {
	for _, tc := range []struct {
		name      string
		available []ReactionType
		emoji     string
		want      bool
	}{
		{"nil permits standard stored", nil, StoredEmoji, true},
		{"nil permits standard extracted", nil, ExtractedEmoji, true},
		{"empty permits none", []ReactionType{}, StoredEmoji, false},
		{"listed exact stored", []ReactionType{{Type: "emoji", Emoji: StoredEmoji}}, StoredEmoji, true},
		{"listed exact extracted", []ReactionType{{Type: "emoji", Emoji: ExtractedEmoji}}, ExtractedEmoji, true},
		{"unlisted standard", []ReactionType{{Type: "emoji", Emoji: ExtractedEmoji}}, StoredEmoji, false},
		{"custom is not standard", []ReactionType{{Type: "custom_emoji", Emoji: StoredEmoji}}, StoredEmoji, false},
		{"variation selector is not exact", []ReactionType{{Type: "emoji", Emoji: "✍️"}}, StoredEmoji, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ReactionAvailable(tc.available, tc.emoji); got != tc.want {
				t.Fatalf("ReactionAvailable = %t; want %t", got, tc.want)
			}
		})
	}
}

func TestAcceptedRowVisibilityHasNoDisplayLimit(t *testing.T) {
	for _, tc := range []struct {
		name, rowName     string
		accepted, visible bool
		example           string
	}{
		{"whitespace prefix", strings.Repeat(" ", 80) + "Milk", true, true, "\u041f\u0440\u043e\u0447\u0438\u0442\u0430\u043d\u043e \u043f\u043e\u0437\u0438\u0446\u0438\u0439: 1. \u041d\u0430\u043f\u0440\u0438\u043c\u0435\u0440: Milk. \u041a\u0430\u0442\u0435\u0433\u043e\u0440\u0438\u0438: \u043f\u0440\u043e\u0434\u0443\u043a\u0442\u044b 1."},
		{"newline prefix", "\n\t" + strings.Repeat(" ", 80) + "Milk\n", true, true, "\u041f\u0440\u043e\u0447\u0438\u0442\u0430\u043d\u043e \u043f\u043e\u0437\u0438\u0446\u0438\u0439: 1. \u041d\u0430\u043f\u0440\u0438\u043c\u0435\u0440: Milk. \u041a\u0430\u0442\u0435\u0433\u043e\u0440\u0438\u0438: \u043f\u0440\u043e\u0434\u0443\u043a\u0442\u044b 1."},
		{"control and bidi prefix", "\x00\x1b\u202e" + strings.Repeat(" ", 80) + "Milk", true, true, "\u041f\u0440\u043e\u0447\u0438\u0442\u0430\u043d\u043e \u043f\u043e\u0437\u0438\u0446\u0438\u0439: 1. \u041d\u0430\u043f\u0440\u0438\u043c\u0435\u0440: Milk. \u041a\u0430\u0442\u0435\u0433\u043e\u0440\u0438\u0438: \u043f\u0440\u043e\u0434\u0443\u043a\u0442\u044b 1."},
		{"sanitized delimiter prefix", strings.Repeat("<@>", 80) + "Milk", true, true, "\u041f\u0440\u043e\u0447\u0438\u0442\u0430\u043d\u043e \u043f\u043e\u0437\u0438\u0446\u0438\u0439: 1. \u041d\u0430\u043f\u0440\u0438\u043c\u0435\u0440: Milk. \u041a\u0430\u0442\u0435\u0433\u043e\u0440\u0438\u0438: \u043f\u0440\u043e\u0434\u0443\u043a\u0442\u044b 1."},
		{"only whitespace", strings.Repeat(" ", 80) + "\n\t", true, false, ""},
		{"only controls and bidi", "\x00\x1b\u202e\u2066\n", true, false, ""},
		{"visible punctuation retained", "<@> [] ** ``,", true, true, "\u041d\u0430\u0437\u0432\u0430\u043d\u0438\u044f \u043f\u043e\u043a\u0443\u043f\u043e\u043a \u043f\u0440\u043e\u0447\u0438\u0442\u0430\u0442\u044c \u043d\u0435 \u0443\u0434\u0430\u043b\u043e\u0441\u044c. \u041f\u0440\u0438\u0448\u043b\u0438\u0442\u0435 \u0431\u043e\u043b\u0435\u0435 \u0447\u0451\u0442\u043a\u043e\u0435 \u0444\u043e\u0442\u043e \u0447\u0435\u043a\u0430, \u0447\u0442\u043e\u0431\u044b \u0443\u0447\u0435\u0441\u0442\u044c \u043f\u043e\u043a\u0443\u043f\u043a\u0438."},
		{"no visible name after sanitizing", "<@> [] ** ``", true, false, ""},
		{"rejected named row", strings.Repeat(" ", 80) + "Milk", false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := resultInput()
			r.Rows = []RowInput{{Accepted: tc.accepted, Name: ptr(tc.rowName), Category: "groceries"}}
			snapshot := NewResultSnapshot(r)
			count, category := acceptedRows(snapshot)
			actions := Plan(NewSourceSnapshot(sourceInput()), snapshot, nil)
			if tc.accepted && tc.visible {
				if count != 1 || category != "продукты" || textOf(actions) != tc.example || emojiOf(actions) != ExtractedEmoji {
					t.Fatalf("accepted visible row lost: count=%d category=%q actions=%+v", count, category, actions)
				}
			} else if count != 0 || category != "" || textOf(actions) != "" || emojiOf(actions) != StoredEmoji {
				t.Fatalf("unnamed/rejected row counted: count=%d category=%q actions=%+v", count, category, actions)
			}
		})
	}
	// Visible prefixed names also participate in the category majority.
	r := resultInput()
	r.Rows = []RowInput{
		{Accepted: true, Name: ptr(strings.Repeat(" ", 80) + "Milk"), Category: "groceries"},
		{Accepted: true, Name: ptr("\n" + strings.Repeat(" ", 80) + "Bread"), Category: "groceries"},
		named("health"),
	}
	count, category := acceptedRows(NewResultSnapshot(r))
	if count != 3 || category != "продукты" {
		t.Fatalf("prefix changed known-category majority: count=%d category=%q", count, category)
	}
}

func TestKnownReactionAvailability(t *testing.T) {
	for _, tc := range []struct {
		name      string
		known     bool
		reactions []ReactionType
		want      string
	}{
		{"unknown checked by sender", false, []ReactionType{}, StoredEmoji},
		{"omitted allows all", true, nil, StoredEmoji},
		{"empty allows none", true, []ReactionType{}, ""},
		{"explicit exact emoji", true, []ReactionType{{Type: "emoji", Emoji: "✍"}}, StoredEmoji},
		{"variation selector not exact", true, []ReactionType{{Type: "emoji", Emoji: "✍️"}}, ""},
		{"custom not standard", true, []ReactionType{{Type: "custom_emoji", Emoji: "✍"}}, ""},
		{"no fallback chatter", true, []ReactionType{{Type: "emoji", Emoji: ExtractedEmoji}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			si := sourceInput()
			si.ReactionsKnown = tc.known
			si.AvailableReactions = tc.reactions
			a := Plan(NewSourceSnapshot(si), ResultSnapshot{}, nil)
			if emojiOf(a) != tc.want || textOf(a) != "" {
				t.Fatalf("actions %+v", a)
			}
		})
	}
}

func TestAlbumAggregateAndIndividualReplies(t *testing.T) {
	s1, s2 := sourceInput(), sourceInput()
	s1.AlbumID = "album"
	s2.ID = "s2"
	s2.MessageID = 11
	s2.AlbumID = "album"
	r1, r2 := resultInput(), resultInput()
	r1.Total = ptr("1.00")
	r2.ID = "r2"
	r2.SourceID = "s2"
	r2.Total = ptr("2.00")
	makeMembers := func() []AlbumMember {
		return []AlbumMember{{Source: NewSourceSnapshot(s2), Result: NewResultSnapshot(r2)}, {Source: NewSourceSnapshot(s1), Result: NewResultSnapshot(r1)}}
	}
	for _, tc := range []struct {
		name   string
		change func([]AlbumMember) []AlbumMember
		want   string
		target int64
	}{
		{"all useful", nil, ExtractedEmoji, 10},
		{"mixed empty", func(m []AlbumMember) []AlbumMember {
			r := r2
			r.State = ResultEmpty
			r.Total = nil
			m[0].Result = NewResultSnapshot(r)
			return m
		}, StoredEmoji, 10},
		{"provider failed member", func(m []AlbumMember) []AlbumMember {
			r := r2
			r.State = ResultOperator
			m[0].Result = NewResultSnapshot(r)
			return m
		}, StoredEmoji, 10},
		{"capture failed member", func(m []AlbumMember) []AlbumMember {
			s := s2
			s.Capture = CaptureFailed
			m[0].Source = NewSourceSnapshot(s)
			return m
		}, "", 0},
		{"late pending member", func(m []AlbumMember) []AlbumMember {
			s := s2
			s.ID = "s3"
			s.MessageID = 12
			s.Capture = CapturePending
			return append(m, AlbumMember{Source: NewSourceSnapshot(s)})
		}, "", 0},
		{"deleted first", func(m []AlbumMember) []AlbumMember { m[1].Deleted = true; return m }, ExtractedEmoji, 11},
		{"all deleted", func(m []AlbumMember) []AlbumMember { m[0].Deleted = true; m[1].Deleted = true; return m }, "", 0},
		{"duplicate", func(m []AlbumMember) []AlbumMember { return append(m, m[0]) }, "", 0},
		{"cross chat", func(m []AlbumMember) []AlbumMember {
			s := s2
			s.ChatID = -200
			m[0].Source = NewSourceSnapshot(s)
			return m
		}, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			members := makeMembers()
			if tc.change != nil {
				members = tc.change(members)
			}
			album := NewAlbumSnapshot("album", members)
			a := Plan(NewSourceSnapshot(s1), NewResultSnapshot(r1), &album)
			if emojiOf(a) != tc.want {
				t.Fatalf("emoji %q want %q", emojiOf(a), tc.want)
			}
			for _, action := range a {
				if action.Kind == Reply && action.MessageID != 10 {
					t.Fatal("reply not to own source")
				}
				if action.Kind == Reaction && action.MessageID != tc.target {
					t.Fatal("wrong aggregate target")
				}
			}
		})
	}
	album := NewAlbumSnapshot("album", makeMembers())
	a, b := Plan(NewSourceSnapshot(s1), NewResultSnapshot(r1), &album), Plan(NewSourceSnapshot(s2), NewResultSnapshot(r2), &album)
	if a[0].MessageID != 10 || b[0].MessageID != 11 || a[1] != b[1] {
		t.Fatal("individual quotes or shared stable reaction differ")
	}
	members := makeMembers()
	swapped := NewAlbumSnapshot("album", []AlbumMember{members[1], members[0]})
	members[0] = AlbumMember{}
	if got := Plan(NewSourceSnapshot(s1), NewResultSnapshot(r1), &swapped); !reflect.DeepEqual(a, got) {
		t.Fatal("album ordering or input mutation affects stable actions")
	}
	if emojiOf(Plan(NewSourceSnapshot(s1), NewResultSnapshot(r1), nil)) != "" {
		t.Fatal("individual album reaction without aggregate")
	}
	if emojiOf(Plan(NewSourceSnapshot(s1), ResultSnapshot{}, &album)) != "" {
		t.Fatal("inconsistent current result and album member accepted")
	}
	other := NewAlbumSnapshot("wrong", makeMembers())
	if emojiOf(Plan(NewSourceSnapshot(s1), NewResultSnapshot(r1), &other)) != "" {
		t.Fatal("wrong album accepted")
	}
	// A late member changes aggregate identity even if all known results are useful.
	s3 := s2
	s3.ID = "s3"
	s3.MessageID = 12
	r3 := r2
	r3.ID = "r3"
	r3.SourceID = "s3"
	late := NewAlbumSnapshot("album", append(makeMembers(), AlbumMember{Source: NewSourceSnapshot(s3), Result: NewResultSnapshot(r3)}))
	if c := Plan(NewSourceSnapshot(s1), NewResultSnapshot(r1), &late); c[1].ID == a[1].ID {
		t.Fatal("late member did not change reaction identity")
	}
}

func TestPlannerAndActionRejectInvalidTargets(t *testing.T) {
	for _, tc := range []struct {
		id   int64
		kind string
	}{{100, "private"}, {-100, "private"}, {-100, "channel"}, {0, "group"}} {
		s := sourceInput()
		s.ChatID = tc.id
		s.ChatType = tc.kind
		if a := Plan(NewSourceSnapshot(s), ResultSnapshot{}, nil); len(a) != 0 {
			t.Fatalf("planned for invalid target %+v", tc)
		}
	}
	for _, text := range []string{"@mention", "<b>bad</b>", "x\u202ey", strings.Repeat("x", MaxTextRunes+1), "x\ny"} {
		a := NewAction(Action{Kind: Reply, ChatID: -100, ChatType: "group", MessageID: 10, SourceID: "s", Text: text})
		if a.Valid() {
			t.Fatalf("accepted unsafe action %q", text)
		}
	}
}
