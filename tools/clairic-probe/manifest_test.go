package main

import (
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func TestFreezePinsLabelsSourceBytesAndReferenceDateBeforeInference(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "image.png")
	f, err := os.Create(source)
	if err != nil {
		t.Fatal(err)
	}
	pixels := image.NewRGBA(image.Rect(0, 0, 2, 2))
	pixels.Set(0, 0, color.White)
	if err = png.Encode(f, pixels); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	m := Manifest{ExperimentID: "synthetic-freeze", Synthetic: true, Samples: []Sample{{ID: "s1", Source: "image.png", SourceKind: "image_document", Role: "legible", ReceivedAt: "2026-10-25T23:30:00Z", Images: []string{"image.png"}, Expected: &Document{HeaderStatus: "missing_header"}}}}
	if err = writeJSON(dir, "manifest.json", m); err != nil {
		t.Fatal(err)
	}
	frozenDir := filepath.Join(dir, "frozen")
	if err = freezeManifest(filepath.Join(dir, "manifest.json"), frozenDir); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(frozenDir, "frozen-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m.Samples[0].ReferenceDate != "2026-10-26" || m.Seal == "" {
		t.Fatal("reference date or seal missing")
	}
	if err = validateFrozen(m); err != nil {
		t.Fatal(err)
	}
	changed := m
	changed.Samples = append([]Sample(nil), m.Samples...)
	changed.Samples[0].Expected = &Document{Total: str("123.00")}
	if validateFrozen(changed) == nil {
		t.Fatal("changed labels accepted after freeze")
	}
	if err = os.WriteFile(source, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if validateFrozen(m) == nil {
		t.Fatal("changed source accepted after freeze")
	}
}
func TestGateCannotUseSyntheticOrUnlabeledCorpusAsRealEvidence(t *testing.T) {
	if validatePlan(Manifest{ExperimentID: "real", Samples: []Sample{{ID: "s1"}}}) == nil {
		t.Fatal("incomplete unlabeled corpus accepted")
	}
	if (ItemScore{Cases: 3, CasesWithCorrectRow: 3, Returned: 2, Traceable: 1, NonOther: 1}).passes() {
		t.Fatal("unsafe rows accepted")
	}
}
