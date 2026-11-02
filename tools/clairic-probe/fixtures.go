package main

import (
	"bytes"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func str(s string) *string { return &s }
func expectedItem(row int, name string, quantity, unit, amount *string, category string) Item {
	return Item{Row: row, Name: str(name), Quantity: quantity, UnitPrice: unit, Amount: amount, Category: category}
}
func expectedReceipt(merchant string, date, total, currency *string, items []Item) *Document {
	status := "missing_header"
	if date != nil && total != nil && currency != nil {
		status = "success"
	}
	return &Document{HeaderStatus: status, Merchant: str(merchant), Date: date, Total: total, Currency: currency, Items: items}
}

type fixture struct {
	ID       string
	Pages    [][]string
	Expected *Document
}

func fixtures() []fixture {
	rows := []Item{
		expectedItem(1, "MILCH", str("1"), str("1.29"), str("1.29"), "groceries"),
		expectedItem(2, "MILCH", str("1"), str("2.79"), str("2.79"), "groceries"),
		expectedItem(3, "APFEL", str("0.750"), str("2.49"), str("1.87"), "groceries"),
		expectedItem(4, "PFAND", nil, nil, str("0.25"), "other"),
		expectedItem(5, "RABATT", nil, nil, str("-0.50"), "other"),
	}
	long := []string{"TESTMARKT SYNTHETIC", "KAUFBELEG 2026-10-20", "WAEHRUNG EUR", "ARTIKEL          MENGE EINZEL SUMME"}
	var longItems []Item
	for i := 1; i <= 70; i++ {
		long = append(long, fmt.Sprintf("APFEL %03d       1 x 1.00   1.00", i))
		longItems = append(longItems, expectedItem(i, fmt.Sprintf("APFEL %03d", i), str("1"), str("1.00"), str("1.00"), "groceries"))
	}
	long = append(long, "GESAMT EUR 70.00", "ENDE DES BELEGS")
	return []fixture{
		{"duplicate-weight-discount", [][]string{{"TESTMARKT SYNTHETIC", "KAUFBELEG 2026-10-20", "WAEHRUNG EUR", "MILCH       1 x 1.29    1.29", "MILCH       1 x 2.79    2.79", "APFEL 0.750 kg x 2.49   1.87", "PFAND                  0.25", "RABATT                -0.50", "GESAMT EUR             5.70"}}, expectedReceipt("TESTMARKT SYNTHETIC", str("2026-10-20"), str("5.70"), str("EUR"), rows)},
		{"missing-values", [][]string{{"TESTMARKT SYNTHETIC", "KAUFBELEG", "MILCH                 1.29", "BELEG ENDE"}}, expectedReceipt("TESTMARKT SYNTHETIC", nil, nil, nil, []Item{expectedItem(1, "MILCH", nil, nil, str("1.29"), "groceries")})},
		{"long-receipt", [][]string{long}, expectedReceipt("TESTMARKT SYNTHETIC", str("2026-10-20"), str("70.00"), str("EUR"), longItems)},
		{"invoice-pages", [][]string{
			{"SYNTHETIC OFFICE", "INVOICE TEST-2026-001 PAGE 1 OF 2", "ISSUED 2026-10-21", "CURRENCY USD", "PAPER    2 x 10.00    20.00", "CONTINUED ON PAGE 2"},
			{"SYNTHETIC OFFICE", "INVOICE TEST-2026-001 PAGE 2 OF 2", "ISSUED 2026-10-21", "CURRENCY USD", "PAPER    1 x 15.00    15.00", "TOTAL USD 35.00", "DUE 2026-11-21"},
		}, expectedReceipt("SYNTHETIC OFFICE", str("2026-10-21"), str("35.00"), str("USD"), []Item{expectedItem(1, "PAPER", str("2"), str("10.00"), str("20.00"), "household"), expectedItem(2, "PAPER", str("1"), str("15.00"), str("15.00"), "household")})},
		{"non-receipt", [][]string{{"SYNTHETIC PICNIC INVITATION", "MEET AT THE PARK ON 2026-10-20", "BRING A BLANKET", "THIS IS NOT A PURCHASE OR INVOICE"}}, &Document{HeaderStatus: "missing_header"}},
		{"unreadable", [][]string{{}}, &Document{HeaderStatus: "missing_header"}},
		{"try-currency", [][]string{{"SYNTHETIC MARKET", "RECEIPT 2026-10-22", "CURRENCY TRY", "SABUN 1 x 25.50 25.50", "TOTAL TRY 25.50"}}, expectedReceipt("SYNTHETIC MARKET", str("2026-10-22"), str("25.50"), str("TRY"), []Item{expectedItem(1, "SABUN", str("1"), str("25.50"), str("25.50"), "personal_care")})},
		{"identical-rows", [][]string{{"TESTMARKT SYNTHETIC", "KAUFBELEG 2026-10-20", "MILCH 1 x 1.29 1.29", "MILCH 1 x 1.29 1.29", "GESAMT EUR 2.58"}}, expectedReceipt("TESTMARKT SYNTHETIC", str("2026-10-20"), str("2.58"), str("EUR"), []Item{expectedItem(1, "MILCH", str("1"), str("1.29"), str("1.29"), "groceries"), expectedItem(2, "MILCH", str("1"), str("1.29"), str("1.29"), "groceries")})},
	}
}

// Render locally from deterministic, searchable ASCII PDF source. No hosted renderer.
func generateFixtures(dir string) error {
	if _, err := exec.LookPath("pdftoppm"); err != nil {
		return err
	}
	if err := privateDir(dir); err != nil {
		return err
	}
	manifest := Manifest{ExperimentID: "synthetic-v2", Synthetic: true}
	for _, fixture := range fixtures() {
		pdf := filepath.Join(dir, fixture.ID+".pdf")
		if err := os.WriteFile(pdf, makePDF(fixture.Pages), 0600); err != nil {
			return err
		}
		prefix := filepath.Join(dir, fixture.ID)
		if err := exec.Command("pdftoppm", "-png", "-r", "100", pdf, prefix).Run(); err != nil {
			return err
		}
		paths, err := filepath.Glob(prefix + "-*.png")
		if err != nil || len(paths) != len(fixture.Pages) {
			return fmt.Errorf("render page count mismatch")
		}
		var relative []string
		for _, path := range paths {
			if err = os.Chmod(path, 0600); err != nil {
				return err
			}
			relative = append(relative, filepath.Base(path))
		}
		role := "legible"
		if fixture.ID == "non-receipt" {
			role = "nonreceipt_control"
		}
		if fixture.ID == "unreadable" {
			role = "unreadable_control"
		}
		manifest.Samples = append(manifest.Samples, Sample{ID: fixture.ID, Source: filepath.Base(pdf), SourceKind: "pdf", Role: role, ReceivedAt: "2026-10-22T23:30:00Z", Images: relative, Expected: fixture.Expected})
	}
	return writeJSON(dir, "manifest.json", manifest)
}
func makePDF(pages [][]string) []byte {
	objects := []string{"", "", "<< /Type /Font /Subtype /Type1 /BaseFont /Courier >>"}
	var kids []string
	for _, lines := range pages {
		pageID := len(objects) + 1
		contentID := pageID + 1
		kids = append(kids, fmt.Sprintf("%d 0 R", pageID))
		height := 842
		if needed := 80 + len(lines)*19; needed > height {
			height = needed
		}
		var content strings.Builder
		fmt.Fprintf(&content, "BT /F1 13 Tf 19 TL 32 %d Td\n", height-40)
		for _, line := range lines {
			escaped := strings.NewReplacer("\\", "\\\\", "(", "\\(", ")", "\\)").Replace(line)
			fmt.Fprintf(&content, "(%s) Tj T*\n", escaped)
		}
		content.WriteString("ET\n")
		objects = append(objects, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 520 %d] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>", height, contentID), fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", content.Len(), content.String()))
	}
	objects[0] = "<< /Type /Catalog /Pages 2 0 R >>"
	objects[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pages))
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offsets := []int{0}
	for i, obj := range objects {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets[1:] {
		fmt.Fprintf(&b, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&b, "trailer << /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return b.Bytes()
}
func equalString(a, b *string) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}
func equalDecimal(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	x, ok := new(big.Rat).SetString(*a)
	y, ok2 := new(big.Rat).SetString(*b)
	return ok && ok2 && x.Cmp(y) == 0
}
func compare(expected, actual Document) (exact, both bool) {
	both = expected.Date != nil && expected.Total != nil && equalString(expected.Date, actual.Date) && equalDecimal(expected.Total, actual.Total)
	exact = expected.HeaderStatus == actual.HeaderStatus && equalString(expected.Merchant, actual.Merchant) && equalString(expected.Date, actual.Date) && equalDecimal(expected.Total, actual.Total) && equalString(expected.Currency, actual.Currency) && len(expected.Items) == len(actual.Items)
	if !exact {
		return exact, both
	}
	for i, e := range expected.Items {
		a := actual.Items[i]
		if e.Row != a.Row || !equalString(e.Name, a.Name) || !equalDecimal(e.Quantity, a.Quantity) || !equalDecimal(e.UnitPrice, a.UnitPrice) || !equalDecimal(e.Amount, a.Amount) || e.Category != a.Category {
			return false, both
		}
	}
	return true, both
}
