package notifications

import (
	"strings"
	"testing"
)

func TestPDFNotificationsKeepKindAndAcceptedResultPolicy(t *testing.T) {
	for _, tc := range []struct {
		name        string
		state       ResultState
		change      func(*ResultInput)
		text, emoji string
	}{
		{"pending", ResultPending, nil, "", StoredEmoji},
		{"operator", ResultOperator, func(r *ResultInput) { r.Total = ptr("12.30") }, "", StoredEmoji},
		{"unavailable", ResultUnavailable, func(r *ResultInput) { r.Total = ptr("12.30") }, UnavailableText, StoredEmoji},
		{"empty", ResultEmpty, nil, "PDF сохранён, но прочитать данные чека не удалось. Пришлите фото чека.", StoredEmoji},
		{"currency_only", ResultPartial, func(r *ResultInput) { r.Currency = ptr("EUR") }, "", StoredEmoji},
		{"null", ResultPartial, nil, "", StoredEmoji},
		{"header", ResultPartial, func(r *ResultInput) { r.Total = ptr("-123456789012.000001") }, "Названия покупок прочитать не удалось. Сумма 123456789012,000001 EUR (по умолчанию). Пришлите фото чека, чтобы учесть покупки.", ExtractedEmoji},
		{"named_row", ResultPartial, func(r *ResultInput) { r.Rows = []RowInput{named("groceries")} }, "Прочитано позиций: 1. Например: synthetic row. Категории: продукты 1.", ExtractedEmoji},
		{"unnamed_row", ResultPartial, func(r *ResultInput) { r.Rows = []RowInput{{Accepted: true, Category: "groceries"}} }, "", StoredEmoji},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, r := sourceInput(), resultInput()
			s.Kind = PDF
			r.State = tc.state
			if tc.change != nil {
				tc.change(&r)
			}
			ss, rs := NewSourceSnapshot(s), NewResultSnapshot(r)
			a := Plan(ss, rs, nil)
			if ss.data.Kind != PDF || emojiOf(a) != tc.emoji || (tc.text == "" && textOf(a) != "") || (tc.text != "" && !strings.Contains(textOf(a), tc.text)) {
				t.Fatal("wrong native PDF plan")
			}
			if strings.Contains(textOf(a), "пока не поддерживается") || len(HistoricalReplies(ss, rs)) != 0 {
				t.Fatal("native PDF used historical deferred/photo reply")
			}
		})
	}
}

func TestUnavailableNoticeIsFixedCurrentOnlyAndNeverSuccess(t *testing.T) {
	s, r := sourceInput(), resultInput()
	r.State, r.Durable, r.ID = ResultUnavailable, false, ""
	ss, rs := NewSourceSnapshot(s), NewResultSnapshot(r)
	a := Plan(ss, rs, nil)
	if textOf(a) != UnavailableText || emojiOf(a) != StoredEmoji || len(HistoricalReplies(ss, rs)) != 0 {
		t.Fatal("wrong park notice plan")
	}
	for _, x := range a {
		if !x.Valid() || x.ResultID != "" {
			t.Fatal("park notice invalid or bound to a result")
		}
	}
	for _, change := range []func(*SourceInput){
		func(s *SourceInput) { s.Kind = Unsupported },
		func(s *SourceInput) { s.Capture = CapturePending },
	} {
		s := sourceInput()
		change(&s)
		if textOf(Plan(NewSourceSnapshot(s), rs, nil)) == UnavailableText {
			t.Fatal("park notice for an unsaved or unsupported source")
		}
	}
	foreign := r
	foreign.SourceID = "s2"
	if textOf(Plan(ss, NewResultSnapshot(foreign), nil)) != "" {
		t.Fatal("park notice from another source's result")
	}
}

func TestPDFTypedRejectionMappingAndQuietInvalidSnapshots(t *testing.T) {
	// Reserved enums exercise local dispatch only, not live provider detection.
	for _, reason := range []PDFRejection{PDFRequestSize, PDFPageLimit, PDFContextLimit, PDFInvalidDocument, PDFEncryptedDocument} {
		t.Run(string(reason), func(t *testing.T) {
			s, r := sourceInput(), resultInput()
			s.Kind = PDF
			r.State = ResultPDFRejected
			r.PDFRejection = reason
			ss, rs := NewSourceSnapshot(s), NewResultSnapshot(r)
			if textOf(Plan(ss, rs, nil)) == "" || emojiOf(Plan(ss, rs, nil)) != StoredEmoji {
				t.Fatal("typed rejection lost saved guidance")
			}
			for _, change := range []func(*ResultInput){
				func(r *ResultInput) { r.Durable = false },
				func(r *ResultInput) { r.SourceID = "foreign" },
				func(r *ResultInput) { r.State = ResultOperator },
				func(r *ResultInput) { r.PDFRejection = "unknown" },
				func(r *ResultInput) { r.Total = ptr("1.00") },
				func(r *ResultInput) { r.Rows = []RowInput{named("groceries")} },
			} {
				bad := r
				change(&bad)
				if textOf(Plan(ss, NewResultSnapshot(bad), nil)) != "" {
					t.Fatal("inconsistent rejection blamed file")
				}
			}
			s.Capture = CaptureFailed
			if textOf(Plan(NewSourceSnapshot(s), rs, nil)) != "Не удалось сохранить файл. Попробуйте отправить его ещё раз." {
				t.Fatal("capture failure claimed saved")
			}
		})
	}
}

func TestPDFAndPhotoMixedAlbumAggregate(t *testing.T) {
	photo, pdf := sourceInput(), sourceInput()
	photo.AlbumID = "mixed"
	pdf.ID = "s2"
	pdf.MessageID = 11
	pdf.Kind = PDF
	pdf.AlbumID = "mixed"
	pr, dr := resultInput(), resultInput()
	pr.Total = ptr("1.00")
	dr.ID = "r2"
	dr.SourceID = "s2"
	dr.Rows = []RowInput{named("groceries")}
	ps, ds := NewSourceSnapshot(photo), NewSourceSnapshot(pdf)
	for _, state := range []ResultState{ResultPending, ResultOperator, ResultEmpty, ResultAccepted} {
		dr.State = state
		if state == ResultEmpty {
			dr.Rows = nil
		} else {
			dr.Rows = []RowInput{named("groceries")}
		}
		prs, drs := NewResultSnapshot(pr), NewResultSnapshot(dr)
		album := NewAlbumSnapshot("mixed", []AlbumMember{{Source: ps, Result: prs}, {Source: ds, Result: drs}})
		a := Plan(ds, drs, &album)
		want := StoredEmoji
		if state == ResultAccepted {
			want = ExtractedEmoji
		}
		if emojiOf(a) != want {
			t.Fatal("mixed album success ignored PDF state")
		}
		for _, action := range a {
			if action.Kind == Reaction && action.MessageID != photo.MessageID {
				t.Fatal("aggregate lost canonical target")
			}
		}
	}
}

func TestPDFDeferredAlbumIdentityIsReactionOnly(t *testing.T) {
	photo, pdf := sourceInput(), sourceInput()
	photo.AlbumID = "mixed"
	pdf.ID = "s2"
	pdf.MessageID = 11
	pdf.Kind = PDF
	pdf.AlbumID = "mixed"
	pr, legacy := resultInput(), resultInput()
	pr.Total = ptr("1.00")
	legacy.ID = "legacy-unsupported"
	legacy.SourceID = pdf.ID
	legacy.State = ResultPending
	ps, ds := NewSourceSnapshot(photo), NewSourceSnapshot(pdf)
	reaction := func(r ResultInput) Action {
		album := NewAlbumSnapshot("mixed", []AlbumMember{{Source: ps, Result: NewResultSnapshot(pr)}, {Source: ds, Result: NewResultSnapshot(r)}})
		for _, a := range Plan(ds, NewResultSnapshot(r), &album) {
			if a.Kind == Reaction {
				return a
			}
		}
		return Action{}
	}
	baseline := reaction(legacy)
	if baseline.Emoji != StoredEmoji {
		t.Fatal("invalid historical album fixture")
	}
	for _, state := range []ResultState{ResultPending, ResultOperator, ResultEmpty, ResultPDFRejected} {
		r := ResultInput{SourceID: pdf.ID, State: state, PDFDeferredID: legacy.ID}
		if state == ResultEmpty || state == ResultPDFRejected {
			r.ID = "native-result"
			r.Durable = true
			r.PDFRejection = PDFRequestSize
		}
		if reaction(r) != baseline {
			t.Fatal("non-useful PDF upgrade changed album acknowledgment")
		}
		if state == ResultPending || state == ResultOperator {
			if textOf(Plan(ds, NewResultSnapshot(r), nil)) != "" {
				t.Fatal("reaction continuity enabled historical reply")
			}
		} else {
			for _, a := range Plan(ds, NewResultSnapshot(r), nil) {
				if a.Kind == Reply && a.ResultID != "native-result" {
					t.Fatal("reply selected historical PDF result")
				}
			}
		}
	}
	r := ResultInput{ID: "native-result", SourceID: pdf.ID, Durable: true, State: ResultPartial, Rows: []RowInput{named("groceries")}, PDFDeferredID: legacy.ID}
	if reaction(r).Emoji != ExtractedEmoji || reaction(r).ID == baseline.ID {
		t.Fatal("legacy reaction identity suppressed native success")
	}
}
