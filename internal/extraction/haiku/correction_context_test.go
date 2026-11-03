package haiku

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/korjavin/chekky/internal/corrections"
)

func TestCorrectionProposalSealedAndPreservesClears(t *testing.T) {
	in := correctionInput()
	p := corrections.Patch{Currency: corrections.Field{Present: true}, Category: corrections.Field{Present: true}, Items: []corrections.ItemOperation{{Kind: "change", ID: "m:3:2", Patch: corrections.ItemPatch{Quantity: corrections.Field{Present: true}, LineTotal: cf("1.99")}}}}
	var payload map[string]any
	_ = json.Unmarshal([]byte(correctionPayload(p)), &payload)
	payload["kind"], payload["question"] = "clarify", "Очистить валюту и категорию и исправить вторую позицию?"
	r, err := clientFor(t, response(mustCorrectionJSON(payload), "end_turn"), 200).InterpretCorrection(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	d := checkedCorrection(t, r)
	if d.Kind != "clarify" || d.Patch != nil || d.Proposal == nil || !reflect.DeepEqual(d.Proposal.Patch, p) || d.Proposal.Snapshot.Revision != in.Snapshot.Revision {
		t.Fatal("proposal not sealed/bound")
	}
	// Neither caller-owned input nor one Checked copy can change the capability.
	*in.Snapshot.Merchant = "mutated caller"
	*d.Proposal.Patch.Items[0].Patch.LineTotal.Value = "999"
	d.Proposal.Snapshot.Items[0].ID = "m:999:1"
	again := checkedCorrection(t, r)
	if *again.Proposal.Snapshot.Merchant == "mutated caller" || *again.Proposal.Patch.Items[0].Patch.LineTotal.Value != "1.99" || again.Proposal.Snapshot.Items[0].ID != "m:3:1" {
		t.Fatal("mutable proposal capability")
	}
	answer := correctionInput()
	answer.Text = "Ла!"
	answer.Context = &corrections.AnswerContext{Question: again.Question, OriginalText: "очистить валюту и категорию и исправить позицию", OriginalTime: in.MessageTime, Proposal: again.Proposal}
	// Confirmation uses the validated baseline, with no provider invention.
	confirmed, err := clientFor(t, "not called", 500).InterpretCorrection(context.Background(), answer)
	if err != nil {
		t.Fatal(err)
	}
	got := checkedCorrection(t, confirmed)
	if got.Kind != "apply" || got.Revision != answer.Snapshot.Revision || !reflect.DeepEqual(*got.Patch, p) {
		t.Fatal("proposal clear/omission/item semantics changed")
	}
}

func TestCorrectionQuestionRejectsTaxonomyAndNonRussianText(t *testing.T) {
	for _, q := range []string{"Изменить категорию на одежду (clothing)?", "Change category?", "Изменить category?", "Изменить категорию на clothing?"} {
		t.Run(q, func(t *testing.T) {
			r, err := clientFor(t, response(mustCorrectionJSON(map[string]any{"kind": "clarify", "question": q, "patch": nil}), "end_turn"), 200).InterpretCorrection(context.Background(), correctionInput())
			if err == nil || checkedCorrection(t, r).Kind != "error" {
				t.Fatal("question semantics silently stripped or exposed")
			}
		})
	}
}

func TestCorrectionRussianQuestionPreservesReceiptDataAndCurrency(t *testing.T) {
	for _, question := range []string{"Какую позицию изменить: Milch или Brot?", "Указать EUR?", "Магазин Synthetik Markt?"} {
		t.Run(question, func(t *testing.T) {
			in := correctionInput()
			in.Snapshot.Merchant = cp("Synthetik Markt")
			in.Snapshot.Items[0].Name = cp("Milch")
			in.Snapshot.Items[1].Name = cp("Brot")
			r, err := clientFor(t, response(mustCorrectionJSON(map[string]any{"kind": "clarify", "question": question, "patch": nil}), "end_turn"), 200).InterpretCorrection(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			d := checkedCorrection(t, r)
			if d.Kind != "clarify" || d.Question != question {
				t.Fatal("Russian question lost data meaning")
			}
		})
	}
}

func TestCorrectionContextRejectsForeignOrMalformedProposal(t *testing.T) {
	for _, mode := range []string{"foreign", "unknown_item", "taxonomy", "decimal", "date", "omission", "oversized_legacy"} {
		t.Run(mode, func(t *testing.T) {
			in := correctionInput()
			in.Text = "Да"
			p := &corrections.Proposal{Snapshot: in.Snapshot, Patch: corrections.Patch{Category: cf("clothing")}}
			in.Context = &corrections.AnswerContext{Question: "Изменить категорию?", OriginalText: "категория одежды", OriginalTime: in.MessageTime, Proposal: p}
			switch mode {
			case "foreign":
				p.Snapshot.Revision.SourceID++
			case "unknown_item":
				p.Patch = corrections.Patch{Items: []corrections.ItemOperation{{Kind: "remove", ID: "m:99:1"}}}
			case "taxonomy":
				p.Patch.Category = cf("unknown")
			case "decimal":
				p.Patch = corrections.Patch{Total: cf("1e3")}
			case "date":
				p.Patch = corrections.Patch{Date: cf("2026-02-30")}
			case "omission":
				p.Patch = corrections.Patch{Category: corrections.Field{Value: cp("clothing")}}
			case "oversized_legacy":
				in.Context.Proposal = nil
				in.Context.OriginalText = strings.Repeat("x", corrections.MaxTextBytes+1)
			}
			r, err := clientFor(t, "not called", 500).InterpretCorrection(context.Background(), in)
			if err == nil || checkedCorrection(t, r).Kind != "error" {
				t.Fatal("invalid proposal accepted")
			}
		})
	}
}

func TestCorrectionStaleItemProposalCannotAcquireFreshRevision(t *testing.T) {
	in := correctionInput()
	in.Text = "да"
	p := &corrections.Proposal{Snapshot: in.Snapshot, Patch: corrections.Patch{Items: []corrections.ItemOperation{{Kind: "remove", ID: "m:3:2"}}}}
	in.Context = &corrections.AnswerContext{Question: "Удалить вторую позицию?", OriginalText: "удали вторую позицию", OriginalTime: in.MessageTime, Proposal: p}
	in.Snapshot.Revision.MachineAttemptID = 4
	in.Snapshot.Revision.MachineResultSHA256 = strings.Repeat("b", 64)
	in.Snapshot.Items = []corrections.Item{{ID: "m:4:1", Name: cp("Другой товар")}}
	r, err := clientFor(t, "not called", 500).InterpretCorrection(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	d := checkedCorrection(t, r)
	if d.Kind != "clarify" || d.Patch != nil || d.Proposal != nil || d.Revision != in.Snapshot.Revision {
		t.Fatal("stale IDs relabelled")
	}
}

func TestCorrectionStandaloneCategoryAndUnboundAffirmativeDoNotCallProvider(t *testing.T) {
	for _, text := range []string{"Одежда", "  одежда! ", "Да", "ОК", "АГА!", "ла.", "yes"} {
		t.Run(text, func(t *testing.T) {
			calls := 0
			c, err := New(Options{APIKey: "synthetic", Transport: roundTrip(func(*http.Request) (*http.Response, error) { calls++; return nil, nil })})
			if err != nil {
				t.Fatal(err)
			}
			in := correctionInput()
			in.Text = text
			r, err := c.InterpretCorrection(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			d := checkedCorrection(t, r)
			if calls != 0 {
				t.Fatal("unnecessary model call")
			}
			if corrections.Affirmative(text) {
				if d.Kind != "no_correction" || d.Patch != nil {
					t.Fatal("invented unbound proposal")
				}
			} else if d.Kind != "apply" || *d.Patch.Category.Value != "clothing" {
				t.Fatal("category alias")
			}
		})
	}
	// A bare number still needs the normal bounded interpretation/clarification.
	in := correctionInput()
	in.Text = "23,40"
	r, err := clientFor(t, response(`{"kind":"clarify","question":"Какое значение нужно изменить?","patch":null}`, "end_turn"), 200).InterpretCorrection(context.Background(), in)
	if err != nil || checkedCorrection(t, r).Kind != "clarify" {
		t.Fatal("bare number became total")
	}
}
