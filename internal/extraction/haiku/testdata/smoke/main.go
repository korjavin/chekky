// Test-only, explicitly invoked ONE-call smoke on ONE already authorized image.
// No corpus/replay/quality machinery. Run plain go run . from this directory
// in a clean committed checkout. All private evidence stays outside checkouts.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/korjavin/chekky/internal/extraction/haiku"
)

// Existing owner-authorized frozen ten, unchanged; only its first image is used.
const manifestSHA = "cd6b4a3dc4efd344540b361cb0f3c52ad2bd7d295c03ce08a2ed6a7f6f186ff9"

func hash(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
func bounded(path string, limit int64) ([]byte, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, errors.New("private_input_unavailable")
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, limit+1))
	if e != nil || int64(len(b)) > limit {
		return nil, errors.New("private_input_limit")
	}
	return b, nil
}

func privateOutput(path string) (string, error) {
	if path == "" {
		return "", errors.New("output_required")
	}
	abs, e := filepath.Abs(path)
	if e != nil {
		return "", errors.New("output_path")
	}
	parent, e := filepath.EvalSymlinks(filepath.Dir(abs))
	if e != nil {
		return "", errors.New("output_parent_required")
	}
	for p := parent; ; p = filepath.Dir(p) {
		if _, e := os.Lstat(filepath.Join(p, ".git")); e == nil {
			return "", errors.New("output_inside_checkout")
		}
		if p == filepath.Dir(p) {
			break
		}
	}
	abs = filepath.Join(parent, filepath.Base(abs))
	if e = os.Mkdir(abs, 0700); e != nil {
		return "", errors.New("new_output_required")
	}
	return abs, nil
}
func write(dir, name string, b []byte) error {
	f, e := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return errors.New("evidence_create")
	}
	_, e = f.Write(b)
	if e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e != nil || closeErr != nil {
		return errors.New("evidence_write")
	}
	return nil
}

func run(manifestPath, output string) error {
	// Exact established gate, BEFORE private input/output, stash or inference.
	p, build, e := currentProvenance()
	if e != nil {
		return e
	}
	manifest, e := bounded(manifestPath, 1024*1024)
	if e != nil {
		return e
	}
	if hash(manifest) != manifestSHA {
		return errors.New("existing_authorized_manifest_required")
	}
	var m struct {
		Documents []struct {
			Source string `json:"source"`
			SHA    string `json:"source_sha256"`
			Intake string `json:"corpus_intake_at"`
			Kind   string `json:"source_kind"`
		} `json:"documents"`
	}
	if json.Unmarshal(manifest, &m) != nil || len(m.Documents) != 10 || m.Documents[0].Kind != "camera_original" {
		return errors.New("authorized_source_required")
	}
	sample := m.Documents[0]
	path := sample.Source
	if !filepath.IsAbs(path) {
		path = filepath.Join(filepath.Dir(manifestPath), path)
	}
	image, e := bounded(path, 8_000_000)
	if e != nil {
		return e
	}
	if hash(image) != sample.SHA {
		return errors.New("original_hash_mismatch")
	}
	intake, e := time.Parse(time.RFC3339, sample.Intake)
	if e != nil {
		return errors.New("intake_timestamp_required")
	}
	berlin, e := time.LoadLocation("Europe/Berlin")
	if e != nil {
		return errors.New("timezone_unavailable")
	}
	in := haiku.Input{SourceSHA256: sample.SHA, ReferenceDate: intake.In(berlin).Format("2006-01-02"), PreprocessorVersion: "original-as-is-v1", Coverage: haiku.Coverage{ExpectedImages: 1, Complete: true}, Images: []haiku.Image{{Bytes: image, MediaType: "image/jpeg", Page: 1, Tile: 1}}}
	executable, e := os.Executable()
	if e != nil {
		return errors.New("executable_unavailable")
	}
	binary, e := bounded(executable, 64*1024*1024)
	if e != nil {
		return e
	}
	dir, e := privateOutput(output)
	if e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	keyCtx, keyCancel := context.WithTimeout(ctx, 10*time.Second)
	defer keyCancel()
	key, e := exec.CommandContext(keyCtx, "kv", "get", "secrets/chekky/anthropic-api-key").Output()
	if e != nil || len(strings.TrimSpace(string(key))) == 0 {
		return errors.New("stash_credential_unavailable")
	}
	c, e := haiku.New(haiku.Options{APIKey: strings.TrimSpace(string(key))})
	if e != nil {
		return errors.New("credential_invalid")
	}
	r, callErr := c.ExtractReceipt(ctx, in) // Exactly one request, no retries/fallbacks.
	b, e := json.MarshalIndent(r, "", "  ")
	if e != nil {
		return errors.New("evidence_encode")
	}
	if e = write(dir, "attempt.json", b); e != nil {
		return e
	}
	evidence := map[string]any{"executable_provenance": p, "build_info": build, "executable_sha256": hash(binary), "manifest_sha256": hash(manifest), "attempt_sha256": hash(b), "raw_request_sha256": hash(r.RawRequest), "raw_response_sha256": hash(r.RawResponse), "source_sha256": sample.SHA}
	b, e = json.MarshalIndent(evidence, "", "  ")
	if e != nil {
		return errors.New("evidence_encode")
	}
	if e = write(dir, "provenance.json", b); e != nil {
		return e
	}
	headers := 0
	for _, v := range []*string{r.Headers.Merchant, r.Headers.Date, r.Headers.Total, r.Headers.Currency} {
		if v != nil {
			headers++
		}
	}
	aggregate := map[string]any{"calls": 1, "status": r.Status, "accepted_headers": headers, "accepted_items": len(r.Rows), "quarantined_items": len(r.Rejected), "quarantined_headers": len(r.RejectedHeaders), "structural_valid": r.StructuralValid, "model_reported_complete": r.ReportedComplete, "input_coverage_complete": r.Provenance.Coverage.Complete, "usage": r.Usage}
	safe, _ := json.Marshal(aggregate)
	fmt.Println(string(safe))
	if callErr != nil || !r.Useful() || headers == 0 || len(r.Rows) == 0 {
		return errors.New("live_contract_not_demonstrated_see_private_evidence")
	}
	return nil
}
func main() {
	manifest := flag.String("manifest", "", "existing authorized frozen manifest")
	output := flag.String("output", "", "NEW private directory outside every checkout")
	flag.Parse()
	if e := run(*manifest, *output); e != nil {
		fmt.Fprintln(os.Stderr, "receipt-smoke: "+e.Error())
		os.Exit(1)
	}
}
