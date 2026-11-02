package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/korjavin/chekky/internal/extraction/haiku"
)

func ptr(s string) *string { return &s }
func ref(name, amount string) referenceRow {
	return referenceRow{Name: ptr(name), LineTotal: ptr(amount)}
}
func predicted(name, amount string) haiku.Row {
	return haiku.Row{Name: ptr(name), LineTotal: ptr(amount)}
}
func TestOrderedAssociationAndCoverage(t *testing.T) {
	s := sample{}
	s.Expected.Items = []referenceRow{ref("Same", "1.20"), ref("Same", "1.20"), ref("Apple", "0.50"), {Name: ptr("Unknown"), LineTotal: nil}, ref("Orange", "2.00")}
	s.Expected.Items[2].Quantity = ptr("0.500")
	s.Unresolved = []string{"items[4].line_total"}
	r := haiku.Result{Status: "complete", Rows: []haiku.Row{predicted("Same", "1.20"), predicted("Same", "1.20"), predicted("Apple", "0.5"), predicted("Orange", "2.00")}}
	r.Rows[2].Quantity = ptr("0.5")
	c := counts{FailureCodes: map[string]int{}}
	accumulate(&c, s, r, nil)
	if c.References != 5 || c.AmbiguousReferences != 2 || c.UnknownReferences != 2 || c.EligibleReferences != 1 || c.Associated != 1 || c.QuantityCompared != 1 || c.QuantityAgreed != 1 || c.UnmatchedPredictions != 3 {
		t.Fatalf("bad reference coverage: %+v", c)
	}
	// Swapped rows cannot both agree merely because their fields occur somewhere.
	s = sample{}
	s.Expected.Items = []referenceRow{ref("A", "1"), ref("B", "2")}
	c = counts{FailureCodes: map[string]int{}}
	accumulate(&c, s, haiku.Result{Rows: []haiku.Row{predicted("B", "2"), predicted("A", "1")}}, nil)
	if c.Associated != 1 || c.UnmatchedReferences != 1 {
		t.Fatalf("unordered association: %+v", c)
	}
	if number(ptr("1e2")) != "" || number(ptr("1/2")) != "" || number(ptr("9007199254740993.01")) != "900719925474099301/100" {
		t.Fatal("decimal comparison used floats or accepted non-decimal")
	}
}
func TestPrivateOutput(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "checkout")
	if e := os.Mkdir(repo, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(repo, ".git"), []byte("gitdir: synthetic"), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e := privateOutput(filepath.Join(repo, "evidence")); e == nil {
		t.Fatal("accepted checkout")
	}
	link := filepath.Join(parent, "linked")
	if e := os.Symlink(repo, link); e != nil {
		t.Fatal(e)
	}
	if _, e := privateOutput(filepath.Join(link, "evidence")); e == nil {
		t.Fatal("accepted symlinked checkout")
	}
	dir, e := privateOutput(filepath.Join(parent, "private"))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = privateOutput(dir); e == nil {
		t.Fatal("reused evidence directory")
	}
	if _, e = writePrivate(dir, "evidence.json", map[string]string{"synthetic": "only"}); e != nil {
		t.Fatal(e)
	}
	if _, e = writePrivate(dir, "evidence.json", nil); e == nil {
		t.Fatal("overwrote evidence")
	}
	d, _ := os.Stat(dir)
	f, _ := os.Stat(filepath.Join(dir, "evidence.json"))
	if d.Mode().Perm() != 0700 || f.Mode().Perm() != 0600 {
		t.Fatal("private permissions lost")
	}
	raw := []byte("{ \"synthetic\": true }\n")
	h, e := writePrivateBytes(dir, "manifest-copy.json", raw)
	if e != nil {
		t.Fatal(e)
	}
	actual, e := os.ReadFile(filepath.Join(dir, "manifest-copy.json"))
	if e != nil || string(actual) != string(raw) || h != hash(raw) {
		t.Fatal("changed frozen manifest bytes")
	}
}
