package haiku

import (
	"context"
	"strings"
	"testing"
)

// ck-00h.30: the probe-only hint never changes the production prompt bytes and
// always carries its own prompt version.
func TestProbeRotationHintIsolatedFromProduction(t *testing.T) {
	if got := digest([]byte(receiptPrompt)); got != "3481c645b005153baf80ca6f040d83f1c31fd005cfe46bb1497553f9aefa93ae" || ReceiptPromptVersion != "haiku-receipt-v1" {
		t.Fatalf("production receipt prompt changed: %s", got)
	}
	in := testInput()
	in.PreprocessorVersion = OriginalPreprocessorVersion
	c := clientFor(t, response(receiptPayload(fullHeaders, syntheticRow, true), "end_turn"), 200)
	plain, err := c.ExtractReceipt(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	hinted, err := c.ProbeExtractReceiptRotationHint(context.Background(), in)
	if err != nil || !hinted.Useful() || hinted.ValidateWrite() != nil {
		t.Fatal("hinted probe call failed", err)
	}
	const sentence = "The image may be rotated by 90, 180 or 270 degrees; read the text in its true orientation."
	if strings.Contains(string(plain.RawRequest), sentence) || !strings.Contains(string(hinted.RawRequest), sentence) {
		t.Fatal("hint leaked into production or missing from probe")
	}
	p := hinted.Provenance
	if p.PromptVersion != ProbeRotationHintPromptVersion || p.PromptVersion == ReceiptPromptVersion || p.PromptSHA256 != digest([]byte(receiptPrompt+" "+sentence)) || p.SchemaVersion != ReceiptSchemaVersion {
		t.Fatal("hinted result not distinctly versioned", p.PromptVersion)
	}
	in.PreprocessorVersion = PDFOriginalInputVersion
	if _, err = c.ProbeExtractReceiptRotationHint(context.Background(), in); err == nil {
		t.Fatal("hint accepted a PDF input")
	}
}
