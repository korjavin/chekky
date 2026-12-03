package notifications

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/korjavin/chekky/internal/currency"
	"github.com/korjavin/chekky/internal/spend"
)

const (
	MaxTextRunes   = 480
	StoredEmoji    = "✍" // exact Bot API emoji, without variation selector
	ExtractedEmoji = "👍"
	// UnavailableText is the one fixed notice for ResultUnavailable: no reason,
	// provider, job or receipt detail. The text is part of its ledger identity:
	// a new wording must look up this one as a historical reply, never resend.
	UnavailableText = "Чек сохранён, но распознавание сейчас недоступно. Владельцу бота нужно проверить настройки."
)

type ActionKind string

const (
	Reply    ActionKind = "reply"
	Reaction ActionKind = "reaction"
)

// Action is a serializable intent. ID binds every field except ID itself.
// SourceID/ResultID identify the individual source/result; for album reactions
// they identify the album and a canonical known-member status digest instead.
// Reaction with an empty Emoji clears a previous reaction (constructed by .7
// with NewAction during its ordered late-member recomputation).
type Action struct {
	ID        string
	Kind      ActionKind
	ChatID    int64
	ChatType  string
	MessageID int64
	SourceID  string
	ResultID  string
	Text      string
	Emoji     string
}

func NewAction(a Action) Action { a.ID = ""; a.ID = digest(a); return a }

// Valid rejects altered/unsafe intents before any network call. Authorization
// is separate: Sender must apply the CURRENT Gate, not any persisted decision.
func (a Action) Valid() bool {
	if a.ID == "" || a.ID != NewAction(a).ID || a.SourceID == "" || a.ChatID >= 0 || a.MessageID <= 0 || !group(a.ChatType) {
		return false
	}
	switch a.Kind {
	case Reply:
		return a.Emoji == "" && a.Text != "" && utf8.ValidString(a.Text) && utf8.RuneCountInString(a.Text) <= MaxTextRunes && plain(a.Text, MaxTextRunes) == a.Text && !strings.ContainsAny(a.Text, "<>[]{}*_`@&/\\|#$+")
	case Reaction:
		return a.Text == "" && (a.Emoji == "" || a.Emoji == StoredEmoji || a.Emoji == ExtractedEmoji)
	}
	return false
}

func digest(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func group(t string) bool { return t == "group" || t == "supergroup" }
func validSource(s SourceSnapshot) bool {
	d := s.data
	return d.ID != "" && d.ChatID < 0 && d.MessageID > 0 && group(d.ChatType)
}

// Plan never changes its inputs. ResultOperator/pending/undurable results are
// quiet, except ResultUnavailable's fixed notice; a previous durable useful result may be supplied instead of a failed
// latest attempt. Complete=true is intentionally absent from this contract.
func Plan(source SourceSnapshot, result ResultSnapshot, album *AlbumSnapshot) []Action {
	if !validSource(source) {
		return nil
	}
	s := source.data
	var actions []Action
	if text := replyText(source, result); text != "" {
		actions = append(actions, NewAction(Action{Kind: Reply, ChatID: s.ChatID, ChatType: s.ChatType, MessageID: s.MessageID, SourceID: s.ID, ResultID: resultIdentity(source, result), Text: text}))
	}
	target, emoji, identity, resultID := source, desiredReaction(source, result), s.ID, resultIdentity(source, result)
	if s.AlbumID != "" {
		var ok bool
		target, emoji, resultID, ok = albumReaction(source, result, album)
		if !ok {
			return actions
		}
		identity = "album:" + s.AlbumID
	}
	if emoji != "" && reactionAllowed(target.data, emoji) {
		d := target.data
		// Stored acknowledgment is independent of any extraction attempt.
		if s.AlbumID == "" && emoji == StoredEmoji {
			resultID = ""
		}
		actions = append(actions, NewAction(Action{Kind: Reaction, ChatID: d.ChatID, ChatType: d.ChatType, MessageID: d.MessageID, SourceID: identity, ResultID: resultID, Emoji: emoji}))
	}
	return actions
}

func resultIdentity(s SourceSnapshot, r ResultSnapshot) string {
	if r.durable && r.id != "" && r.sourceID == s.data.ID {
		return r.id
	}
	return ""
}

// A saved-PDF upgrade does not acknowledge storage again merely because its
// selected recognition job changed. This identity is never used for replies.
func albumResultIdentity(s SourceSnapshot, r ResultSnapshot) string {
	if s.data.Kind == PDF && r.sourceID == s.data.ID && r.pdfDeferredID != "" && !useful(s, r) {
		return r.pdfDeferredID
	}
	return resultIdentity(s, r)
}

func desiredReaction(s SourceSnapshot, r ResultSnapshot) string {
	if s.data.Capture != Captured {
		return ""
	}
	if useful(s, r) {
		return ExtractedEmoji
	}
	return StoredEmoji
}

func reactionAllowed(s SourceInput, emoji string) bool {
	return !s.ReactionsKnown || ReactionAvailable(s.AvailableReactions, emoji)
}

// ReactionAvailable checks standard emoji availability from Telegram chat
// metadata. A nil list means all standard emojis; a non-nil list (including
// empty) permits only exact matches of type "emoji". Callers handle unknown
// metadata and reaction clearing separately; this does not validate the emoji
// against Telegram's standard emoji set or grant authorization to send.
func ReactionAvailable(available []ReactionType, emoji string) bool {
	if available == nil {
		return true
	}
	for _, r := range available {
		if r.Type == "emoji" && r.Emoji == emoji {
			return true
		}
	}
	return false
}

func albumReaction(source SourceSnapshot, result ResultSnapshot, album *AlbumSnapshot) (SourceSnapshot, string, string, bool) {
	if album == nil || album.id != source.data.AlbumID || len(album.members) == 0 {
		return SourceSnapshot{}, "", "", false
	}
	members := append([]AlbumMember(nil), album.members...)
	sort.Slice(members, func(i, j int) bool { return members[i].Source.data.MessageID < members[j].Source.data.MessageID })
	var target SourceSnapshot
	allCaptured, allUseful, found := true, true, false
	seen := map[string]bool{}
	var statuses []string
	var previous int64
	for _, m := range members {
		s := m.Source.data
		if !validSource(m.Source) || s.ChatID != source.data.ChatID || s.ChatType != source.data.ChatType || s.AlbumID != album.id || seen[s.ID] || s.MessageID == previous {
			return SourceSnapshot{}, "", "", false
		}
		previous, seen[s.ID] = s.MessageID, true
		if s.ID == source.data.ID {
			found = s.MessageID == source.data.MessageID && s.Capture == source.data.Capture && s.Kind == source.data.Kind && resultIdentity(m.Source, m.Result) == resultIdentity(source, result) && useful(m.Source, m.Result) == useful(source, result)
		}
		if !m.Deleted && target.data.ID == "" {
			target = m.Source
		}
		allCaptured = allCaptured && s.Capture == Captured
		u := useful(m.Source, m.Result)
		allUseful = allUseful && u
		statuses = append(statuses, digest(struct {
			ID              string
			Message         int64
			Capture         CaptureState
			Result          string
			Useful, Deleted bool
		}{s.ID, s.MessageID, s.Capture, albumResultIdentity(m.Source, m.Result), u, m.Deleted}))
	}
	if !found || target.data.ID == "" {
		return SourceSnapshot{}, "", "", false
	}
	emoji := ""
	if allCaptured {
		emoji = StoredEmoji
	}
	if allCaptured && allUseful {
		emoji = ExtractedEmoji
	}
	return target, emoji, digest(statuses), true
}

var exactDecimal = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,11})(\.[0-9]{1,6})?$`)
var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

var labels = map[string]string{
	"groceries": "продукты", "household": "товары для дома", "personal_care": "личная гигиена", "health": "здоровье", "dining": "кафе и рестораны", "transport": "транспорт", "car": "автомобиль", "housing_utilities": "жильё и коммунальные услуги", "clothing": "одежда", "electronics": "электроника", "subscriptions": "подписки", "leisure": "досуг", "travel": "путешествия", "education": "образование",
}

// Taxonomy order breaks count ties in the category list; "other" and unknown
// categories share the last bucket.
var categoryOrder = []string{"groceries", "household", "personal_care", "health", "dining", "transport", "car", "housing_utilities", "clothing", "electronics", "subscriptions", "leisure", "travel", "education", "other"}

// visibleRow checks the entire sanitized name for visible content; leading
// whitespace must not consume a display rune budget.
func visibleRow(row resultRow) bool {
	return row.accepted && clean(row.name, utf8.RuneCountInString(row.name)) != ""
}

func acceptedRows(r ResultSnapshot) (int, string) {
	count, known := 0, 0
	categories := map[string]int{}
	for _, row := range r.rows {
		if !visibleRow(row) {
			continue
		}
		count++
		if _, ok := labels[row.category]; ok {
			categories[row.category]++
			known++
		}
	}
	for category, n := range categories {
		if n*2 > known {
			return count, labels[category]
		}
	}
	return count, "" // other/unknown excluded; no majority or a tie stays unknown
}

func acceptedResult(s SourceSnapshot, r ResultSnapshot) bool {
	return s.data.Capture == Captured && (s.data.Kind == Photo || s.data.Kind == PDF) && resultIdentity(s, r) != "" && (r.state == ResultAccepted || r.state == ResultPartial || r.state == ResultEmpty)
}

func useful(s SourceSnapshot, r ResultSnapshot) bool {
	if !acceptedResult(s, r) || r.state == ResultEmpty {
		return false
	}
	n, _ := acceptedRows(r)
	return n > 0 || exactDecimal.MatchString(r.total) || cleanMerchant(r.merchant) != "" || validDate(r.date) || s.data.Kind == Photo && currencyCode.MatchString(r.currency)
}

// HasUsefulData exposes the planner's accepted, visible-data policy so runtime
// album state and reaction identity use the same definition of useful output.
func HasUsefulData(s SourceSnapshot, r ResultSnapshot) bool { return useful(s, r) }

func validDate(s string) bool { _, err := time.Parse("2006-01-02", s); return err == nil }

func replyText(s SourceSnapshot, r ResultSnapshot) string {
	return receiptReplyText(s, r, currentItems)
}

type replyFormat int

const (
	currentItems   replyFormat = iota // ck-00h.26: item names, coverage warning, category counts
	spendSummary                      // .24: normalized spend, count and majority category
	signedCurrency                    // .20: signed totals, with defaulted EUR marker
	signedUnknown                     // pre-.20: signed totals, unknown currency wording
)

// HistoricalReplies reconstructs released text identities from signed evidence,
// including the original truncation boundary. These actions are lookup-only:
// callers must never send them or reopen their attempt budgets.
func HistoricalReplies(s SourceSnapshot, r ResultSnapshot) []Action {
	var actions []Action
	// PDF replies are keyed by the text-independent output-pdf-v1 upgrade chain.
	if !validSource(s) || s.data.Kind == PDF {
		return nil
	}
	for _, format := range []replyFormat{spendSummary, signedCurrency, signedUnknown} {
		if text := receiptReplyText(s, r, format); text != "" {
			d := s.data
			actions = append(actions, NewAction(Action{Kind: Reply, ChatID: d.ChatID, ChatType: d.ChatType, MessageID: d.MessageID, SourceID: d.ID, ResultID: resultIdentity(s, r), Text: text}))
		}
	}
	return actions
}

func receiptReplyText(s SourceSnapshot, r ResultSnapshot, format replyFormat) string {
	switch s.data.Capture {
	case CaptureOversize:
		return "Файл не сохранён: слишком большой. Пришлите файл меньшего размера или фото."
	case CaptureFailed:
		return "Не удалось сохранить файл. Попробуйте отправить его ещё раз."
	case Captured:
	default:
		return ""
	}
	// Current format only: the notice is never a historical reply identity.
	if r.state == ResultUnavailable {
		if format == currentItems && r.sourceID == s.data.ID && (s.data.Kind == Photo || s.data.Kind == PDF) {
			return UnavailableText
		}
		return ""
	}
	if s.data.Kind == PDF {
		if resultIdentity(s, r) != "" && r.state == ResultPDFRejected && len(r.rows) == 0 && r.merchant == "" && r.date == "" && r.total == "" && r.currency == "" {
			switch r.pdfRejection {
			case PDFRequestSize:
				return "PDF сохранён, но слишком большой для распознавания. Пришлите фото чека."
			case PDFPageLimit:
				return "PDF сохранён, но в нём слишком много страниц для распознавания. Пришлите фото чека."
			case PDFContextLimit:
				return "PDF сохранён, но содержит слишком много данных для распознавания. Пришлите фото чека."
			case PDFInvalidDocument:
				return "PDF сохранён, но его не удалось открыть для распознавания. Пришлите фото чека."
			case PDFEncryptedDocument:
				return "PDF сохранён, но защищён шифрованием. Пришлите PDF без защиты или фото чека."
			}
		}
	}
	if s.data.Kind == Unsupported {
		return "Файл сохранён. Распознавание этого формата пока не поддерживается. Можно прислать фото чека."
	}
	if !acceptedResult(s, r) {
		return ""
	}
	if r.state == ResultEmpty {
		// Even an inconsistent empty snapshot must not blame the photo when it
		// carries useful or rejected/unnamed candidate data.
		if len(r.rows) != 0 || r.merchant != "" || r.date != "" || r.total != "" || r.currency != "" {
			return ""
		}
		if s.data.Kind == PDF {
			return "PDF сохранён, но прочитать данные чека не удалось. Пришлите фото чека."
		}
		return "Не удалось прочитать данные чека. Пришлите, пожалуйста, более чёткое фото."
	}
	if !useful(s, r) {
		return ""
	}
	if format == currentItems {
		return itemsReplyText(s, r)
	}
	// Frozen historical formats: keep byte-for-byte, they are reply identities.
	var parts []string
	n, category := acceptedRows(r)
	if n > 0 {
		parts = append(parts, fmt.Sprintf("позиций: %d", n))
	}
	if amount := amountText(r, format); amount != "" {
		parts = append(parts, amount)
	}
	if category != "" {
		parts = append(parts, "похоже: "+category)
	}
	// Free text is last and bounded, after count/amount/closed taxonomy.
	if merchant := cleanMerchant(r.merchant); merchant != "" {
		parts = append(parts, "магазин: "+merchant)
	}
	if validDate(r.date) {
		parts = append(parts, "дата "+r.date)
	}
	return plain("Удалось прочитать часть данных: "+strings.Join(parts, ", ")+".", MaxTextRunes)
}

func amountText(r ResultSnapshot, format replyFormat) string {
	if !exactDecimal.MatchString(r.total) {
		if currencyCode.MatchString(r.currency) {
			return "валюта " + r.currency
		}
		return ""
	}
	total := r.total
	if format == currentItems || format == spendSummary {
		total = spend.Resolve(&r.total).Amount
	}
	amount := "сумма " + strings.ReplaceAll(total, ".", ",")
	effective := currency.Resolve(&r.currency)
	if format == signedUnknown && effective.Provenance == currency.Defaulted {
		return amount + " (валюта неизвестна)"
	}
	amount += " " + effective.Code
	if effective.Provenance == currency.Defaulted {
		amount += " (по умолчанию)"
	}
	return amount
}

// itemsReplyText says first whether purchases were read, because plain cuts the
// end: items line, coverage warning, category counts, then headers. It never
// claims completeness and does no arithmetic over line amounts.
func itemsReplyText(s SourceSnapshot, r ResultSnapshot) string {
	n, names, counts := 0, []string(nil), map[string]int{}
	for _, row := range r.rows {
		if !visibleRow(row) {
			continue
		}
		n++
		// Sanitize the whole name before the display cut, so leading junk does not
		// eat the budget; a name without letters (digits, punctuation) is skipped.
		if name := plain(cleanFreeText(row.name, utf8.RuneCountInString(row.name)), 30); strings.IndexFunc(name, unicode.IsLetter) >= 0 && len(names) < 3 {
			names = append(names, name)
		}
		category := row.category
		if _, ok := labels[category]; !ok {
			category = "other"
		}
		counts[category]++
	}
	// Rows whose names show nothing readable (digits, punctuation) still count
	// in N, but with no name to show the purchases were not read.
	read := len(names) > 0
	var sentences []string
	if read {
		sentences = append(sentences, fmt.Sprintf("Прочитано позиций: %d. Например: %s.", n, strings.Join(names, ", ")))
		if r.itemsMaybeIncomplete {
			sentences = append(sentences, "Возможно, видны не все позиции.")
		}
		// Iterate the fixed taxonomy, never the map: the text is the identity.
		var order []string
		for _, c := range categoryOrder {
			if counts[c] > 0 {
				order = append(order, c)
			}
		}
		sort.SliceStable(order, func(i, j int) bool { return counts[order[i]] > counts[order[j]] })
		var list []string
		for _, c := range order {
			label := labels[c]
			if label == "" {
				label = "другое"
			}
			list = append(list, fmt.Sprintf("%s %d", label, counts[c]))
		}
		sentences = append(sentences, "Категории: "+strings.Join(list, ", ")+".")
	} else {
		sentences = append(sentences, "Названия покупок прочитать не удалось.")
	}
	var parts []string
	if amount := amountText(r, currentItems); amount != "" {
		parts = append(parts, amount)
	}
	if merchant := cleanMerchant(r.merchant); merchant != "" {
		parts = append(parts, "магазин: "+merchant)
	}
	if validDate(r.date) {
		parts = append(parts, "дата "+r.date)
	}
	if header := strings.Join(parts, ", "); header != "" {
		first, size := utf8.DecodeRuneInString(header)
		sentences = append(sentences, string(unicode.ToUpper(first))+header[size:]+".")
	}
	if !read && s.data.Kind == PDF {
		sentences = append(sentences, "Пришлите фото чека, чтобы учесть покупки.")
	} else if !read {
		sentences = append(sentences, "Пришлите более чёткое фото чека, чтобы учесть покупки.")
	}
	return plain(strings.Join(sentences, " "), MaxTextRunes)
}

// clean removes controls, bidi/format characters and markup/link/mention
// delimiters. Free-text merchants additionally remove automatic entity syntax.
func clean(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if strings.ContainsRune("<>[](){}*_`@&:/\\|", r) {
			return ' '
		}
		return r
	}, s)
	return plain(s, limit)
}

func cleanMerchant(s string) string { return cleanFreeText(s, 80) }

// Merchant and item names are the only free-text values rendered in replies.
// Remove domain, hashtag/cashtag syntax and numeric phone content even without
// parse_mode: Telegram can recognize automatic entities in otherwise plain
// text. Exact typed amounts and dates are formatted separately.
func cleanFreeText(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsNumber(r) || strings.ContainsRune(".#$+", r) {
			return ' '
		}
		return r
	}, s)
	return clean(s, limit)
}

func plain(s string, limit int) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= limit {
			break
		}
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) || r == utf8.RuneError {
			continue
		}
		b.WriteRune(r)
		n++
	}
	return strings.Join(strings.Fields(b.String()), " ")
}
