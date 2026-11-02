package main

import (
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
			a := API{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: test.status, Body: io.NopCloser(strings.NewReader(test.body))}, nil
			})}}
			if _, err := a.call(t.TempDir(), "rows", rowRequest(nil, "2026-11-02", []string{"SYNTHETIC"})); err == nil {
				t.Fatal("bad row call accepted")
			}
			if a.calls != 1 || a.failures != 1 || a.rowCalls != 1 || a.rowFailures != 1 {
				t.Fatal("row failure hidden")
			}
			first := firstResult()
			d, err := convert(first, nil)
			if d.HeaderStatus != "success" || err != errRowsPassMissing {
				t.Fatal("row problem corrupted header")
			}
		})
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
