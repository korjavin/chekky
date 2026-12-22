package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"github.com/korjavin/chekky/internal/extraction/haiku"
)

// ck-00h.30 two-photo orientation matrix (rescoped 2026-12-22): 8 variants x
// 2 photos x 3 repeats, a hard cap of 48 calls in one process. The frozen-ten
// manifest mode above is untouched. Agreement between readings of two photos
// is not accuracy and not a statistic.

const photoCount, photoRepeats, maxPhotoCalls = 2, 3, 48

var photoRotations = []int{0, 90, 180, 270}
var photoPrompts = []string{"current", "hint"}

// photoList is PRIVATE and lives outside every checkout; paths are relative to it.
type photoList struct {
	ReferenceDate string `json:"reference_date"`
	Photos        []struct {
		ID   string `json:"id"`
		Path string `json:"path"`
		SHA  string `json:"sha256"`
	} `json:"photos"`
}

type photo struct {
	ID            string
	Width, Height int
	turned        map[int][]byte
}

type cell struct {
	Photo  string `json:"photo"`
	Prompt string `json:"prompt"`
	Rotate int    `json:"rotate_degrees_clockwise"`
	Repeat int    `json:"repeat"`
}

// cellResult is PRIVATE: Headers hold receipt values.
type cellResult struct {
	cell
	Useful      bool                 `json:"useful"`
	Status      string               `json:"status"`
	Failure     string               `json:"failure,omitempty"`
	Rows        int                  `json:"accepted_rows"`
	Headers     haiku.ReceiptHeaders `json:"headers"`
	EvidenceSHA string               `json:"attempt_sha256"`
}

type headerFlag struct {
	Present    bool `json:"non_null"`
	EqualsMode bool `json:"equals_most_common"`
}
type sanitizedRepeat struct {
	Useful   bool       `json:"useful"`
	Rows     int        `json:"accepted_rows"`
	Failure  string     `json:"failure,omitempty"`
	Merchant headerFlag `json:"merchant"`
	Date     headerFlag `json:"date"`
	Total    headerFlag `json:"total"`
	Currency headerFlag `json:"currency"`
}
type sanitizedRow struct {
	Photo   string            `json:"photo"`
	Prompt  string            `json:"prompt"`
	Rotate  int               `json:"rotate_degrees_clockwise"`
	Repeats []sanitizedRepeat `json:"repeats"`
}
type photoDims struct {
	Photo  string `json:"photo"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}
type photoSummary struct {
	Calls                    int            `json:"calls"`
	Failed                   int            `json:"failed_calls"`
	Unattempted              int            `json:"unattempted_calls"`
	Usage                    haiku.Usage    `json:"usage"`
	EstimatedCostNanodollars int64          `json:"estimated_cost_nanodollars"`
	ElapsedMS                int64          `json:"elapsed_ms"`
	PromptVersions           []string       `json:"prompt_versions"`
	FailureCodes             map[string]int `json:"failure_codes"`
	Photos                   []photoDims    `json:"photos_as_received"`
	Rows                     []sanitizedRow `json:"rows"`
	Note                     string         `json:"note"`
}
type photoReport struct {
	Summary              photoSummary         `json:"summary"`
	Cells                []cellResult         `json:"cells"` // PRIVATE
	ListSHA              string               `json:"photo_list_sha256"`
	ReferenceDate        string               `json:"reference_date"`
	StartedAt            time.Time            `json:"started_at"`
	FinishedAt           time.Time            `json:"finished_at"`
	BinarySHA            string               `json:"executable_sha256"`
	ExecutableProvenance executableProvenance `json:"executable_provenance"`
	Build                *debug.BuildInfo     `json:"build_info"`
}

const agreementNote = "Agreement between readings of two photos, not accuracy, and not a statistic."

// planCells interleaves repeats outermost so call-to-call drift spreads over
// every variant instead of landing on one.
func planCells(photos []photo) []cell {
	cells := []cell{}
	for rep := 1; rep <= photoRepeats; rep++ {
		for _, p := range photos {
			for _, prompt := range photoPrompts {
				for _, deg := range photoRotations {
					cells = append(cells, cell{Photo: p.ID, Prompt: prompt, Rotate: deg, Repeat: rep})
				}
			}
		}
	}
	return cells
}

// privateInput reads a private file only from outside every checkout and only
// when neither group nor others can read it.
func privateInput(path string, limit int64) ([]byte, error) {
	// Absolute first: a relative EvalSymlinks result stops the ancestor walk at ".".
	abs, e := filepath.Abs(path)
	if e != nil {
		return nil, errors.New("private_input_unavailable")
	}
	resolved, e := filepath.EvalSymlinks(abs)
	if e != nil {
		return nil, errors.New("private_input_unavailable")
	}
	info, e := os.Stat(resolved)
	if e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || insideCheckout(filepath.Dir(resolved)) {
		return nil, errors.New("private_input_outside_checkout_0600_required")
	}
	return readBounded(resolved, limit)
}

// withinImageLimits mirrors the adapter's local photo limits
// (internal/extraction/haiku/client.go: 10 MB base64-encoded, 8000 px), so a
// variant that would fail locally is reported before any call, never resized.
func withinImageLimits(b []byte) bool {
	cfg, format, e := image.DecodeConfig(bytes.NewReader(b))
	return e == nil && format == "jpeg" && cfg.Width <= 8000 && cfg.Height <= 8000 && base64.StdEncoding.EncodedLen(len(b)) <= 10_000_000
}

func loadPhotos(path string) (photoList, []photo, []byte, error) {
	var l photoList
	b, e := privateInput(path, 64*1024)
	if e != nil {
		return l, nil, nil, e
	}
	if json.Unmarshal(b, &l) != nil || len(l.Photos) != photoCount {
		return l, nil, nil, errors.New("two_photo_list_required")
	}
	if _, e = time.Parse("2006-01-02", l.ReferenceDate); e != nil || len(l.ReferenceDate) != 10 {
		return l, nil, nil, errors.New("reference_date_required")
	}
	photos := []photo{}
	seen := map[string]bool{}
	for i, s := range l.Photos {
		// Fixed public labels: a private filename or merchant never becomes an ID.
		if s.ID != []string{"A", "B"}[i] || seen[s.SHA] {
			return l, nil, nil, errors.New("photos_A_then_B_distinct_required")
		}
		seen[s.SHA] = true
		img, e := privateInput(resolve(filepath.Dir(path), s.Path), 32*1024*1024)
		if e != nil {
			return l, nil, nil, e
		}
		if hash(img) != s.SHA {
			return l, nil, nil, errors.New("photo_hash_mismatch")
		}
		cfg, format, e := image.DecodeConfig(bytes.NewReader(img))
		if e != nil || format != "jpeg" {
			return l, nil, nil, errors.New("jpeg_photo_required")
		}
		if cfg.Width > 8000 || cfg.Height > 8000 {
			return l, nil, nil, errors.New("photo_exceeds_image_limits")
		}
		p := photo{ID: s.ID, Width: cfg.Width, Height: cfg.Height, turned: map[int][]byte{}}
		for _, deg := range photoRotations {
			if p.turned[deg], e = rotateJPEG(img, deg); e != nil {
				return l, nil, nil, e
			}
			if !withinImageLimits(p.turned[deg]) {
				return l, nil, nil, fmt.Errorf("photo_%s_rotate_%d_exceeds_image_limits", s.ID, deg)
			}
		}
		photos = append(photos, p)
	}
	return l, photos, b, nil
}

func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// mostCommon is the strictly most frequent non-null value; a tie has none.
func mostCommon(values []string) string {
	n := map[string]int{}
	best, top, tied := "", 0, false
	for _, v := range values {
		if v == "" {
			continue
		}
		n[v]++
		switch {
		case n[v] > top:
			best, top, tied = v, n[v], false
		case n[v] == top && v != best:
			tied = true
		}
	}
	if tied {
		return ""
	}
	return best
}

// sanitize keeps only booleans and counts: never a header value.
func sanitize(results []cellResult) []sanitizedRow {
	modes := map[string][4]string{}
	byPhoto := map[string][4][]string{}
	for _, r := range results {
		if r.Useful {
			v := byPhoto[r.Photo]
			for i, h := range []*string{r.Headers.Merchant, r.Headers.Date, r.Headers.Total, r.Headers.Currency} {
				v[i] = append(v[i], value(h))
			}
			byPhoto[r.Photo] = v
		}
	}
	for p, v := range byPhoto {
		modes[p] = [4]string{mostCommon(v[0]), mostCommon(v[1]), mostCommon(v[2]), mostCommon(v[3])}
	}
	rows := []sanitizedRow{}
	index := map[string]int{}
	for _, r := range results {
		key := fmt.Sprintf("%s/%s/%d", r.Photo, r.Prompt, r.Rotate)
		i, ok := index[key]
		if !ok {
			i = len(rows)
			index[key] = i
			rows = append(rows, sanitizedRow{Photo: r.Photo, Prompt: r.Prompt, Rotate: r.Rotate, Repeats: []sanitizedRepeat{}})
		}
		m := modes[r.Photo]
		flag := func(h *string, mode string) headerFlag {
			return headerFlag{Present: h != nil, EqualsMode: h != nil && mode != "" && *h == mode}
		}
		rows[i].Repeats = append(rows[i].Repeats, sanitizedRepeat{Useful: r.Useful, Rows: r.Rows, Failure: r.Failure, Merchant: flag(r.Headers.Merchant, m[0]), Date: flag(r.Headers.Date, m[1]), Total: flag(r.Headers.Total, m[2]), Currency: flag(r.Headers.Currency, m[3])})
	}
	return rows
}

func runPhotos(path, output string, budget time.Duration) error {
	if budget < time.Minute || budget > 20*time.Minute {
		return errors.New("budget_out_of_range")
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	provenance, build, e := currentProvenance()
	if e != nil {
		return e
	} // Before private inputs, credentials, or inference.
	list, photos, listBytes, e := loadPhotos(path)
	if e != nil {
		return e
	}
	cells := planCells(photos)
	if len(cells) != maxPhotoCalls {
		return errors.New("call_cap_exceeded")
	}
	dir, e := privateOutput(output)
	if e != nil {
		return e
	}
	client, e := stashClient(ctx, "secrets/mouse-clean-28/anthropic-api-key")
	if e != nil {
		return e
	}
	r := photoReport{ListSHA: hash(listBytes), ReferenceDate: list.ReferenceDate, StartedAt: time.Now().UTC(), ExecutableProvenance: provenance, Build: build}
	r.Summary.FailureCodes = map[string]int{}
	r.Summary.Note = agreementNote
	r.Summary.PromptVersions = []string{haiku.ReceiptPromptVersion, haiku.ProbeRotationHintPromptVersion}
	for _, p := range photos {
		r.Summary.Photos = append(r.Summary.Photos, photoDims{Photo: p.ID, Width: p.Width, Height: p.Height})
	}
	if executable, e := os.Executable(); e == nil {
		if b, e := readBounded(executable, 64*1024*1024); e == nil {
			r.BinarySHA = hash(b)
		}
	}
	if r.BinarySHA == "" {
		return errors.New("executable_provenance_required")
	}
	if _, e = writePrivateBytes(dir, "photo-list-copy.json", listBytes); e != nil {
		return e
	}
	byID := map[string]photo{}
	for _, p := range photos {
		byID[p.ID] = p
	}
	for i, c := range cells {
		if ctx.Err() != nil {
			break
		}
		img := byID[c.Photo].turned[c.Rotate]
		// Each sent image is bound to its own hash, never the original's.
		in := haiku.Input{SourceSHA256: hash(img), ReferenceDate: list.ReferenceDate, PreprocessorVersion: preprocessorFor(c.Rotate), Coverage: haiku.Coverage{ExpectedImages: 1, Complete: true}, Images: []haiku.Image{{Bytes: img, MediaType: "image/jpeg", Page: 1, Tile: 1}}}
		call := client.ExtractReceipt
		if c.Prompt == "hint" {
			call = client.ProbeExtractReceiptRotationHint
		}
		rr, callErr := call(ctx, in)
		h, e := writePrivate(dir, fmt.Sprintf("attempt-%02d.json", i+1), rr)
		if e != nil {
			return e
		}
		res := cellResult{cell: c, Useful: rr.Useful(), Status: rr.Status, Rows: len(rr.Rows), Headers: rr.Headers, EvidenceSHA: h}
		r.Summary.Calls++
		if callErr != nil {
			r.Summary.Failed++
		}
		if rr.Failure != nil {
			res.Failure = rr.Failure.Code
			r.Summary.FailureCodes[rr.Failure.Code]++
		}
		u := &r.Summary.Usage
		u.InputTokens += rr.Usage.InputTokens
		u.OutputTokens += rr.Usage.OutputTokens
		u.CacheCreationInputTokens += rr.Usage.CacheCreationInputTokens
		u.CacheReadInputTokens += rr.Usage.CacheReadInputTokens
		r.Cells = append(r.Cells, res)
		if stopCode(rr.Failure) {
			break
		}
	}
	r.FinishedAt = time.Now().UTC()
	r.Summary.Unattempted = len(cells) - r.Summary.Calls
	r.Summary.ElapsedMS = r.FinishedAt.Sub(r.StartedAt).Milliseconds()
	// Current <=100k prompt price, no cache requested: $0.10/$0.50 per MTok.
	r.Summary.EstimatedCostNanodollars = r.Summary.Usage.InputTokens*100 + r.Summary.Usage.OutputTokens*500
	r.Summary.Rows = sanitize(r.Cells)
	if _, e = writePrivate(dir, "report.json", r); e != nil {
		return e
	}
	// Only the sanitized summary reaches the console. Private payloads stay in dir.
	safe, _ := json.Marshal(r.Summary)
	fmt.Println(string(safe))
	if r.Summary.Unattempted != 0 {
		return errors.New("live_contract_incomplete_see_private_evidence")
	}
	return nil
}
