package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func syntheticJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestLoadPhotosAndPlan(t *testing.T) {
	dir := t.TempDir()
	a, b := syntheticJPEG(t, 24, 12), syntheticJPEG(t, 10, 20)
	wide := syntheticJPEG(t, 8001, 1)
	for name, data := range map[string][]byte{"a.jpg": a, "b.jpg": b, "c.png": []byte("not a jpeg"), "wide.jpg": wide} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write := func(v any) string {
		p := filepath.Join(t.TempDir(), "photos.json")
		raw, _ := json.Marshal(v)
		if err := os.WriteFile(p, raw, 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	entry := func(id, path string, data []byte) map[string]string {
		return map[string]string{"id": id, "path": filepath.Join(dir, path), "sha256": hash(data)}
	}
	good := write(map[string]any{"reference_date": "2026-12-22", "photos": []any{entry("A", "a.jpg", a), entry("B", "b.jpg", b)}})
	_, photos, _, err := loadPhotos(good)
	if err != nil || photos[0].Width != 24 || photos[0].Height != 12 || len(photos[1].turned[90]) == 0 || !bytes.Equal(photos[0].turned[0], a) {
		t.Fatal("valid two-photo list refused", err)
	}
	cells := planCells(photos)
	seen := map[cell]bool{}
	for _, c := range cells {
		seen[c] = true
	}
	if len(cells) != maxPhotoCalls || len(seen) != maxPhotoCalls || cells[0] != (cell{Photo: "A", Prompt: "current", Rotate: 0, Repeat: 1}) || cells[47].Repeat != 3 {
		t.Fatalf("matrix is not 2 photos x 8 variants x 3 repeats: %d", len(cells))
	}
	wrong := entry("B", "b.jpg", a)
	for name, list := range map[string]any{
		"hash":       map[string]any{"reference_date": "2026-12-22", "photos": []any{entry("A", "a.jpg", a), wrong}},
		"three":      map[string]any{"reference_date": "2026-12-22", "photos": []any{entry("A", "a.jpg", a), entry("B", "b.jpg", b), entry("C", "b.jpg", b)}},
		"same id":    map[string]any{"reference_date": "2026-12-22", "photos": []any{entry("A", "a.jpg", a), entry("A", "b.jpg", b)}},
		"not jpeg":   map[string]any{"reference_date": "2026-12-22", "photos": []any{entry("A", "a.jpg", a), entry("B", "c.png", []byte("not a jpeg"))}},
		"no date":    map[string]any{"photos": []any{entry("A", "a.jpg", a), entry("B", "b.jpg", b)}},
		"private id": map[string]any{"reference_date": "2026-12-22", "photos": []any{entry("A", "a.jpg", a), entry("Shop.jpg", "b.jpg", b)}},
		"8001 px":    map[string]any{"reference_date": "2026-12-22", "photos": []any{entry("A", "a.jpg", a), entry("B", "wide.jpg", wide)}},
	} {
		if _, _, _, err := loadPhotos(write(list)); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	// A readable-by-others photo, or a list inside a checkout, is refused.
	if err := os.Chmod(filepath.Join(dir, "b.jpg"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := loadPhotos(good); err == nil {
		t.Fatal("accepted a group/world-readable photo")
	}
	if err := os.Chmod(filepath.Join(dir, "b.jpg"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := loadPhotos(good); err != nil {
		t.Fatal("private photos refused again", err)
	}
	// Relative path from a nested launch directory, as with go run . in cmd/haiku-probe.
	checkout := t.TempDir()
	nested := filepath.Join(checkout, "cmd", "haiku-probe")
	if err := os.MkdirAll(nested, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, ".git"), []byte("gitdir: synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(good)
	if err := os.WriteFile(filepath.Join(nested, "photos.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	if err := os.Chdir(nested); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(wd)
	if _, _, _, err := loadPhotos("photos.json"); err == nil {
		t.Fatal("accepted a list inside a checkout")
	}
}

func TestSanitizeEqualityOnly(t *testing.T) {
	x, y := "SECRET-X", "SECRET-Y"
	r := func(c cell, useful bool, merchant *string) cellResult {
		out := cellResult{cell: c, Useful: useful, Rows: 2}
		out.Headers.Merchant = merchant
		return out
	}
	results := []cellResult{
		r(cell{"A", "current", 0, 1}, true, &x),
		r(cell{"A", "current", 0, 2}, true, &x),
		r(cell{"A", "current", 90, 1}, true, &y),
		r(cell{"A", "hint", 0, 1}, false, &y), // not useful: no vote for the most common value
		r(cell{"B", "current", 0, 1}, true, &x),
		r(cell{"B", "current", 0, 2}, true, &y), // tie: no most common value
	}
	rows := sanitize(results)
	if len(rows) != 4 || len(rows[0].Repeats) != 2 {
		t.Fatalf("rows not grouped per photo x variant: %+v", rows)
	}
	if !rows[0].Repeats[0].Merchant.EqualsMode || rows[1].Repeats[0].Merchant.EqualsMode || !rows[1].Repeats[0].Merchant.Present || rows[0].Repeats[0].Date.Present {
		t.Fatalf("bad equality flags: %+v", rows[:2])
	}
	if rows[3].Repeats[0].Merchant.EqualsMode || rows[3].Repeats[1].Merchant.EqualsMode {
		t.Fatal("a tie produced a most common value")
	}
	out, _ := json.Marshal(rows)
	if strings.Contains(string(out), "SECRET") {
		t.Fatal("header value leaked into the sanitized summary")
	}
}
