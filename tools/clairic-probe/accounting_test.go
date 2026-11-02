package main

import (
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestRowCallFailuresRemainVisibleWithoutInvalidatingHeader(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   string
	}{{"unavailable", 503, `{}`}, {"malformed", 200, `{"success":true,"result":{}}`}} {
		t.Run(test.name, func(t *testing.T) {
			sample := syntheticSample(t)
			calls := 0
			a := API{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					body, _ := json.Marshal(map[string]any{"success": true, "result": firstResult()})
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
				}
				return &http.Response{StatusCode: test.status, Body: io.NopCloser(strings.NewReader(test.body))}, nil
			})}}
			output := t.TempDir()
			summary, err := runSamples(Manifest{Samples: []Sample{sample}}, "", output, &a)
			if err != nil {
				t.Fatal(err)
			}
			if a.calls != 2 || a.failures != 1 || a.rowCalls != 1 || a.rowFailures != 1 {
				t.Fatal("row failure hidden")
			}
			b, err := os.ReadFile(filepath.Join(output, "sample-001", "document.json"))
			if err != nil {
				t.Fatal(err)
			}
			var d Document
			if err = json.Unmarshal(b, &d); err != nil {
				t.Fatal(err)
			}
			if d.HeaderStatus != "success" || d.ItemStatus != "provider_error" || d.ItemError == "" {
				t.Fatal("row problem corrupted header")
			}
			if summary.Completed != 1 || summary.Failed != 0 || summary.ValidHeaders != 1 || summary.CallAttempts != 2 || summary.CallFailures != 1 || summary.RowCallAttempts != 1 || summary.RowCallFailures != 1 || summary.GatePassed {
				t.Fatalf("wrong row failure summary: %+v", summary)
			}
		})
	}
}

func syntheticSample(t *testing.T) Sample {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "synthetic.png")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = png.Encode(f, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	_, hashes, err := loadImages("", []string{path})
	if err != nil {
		t.Fatal(err)
	}
	return Sample{ID: "synthetic", Images: []string{path}, ImageSHA256: hashes, ReferenceDate: "2026-11-02", Role: "legible", Expected: &Document{Items: []Item{
		{Row: 1, DiscoveryText: "MILCH 1.29", Name: str("MILCH"), Amount: str("1.29"), Category: "other"},
		{Row: 2, DiscoveryText: "MILCH 2.79", Name: str("MILCH"), Amount: str("2.79"), Category: "other"},
	}}}
}

func TestFailedHeaderRetainsFrozenRowDenominatorOnce(t *testing.T) {
	first := syntheticSample(t)
	second := syntheticSample(t)
	second.ID = "second"
	calls := 0
	api := &API{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		status := 200
		body := []byte(`{}`)
		switch calls {
		case 1:
			status = 503
		case 2:
			body, _ = json.Marshal(map[string]any{"success": true, "result": firstResult()})
		case 3:
			body, _ = json.Marshal(map[string]any{"success": true, "result": rowsResult()})
		default:
			t.Fatal("unexpected call")
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})}}
	s, err := runSamples(Manifest{Samples: []Sample{first, second}}, "", t.TempDir(), api)
	if err != nil {
		t.Fatal(err)
	}
	if s.Failed != 1 || s.Completed != 1 || s.Items.Cases != 2 || s.Items.Expected != 4 || s.Items.Returned != 2 || s.Items.Correct != 2 {
		t.Fatalf("failed sample disappeared or completed sample double-counted: %+v", s)
	}
}
func TestUnresolvedVocabularyIsCanonicalAndUnknownNamesAreRejected(t *testing.T) {
	s := Sample{UnresolvedFields: []string{"doc_date"}}
	if !unresolved(s, "date") {
		t.Fatal("doc_date counted as resolved")
	}
	for _, name := range []string{"date", "doc_date", "items[2].qty", "items[0].line_total"} {
		if !validUnresolvedField(name) {
			t.Fatal("known annotation vocabulary rejected")
		}
	}
	if validUnresolvedField("doc_dtae") {
		t.Fatal("typo accepted")
	}
}
func TestSafeMissingManifestDiagnostic(t *testing.T) {
	_, err := os.ReadFile(filepath.Join(t.TempDir(), "PRIVATE"))
	if safeError(err) != "local_path_missing" {
		t.Fatal("private path printed")
	}
}
