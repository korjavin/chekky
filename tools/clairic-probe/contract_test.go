package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Constructed parser inputs, NOT captured provider evidence or feasibility proof.
func answer(typ, value string) Answer { return Answer{Type: typ, Value: json.RawMessage(value)} }
func firstResult() Result {
	no := false
	return Result{Model: "clairic", Truncated: &no, Answers: map[string]Answer{
		"merchant": answer("text", "null"), "document_date": answer("date", `"2026-10-20"`),
		"total": answer("number", "9007199254740993.01"), "currency": answer("text", `"EUR"`),
		"rows": answer("list", `["MILCH 1.29","MILCH 2.79"]`),
	}}
}
func rowsResult() Result {
	first := firstResult()
	r := Result{Model: "clairic", Truncated: first.Truncated, Answers: map[string]Answer{}}
	for _, prefix := range []string{"row_001_", "row_002_"} {
		r.Answers[prefix+"name"] = answer("text", `"MILCH"`)
		r.Answers[prefix+"quantity"] = answer("number", "null")
		r.Answers[prefix+"unit_price"] = answer("number", "null")
		r.Answers[prefix+"category_id"] = answer("number", "999")
	}
	r.Answers["row_001_amount"] = answer("number", "1.29")
	r.Answers["row_002_amount"] = answer("number", "2.79")
	return r
}
func TestOrderedRowsExactMoneyAndFallback(t *testing.T) {
	first, second := firstResult(), rowsResult()
	rows, err := discoverRows(first)
	if err != nil {
		t.Fatal(err)
	}
	req := rowRequest(nil, "2026-10-21", rows)
	if len(req.Fields) != 10 || req.ReferenceDate != "2026-10-21" {
		t.Fatal("missing named row fields/reference date")
	}
	d, err := convert(first, &second)
	if err != nil {
		t.Fatal(err)
	}
	if d.HeaderStatus != "success" || d.Merchant != nil || *d.Total != "9007199254740993.01" || len(d.CandidateItems) != 2 || *d.CandidateItems[1].Amount != "2.79" || d.Items[0].Category != "other" || d.Items[0].Quantity != nil || d.Items[1].Amount != nil {
		t.Fatal("lost header independence, precision, null or row identity")
	}
	if d.CandidateItems[0].Category != "other" {
		t.Fatal("invalid category code did not fall back on candidate")
	}
}
func TestHeaderIndependentOfItemErrors(t *testing.T) {
	first := firstResult()
	first.Answers["rows"] = answer("list", `[{"name":"MILCH"}]`)
	d, err := convert(first, nil)
	if err != nil || d.HeaderStatus != "success" || d.ItemStatus != "contract_error" {
		t.Fatal("item error invalidated header")
	}
	first = firstResult()
	first.Answers["document_date"] = answer("date", "null")
	second := rowsResult()
	d, err = convert(first, &second)
	if err != nil || d.HeaderStatus != "missing_header" {
		t.Fatal("missing date produced header success")
	}
	request := discovery(nil, "2026-10-21")
	if _, ok := request.Fields["document_kind"]; ok {
		t.Fatal("classifier returned")
	}
	if _, ok := request.Fields["receipt_count"]; ok {
		t.Fatal("boundary inference returned")
	}
}
func TestInvalidProviderHeadersFailClosed(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Result)
	}{
		{"truncated", func(r *Result) { yes := true; r.Truncated = &yes }},
		{"missing truncation", func(r *Result) { r.Truncated = nil }},
		{"missing answer", func(r *Result) { delete(r.Answers, "total") }},
		{"bad date", func(r *Result) { r.Answers["document_date"] = answer("date", `"2026-02-30"`) }},
		{"excess scale", func(r *Result) { r.Answers["total"] = answer("number", "1.234") }},
		{"exponent", func(r *Result) { r.Answers["total"] = answer("number", "1e3") }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := firstResult()
			test.change(&r)
			if _, err := convert(r, nil); err == nil || errors.Is(err, errRowsPassMissing) {
				t.Fatal("accepted invalid provider header")
			}
		})
	}
}
func TestBerlinReferenceDateDSTAndMidnight(t *testing.T) {
	for _, test := range []struct{ timestamp, date string }{{"2026-03-28T23:30:00Z", "2026-03-29"}, {"2026-10-25T22:30:00Z", "2026-10-25"}, {"2026-10-25T23:30:00Z", "2026-10-26"}} {
		got, err := referenceDate(test.timestamp)
		if err != nil || got != test.date {
			t.Fatal("wrong Berlin reference date")
		}
	}
}
func TestPrivateOutputAndSafeDiagnostics(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if privateDir(filepath.Join(root, "evidence")) == nil {
		t.Fatal("accepted checkout output")
	}
	link := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if privateDir(filepath.Join(link, "evidence")) == nil {
		t.Fatal("accepted checkout symlink")
	}
	existing := t.TempDir()
	if safeError(privateDir(existing)) != "local_output_already_exists" {
		t.Fatal("unhelpful output diagnostic")
	}
	if safeError(&os.PathError{Op: "open", Path: "PRIVATE-PATH", Err: os.ErrNotExist}) != "local_path_missing" {
		t.Fatal("leaked path")
	}
}
func TestNoInferenceWithoutFrozenLabels(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(path, []byte(`{"experiment_id":"gate-1","samples":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "evidence")
	if _, err := run(path, output); err == nil {
		t.Fatal("unfrozen manifest accepted")
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatal("created evidence before validation")
	}
}
func TestItemTraceabilityRejectsCrossedPricesAndPreservesIdenticalOccurrences(t *testing.T) {
	a := expectedItem(1, "MILCH", str("1"), str("1.29"), str("1.29"), "groceries")
	a.DiscoveryText = "MILCH 1 x 1.29 1.29"
	b := a
	b.Row = 2
	expected := []Item{a, b}
	d := Document{ItemStatus: "partial", CandidateItems: []Item{a, b}}
	score := evaluateItems(expected, d)
	if score.Traceable != 2 || score.Correct != 2 || score.NonOther != 2 {
		t.Fatal("deduplicated identical rows")
	}
	d.CandidateItems[1].Amount = str("2.79")
	score = evaluateItems(expected, d)
	if score.Traceable != 1 || score.UnsafeCases != 1 {
		t.Fatal("crossed price accepted")
	}
	d.CandidateItems = []Item{a, a, a}
	score = evaluateItems(expected, d)
	if score.Traceable != 2 || score.UnsafeCases != 1 {
		t.Fatal("invented duplicate accepted")
	}
}
func TestScoreDoesNotRoundOrCountUnlabeledDate(t *testing.T) {
	expected := Document{Date: str("2026-10-20"), Total: str("1.23")}
	actual := expected
	actual.Total = str("1.2301")
	if matchingDateAndTotal(expected, actual) {
		t.Fatal("rounded wrong total")
	}
	expected.Date = nil
	actual = expected
	if matchingDateAndTotal(expected, actual) {
		t.Fatal("unlabeled date counted")
	}
}
func TestIdenticalSyntheticFixture(t *testing.T) {
	cases := fixtures()
	last := cases[len(cases)-1]
	if last.ID != "identical-rows" || len(last.Expected.Items) != 2 || !rowValuesEqual(last.Expected.Items[0], last.Expected.Items[1]) {
		t.Fatal("missing identical-row fixture")
	}
}

func TestGeneratedSyntheticReferencesCanScorePerfectRows(t *testing.T) {
	for _, f := range fixtures() {
		if len(f.Expected.Items) == 0 {
			continue
		}
		t.Run(f.ID, func(t *testing.T) {
			for _, row := range f.Expected.Items {
				if row.DiscoveryText == "" {
					t.Fatal("missing printed source span")
				}
				printed := false
				for _, page := range f.Pages {
					for _, line := range page {
						if line == row.DiscoveryText {
							printed = true
						}
					}
				}
				if !printed {
					t.Fatal("span is not a printed line")
				}
			}
			score := evaluateItems(f.Expected.Items, Document{ItemStatus: "partial", CandidateItems: f.Expected.Items})
			if score.Traceable != len(f.Expected.Items) || score.Correct != len(f.Expected.Items) || score.CategoryCorrect != len(f.Expected.Items) || score.UnsafeCases != 0 {
				t.Fatalf("perfect synthetic rows cannot score: %+v", score)
			}
		})
	}
}

func TestCapturedSyntheticResponsesPreserveHeaderAndQuarantineRows(t *testing.T) {
	var first, second struct {
		Success bool   `json:"success"`
		Result  Result `json:"result"`
	}
	for path, target := range map[string]any{"testdata/live-synthetic-discovery-v2.json": &first, "testdata/live-synthetic-rows-v2.json": &second} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal(b, target); err != nil {
			t.Fatal(err)
		}
	}
	d, err := convert(first.Result, nil)
	if err != nil || d.HeaderStatus != "success" || *d.Total != "5.7" || d.Merchant != nil || len(d.Items) != 0 {
		t.Fatal("live header/null mapping regressed")
	}
	first.Result.Answers["rows"] = answer("list", `["MIL 1 x 29 129 22111229999229"]`)
	d, err = convert(first.Result, &second.Result)
	if err != nil || d.HeaderStatus != "success" || d.ItemStatus != "partial" || *d.CandidateItems[0].Quantity != "1.299023" || d.Items[0].Quantity != nil || d.Items[0].Amount != nil {
		t.Fatal("uncertain live values promoted to authoritative items")
	}
	if d.CandidateItems[0].Category != "groceries" {
		t.Fatal("live category 1 did not map to groceries")
	}
}
