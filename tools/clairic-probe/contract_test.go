package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// These are parser unit inputs, not captured provider evidence or feasibility proof.
func answer(typ, value string) Answer { return Answer{Type: typ, Value: json.RawMessage(value)} }
func firstResult() Result {
	no := false
	return Result{Model: "clairic", Truncated: &no, Answers: map[string]Answer{
		"document_kind": answer("number", "1"), "receipt_count": answer("number", "1"),
		"merchant": answer("text", `"TEST"`), "document_date": answer("date", "null"),
		"total": answer("number", "9007199254740993.01"), "currency": answer("text", `"EUR"`),
		"rows": answer("list", `["MILCH 1.29","MILCH 2.79"]`),
	}}
}
func TestOrderedDuplicateRowsAndExactMoney(t *testing.T) {
	first := firstResult()
	rows, err := discoverRows(first)
	if err != nil {
		t.Fatal(err)
	}
	req := rowRequest(nil, rows)
	if len(req.Fields) != 10 {
		t.Fatal("missing named row fields")
	}
	second := Result{Model: "clairic", Truncated: first.Truncated, Answers: map[string]Answer{}}
	for _, prefix := range []string{"row_001_", "row_002_"} {
		second.Answers[prefix+"name"] = answer("text", `"MILCH"`)
		second.Answers[prefix+"quantity"] = answer("number", "null")
		second.Answers[prefix+"unit_price"] = answer("number", "null")
		second.Answers[prefix+"category_id"] = answer("number", "999")
	}
	second.Answers["row_001_amount"] = answer("number", "1.29")
	second.Answers["row_002_amount"] = answer("number", "2.79")
	document, err := convert(first, &second)
	if err != nil {
		t.Fatal(err)
	}
	if *document.Total != "9007199254740993.01" || document.Date != nil || len(document.Items) != 2 || *document.Items[1].Amount != "2.79" || document.Items[0].Category != "other" || document.Items[0].Quantity != nil {
		t.Fatal("lost decimal, null, category fallback or row identity")
	}
}
func TestContractFailsClosed(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Result)
	}{
		{"truncated", func(r *Result) { yes := true; r.Truncated = &yes }},
		{"missing truncation", func(r *Result) { r.Truncated = nil }},
		{"object list", func(r *Result) { r.Answers["rows"] = answer("list", `[{"name":"MILCH"}]`) }},
		{"multiple receipts", func(r *Result) { r.Answers["receipt_count"] = answer("number", "2") }},
		{"unknown boundary", func(r *Result) { r.Answers["receipt_count"] = answer("number", "null") }},
		{"missing answer", func(r *Result) { delete(r.Answers, "total") }},
		{"bad date", func(r *Result) { r.Answers["document_date"] = answer("date", `"2026-02-30"`) }},
		{"excess scale", func(r *Result) { r.Answers["total"] = answer("number", "1.234") }},
		{"exponent", func(r *Result) { r.Answers["total"] = answer("number", "1e3") }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := firstResult()
			test.change(&r)
			if _, err := convert(r, nil); err == nil || err.Error() == "row extraction pass missing" {
				t.Fatal("accepted invalid result")
			}
		})
	}
}
func TestPrivateOutputCannotBeInCheckoutOrReuseDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if privateDir(filepath.Join(root, "evidence")) == nil {
		t.Fatal("accepted checkout output")
	}
	external := t.TempDir()
	if privateDir(external) == nil {
		t.Fatal("accepted existing directory")
	}
	link := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if privateDir(filepath.Join(link, "evidence")) == nil {
		t.Fatal("accepted symlink into checkout")
	}
}
func TestNoUploadWithoutApproval(t *testing.T) {
	dir := t.TempDir()
	manifest := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(manifest, []byte(`{"samples":[{"id":"private","images":["private.png"]}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "evidence")
	if _, err := run(manifest, output, "secrets/missing", ""); err == nil {
		t.Fatal("unapproved manifest accepted")
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatal("created output before consent check")
	}
}
func TestEvaluationCountsFailuresAndDoesNotRound(t *testing.T) {
	expected := Document{Classification: "receipt", Date: str("2026-10-20"), Total: str("1.23")}
	actual := expected
	actual.Total = str("1.2301")
	if _, both := compare(expected, actual); both {
		t.Fatal("rounded away wrong total")
	}
	expected.Date = nil
	actual = expected
	if _, both := compare(expected, actual); both {
		t.Fatal("unlabeled date counted as correct")
	}
}
func TestSyntheticCasesHaveDistinctDuplicateRowsAndLongReceipt(t *testing.T) {
	cases := fixtures()
	if len(cases) < 7 || len(cases[2].Expected.Items) != 70 || *cases[0].Expected.Items[0].Amount == *cases[0].Expected.Items[1].Amount {
		t.Fatal("coverage regressed")
	}
	if len(makePDF(cases[3].Pages)) == 0 || len(cases[3].Pages) != 2 {
		t.Fatal("missing PDF pages")
	}
}
