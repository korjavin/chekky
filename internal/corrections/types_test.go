package corrections

import (
	"strings"
	"testing"
)

func value(v string) Field { return Field{Present: true, Value: &v} }

func TestPatchExactValidationAndOmission(t *testing.T) {
	for _, p := range []Patch{
		{Total: value("23.40")}, {Total: value("-0.000001")}, {Total: value("999999999999.123456")},
		{Date: value("2024-02-29")}, {Currency: value("EUR")}, {Merchant: value("Synthetic merchant")},
		{Category: value("health")}, {Currency: Field{Present: true}}, {Category: Field{Present: true}},
	} {
		if e := p.Validate(); e != nil {
			t.Fatal("valid patch rejected", e)
		}
	}
	for _, p := range []Patch{
		{}, {Total: value("23,40")}, {Total: value("01.2")}, {Total: value("1e2")}, {Total: value("1000000000000")}, {Total: value("1.1234567")},
		{Date: value("2026-02-29")}, {Date: value("2026-04-31")}, {Date: value("2026-1-01")}, {Date: value("0000-01-01")},
		{Currency: value("eur")}, {Currency: value("EURO")}, {Category: value("pharmacy")}, {Merchant: value(strings.Repeat("x", 513))},
		{Merchant: value(" ")}, {Merchant: value(string([]byte{0xff}))}, {Merchant: Field{Value: value("hidden").Value}},
	} {
		if e := p.Validate(); e != ErrInvalid {
			t.Fatal("invalid patch accepted", e)
		}
	}
}

func TestItemOperationsRejectUnknownConflictingAndMalformedIDs(t *testing.T) {
	items := []Item{{ID: "m:1:1", Name: value("Duplicate").Value}, {ID: "m:1:2", Name: value("Duplicate").Value}}
	for _, ops := range [][]ItemOperation{
		{{Kind: "remove", ID: "m:1:3"}}, {{Kind: "remove", ID: "1"}}, {{Kind: "remove", ID: "m:01:1"}},
		{{Kind: "change", ID: "m:1:1"}}, {{Kind: "change", ID: "m:1:1", Patch: ItemPatch{Name: Field{Present: true}}}},
		{{Kind: "remove", ID: "m:1:1", Patch: ItemPatch{Name: value("changed")}}},
		{{Kind: "add", ID: "m:1:1", Patch: ItemPatch{Name: value("new")}}}, {{Kind: "add"}},
		{{Kind: "change", ID: "m:1:1", Patch: ItemPatch{Name: value("changed")}}, {Kind: "remove", ID: "m:1:1"}},
		{{Kind: "add", Patch: ItemPatch{Name: value("new")}}, {Kind: "remove", ID: "u:2:1"}},
	} {
		if _, e := (Patch{Items: ops}).ResolveItems(items, func(int) string { return "u:2:1" }); e != ErrInvalid {
			t.Fatal("invalid item operation accepted", e)
		}
	}
	p := Patch{Items: []ItemOperation{{Kind: "change", ID: "m:1:2", Patch: ItemPatch{Quantity: Field{Present: true}, LineTotal: value("1.99")}}}}
	resolved, e := p.ResolveItems(items, func(int) string { return "u:2:1" })
	if e != nil || resolved[0].LineTotal != nil || resolved[1].LineTotal == nil || *resolved[1].LineTotal != "1.99" || items[1].LineTotal != nil {
		t.Fatal("duplicate target/caller mutation")
	}
	large := make([]Item, MaxItems)
	if _, e = (Patch{Items: []ItemOperation{{Kind: "add", Patch: ItemPatch{Name: value("overflow")}}}}).ResolveItems(large, func(int) string { return "u:2:1" }); e != ErrInvalid {
		t.Fatal("item bound")
	}
}
