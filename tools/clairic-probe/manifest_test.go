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
}

func TestShippedCompletionFlag(t *testing.T) {
	for _, test := range []struct {
		name                                                      string
		synthetic                                                 bool
		completed, headers, callFailures, rowFailures, itemErrors int
		want                                                      bool
	}{
		{"usable low quality", false, 10, 1, 0, 0, 0, true},
		{"synthetic", true, 10, 1, 0, 0, 0, false},
		{"nine completed", false, 9, 1, 0, 0, 0, false},
		{"no valid header", false, 10, 0, 0, 0, 0, false},
		{"failed row call", false, 10, 1, 1, 1, 0, false},
		{"item contract error", false, 10, 1, 0, 0, 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := Summary{Completed: test.completed, ValidHeaders: test.headers, ItemContractErrors: test.itemErrors}
			api := &API{calls: 12, rowCalls: 2, failures: test.callFailures, rowFailures: test.rowFailures}
			finalizeSummary(Manifest{Synthetic: test.synthetic}, &s, api)
			if s.GatePassed != test.want {
				t.Fatalf("gate=%v want %v", s.GatePassed, test.want)
			}
			if s.RowCallFailures != test.rowFailures || s.CallFailures != test.callFailures || s.RowCallAttempts != 2 || s.CallAttempts != 12 {
				t.Fatal("counter transfer lost")
			}
		})
	}
}
