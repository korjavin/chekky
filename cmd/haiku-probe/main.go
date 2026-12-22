// haiku-probe is an explicitly invoked, bounded private corpus experiment.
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
	"runtime/debug"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/korjavin/chekky/internal/extraction/haiku"
)

type referenceRow struct {
	Name      *string `json:"name"`
	Quantity  *string `json:"qty"`
	LineTotal *string `json:"line_total"`
}
type sample struct {
	ID           string   `json:"id"`
	Source       string   `json:"source"`
	SHA          string   `json:"source_sha256"`
	Kind         string   `json:"source_kind"`
	Role         string   `json:"role"`
	Intake       string   `json:"corpus_intake_at"`
	Images       []string `json:"images"`
	Unresolved   []string `json:"unresolved_fields"`
	RawReference string   `json:"raw_reference"`
	RawSHA       string   `json:"raw_reference_sha256"`
	Expected     struct {
		Items []referenceRow `json:"items"`
	} `json:"expected"`
}
type manifest struct {
	FrozenAt   string `json:"frozen_at"`
	Status     string `json:"status"`
	Annotation struct {
		Model           string `json:"model"`
		LabelsSHA       string `json:"labels_json_sha256"`
		InstructionsSHA string `json:"instructions_script_sha256"`
	} `json:"annotation"`
	Documents []sample `json:"documents"`
}
type counts struct {
	PlannedDocuments         int            `json:"planned_documents"`
	PlannedReferenceRows     int            `json:"planned_reference_rows"`
	Unattempted              int            `json:"unattempted_documents"`
	Calls                    int            `json:"calls"`
	Successful               int            `json:"successful_calls"`
	Failed                   int            `json:"failed_calls"`
	Complete                 int            `json:"complete_documents"`
	Partial                  int            `json:"partial_documents"`
	Empty                    int            `json:"empty_documents"`
	Useful                   int            `json:"useful_documents,omitempty"`      // receipt mode
	Unsupported              int            `json:"unsupported_documents,omitempty"` // receipt mode: local image limits
	Candidates               int            `json:"candidate_rows"`
	Extracted                int            `json:"extracted_rows"`
	Rejected                 int            `json:"rejected_rows"`
	CategoryFallbacks        int            `json:"category_fallbacks"`
	NullQuantity             int            `json:"null_quantity"`
	NullUnitPrice            int            `json:"null_unit_price"`
	NullLineTotal            int            `json:"null_line_total"`
	NullEvidence             int            `json:"null_image_evidence"`
	References               int            `json:"reference_rows"`
	EligibleReferences       int            `json:"eligible_reference_rows"`
	UnknownReferences        int            `json:"unknown_reference_rows"`
	AmbiguousReferences      int            `json:"ambiguous_reference_rows"`
	Associated               int            `json:"ordered_name_amount_agreement"`
	UnmatchedReferences      int            `json:"unmatched_eligible_references"`
	UnmatchedPredictions     int            `json:"unmatched_predictions"`
	QuantityCompared         int            `json:"associated_quantity_compared"`
	QuantityAgreed           int            `json:"associated_quantity_agreement"`
	UnresolvedFlags          int            `json:"unresolved_reference_flags"`
	Usage                    haiku.Usage    `json:"usage"`
	ElapsedMS                int64          `json:"elapsed_ms"`
	EstimatedCostNanodollars int64          `json:"estimated_cost_nanodollars"`
	FailureCodes             map[string]int `json:"failure_codes"`
}
type report struct {
	Counts                    counts               `json:"counts"`
	ManifestSHA               string               `json:"manifest_sha256"`
	LabelsSHA                 string               `json:"labels_sha256"`
	AnnotationModel           string               `json:"annotation_model"`
	AnnotationInstructionsSHA string               `json:"annotation_instructions_sha256"`
	FrozenAt                  string               `json:"reference_frozen_at"`
	StartedAt                 time.Time            `json:"started_at"`
	FinishedAt                time.Time            `json:"finished_at"`
	BinarySHA                 string               `json:"executable_sha256"`
	CheckoutRevision          string               `json:"checkout_revision"`
	CheckoutDirty             bool                 `json:"checkout_dirty"`
	ExecutableProvenance      executableProvenance `json:"executable_provenance"`
	Build                     *debug.BuildInfo     `json:"build_info"`
	ReferenceStatus           string               `json:"reference_status"`
	CategoryAgreement         string               `json:"category_agreement"`
	SpanAgreement             string               `json:"source_span_agreement"`
	EvidenceSHA               []string             `json:"evidence_sha256"`
	Mode                      string               `json:"mode,omitempty"`
	Rotate                    int                  `json:"rotate_degrees_clockwise"`
	RotationHint              bool                 `json:"rotation_hint"`
	Documents                 []docResult          `json:"documents,omitempty"` // PRIVATE: headers
}

type options struct {
	mode    string // items: historical ck-00h.12 operation; receipt: production ExtractReceipt
	rotate  int
	hint    bool
	control string // private output directory of the upright current-prompt receipt run
}

func main() {
	manifestPath := flag.String("manifest", "", "existing frozen ten-camera manifest")
	output := flag.String("output", "", "NEW private output directory outside every git checkout")
	budget := flag.Duration("budget", 12*time.Minute, "whole run deadline (at most 20m)")
	var o options
	flag.StringVar(&o.mode, "mode", "items", "items (historical) or receipt (production full-receipt path)")
	flag.IntVar(&o.rotate, "rotate", 0, "receipt mode: turn each image clockwise by 0, 90, 180 or 270 degrees")
	flag.BoolVar(&o.hint, "rotation-hint", false, "receipt mode: append the probe-only orientation sentence to the prompt")
	flag.StringVar(&o.control, "control", "", "receipt mode: private output directory of the upright (-rotate 0, no hint) receipt run; required for every other variant")
	flag.Parse()
	if err := run(*manifestPath, *output, *budget, o); err != nil {
		fmt.Fprintln(os.Stderr, "haiku-probe: "+err.Error())
		os.Exit(1)
	}
}
func hash(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func readBounded(path string, limit int64) ([]byte, error) {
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
func resolve(base, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(base, p)
}

// Refuse any checkout ancestor, including worktrees (.git is a file), and
// symlinked checkout paths. Never reuse a directory or overwrite evidence.
func privateOutput(path string) (string, error) {
	abs, e := filepath.Abs(path)
	if e != nil || path == "" {
		return "", errors.New("output_required")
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
		return "", errors.New("new_output_directory_required")
	}
	return abs, nil
}
func writePrivate(dir, name string, v any) (string, error) {
	b, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return "", errors.New("evidence_encode")
	}
	return writePrivateBytes(dir, name, b)
}
func writePrivateBytes(dir, name string, b []byte) (string, error) {
	f, e := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return "", errors.New("evidence_create")
	}
	_, e = f.Write(b)
	if e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e != nil || closeErr != nil {
		return "", errors.New("evidence_write")
	}
	return hash(b), nil
}

func prepare(path string) (manifest, []haiku.Input, []byte, error) {
	var m manifest
	b, e := readBounded(path, 1024*1024)
	if e != nil {
		return m, nil, nil, e
	}
	if json.Unmarshal(b, &m) != nil || len(m.Documents) != 10 || m.Annotation.Model != "claude-opus-5-5" || m.Annotation.InstructionsSHA == "" {
		return m, nil, nil, errors.New("frozen_ten_manifest_required")
	}
	if _, e = time.Parse(time.RFC3339, m.FrozenAt); e != nil {
		return m, nil, nil, errors.New("frozen_timestamp_required")
	}
	base := filepath.Dir(path)
	labels, e := readBounded(filepath.Join(base, "labels.json"), 1024*1024)
	if e != nil || hash(labels) != m.Annotation.LabelsSHA {
		return m, nil, nil, errors.New("frozen_labels_hash_mismatch")
	}
	berlin, e := time.LoadLocation("Europe/Berlin")
	if e != nil {
		return m, nil, nil, errors.New("timezone_unavailable")
	}
	inputs := []haiku.Input{}
	seen := map[string]bool{}
	for _, s := range m.Documents {
		if s.Kind != "camera_original" || s.Role != "legible" || len(s.Images) != 1 || seen[s.SHA] {
			return m, nil, nil, errors.New("ten_independent_originals_required")
		}
		seen[s.SHA] = true
		source, e := readBounded(resolve(base, s.Source), 8_000_000)
		if e != nil || hash(source) != s.SHA {
			return m, nil, nil, errors.New("frozen_source_hash_mismatch")
		}
		img, e := readBounded(resolve(base, s.Images[0]), 8_000_000)
		if e != nil || hash(img) != s.SHA {
			return m, nil, nil, errors.New("original_image_bytes_required")
		}
		ref, e := readBounded(resolve(base, s.RawReference), 1024*1024)
		if e != nil || hash(ref) != s.RawSHA {
			return m, nil, nil, errors.New("frozen_reference_hash_mismatch")
		}
		t, e := time.Parse(time.RFC3339, s.Intake)
		if e != nil {
			return m, nil, nil, errors.New("intake_timestamp_required")
		}
		inputs = append(inputs, haiku.Input{SourceSHA256: s.SHA, ReferenceDate: t.In(berlin).Format("2006-01-02"), PreprocessorVersion: "camera-as-is-v1", Coverage: haiku.Coverage{ExpectedImages: 1, Complete: true}, Images: []haiku.Image{{Bytes: img, MediaType: "image/jpeg", Page: 1, Tile: 1}}})
	}
	return m, inputs, b, nil
}
func run(path, output string, budget time.Duration, o options) error {
	if budget < time.Minute || budget > 20*time.Minute {
		return errors.New("budget_out_of_range")
	}
	upright := o.mode == "receipt" && o.rotate == 0 && !o.hint
	switch {
	case o.mode != "items" && o.mode != "receipt":
		return errors.New("mode_invalid")
	case o.mode == "items" && (o.rotate != 0 || o.hint || o.control != ""):
		return errors.New("items_mode_is_historical_only")
	case o.rotate != 0 && o.rotate != 90 && o.rotate != 180 && o.rotate != 270:
		return errors.New("rotate_angle")
	case o.mode == "receipt" && upright != (o.control == ""):
		return errors.New("control_required_for_non_upright_variant_only")
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	provenance, build, e := currentProvenance()
	if e != nil {
		return e
	} // Before private inputs, credentials, or inference.
	m, inputs, manifestBytes, e := prepare(path)
	if e != nil {
		return e
	}
	var control []docResult
	if o.control != "" {
		if control, e = loadControl(o.control, hash(manifestBytes)); e != nil {
			return e
		}
	}
	if o.mode == "receipt" {
		// Each sent image is bound to its own hash, never the original sample's.
		for i := range inputs {
			img, e := rotateJPEG(inputs[i].Images[0].Bytes, o.rotate)
			if e != nil {
				return e
			}
			inputs[i].Images[0].Bytes = img
			inputs[i].SourceSHA256 = hash(img)
			inputs[i].PreprocessorVersion = preprocessorFor(o.rotate)
		}
	}
	dir, e := privateOutput(output)
	if e != nil {
		return e
	}
	// Capture stdout in memory only; never include stderr or the key in errors.
	keyCtx, keyCancel := context.WithTimeout(ctx, 10*time.Second)
	defer keyCancel()
	key, e := exec.CommandContext(keyCtx, "kv", "get", "secrets/mouse-clean-28/anthropic-api-key").Output()
	if e != nil || len(strings.TrimSpace(string(key))) == 0 {
		return errors.New("stash_credential_unavailable")
	}
	client, e := haiku.New(haiku.Options{APIKey: strings.TrimSpace(string(key))})
	if e != nil {
		return errors.New("credential_invalid")
	}
	// The client retains an immutable credential string until process exit;
	// memory-only handling is not a claim of secure memory erasure.
	r := report{ManifestSHA: hash(manifestBytes), LabelsSHA: m.Annotation.LabelsSHA, AnnotationModel: m.Annotation.Model, AnnotationInstructionsSHA: m.Annotation.InstructionsSHA, FrozenAt: m.FrozenAt, StartedAt: time.Now().UTC(), ReferenceStatus: "provisional_machine_reference_not_certified_accuracy", CategoryAgreement: "unmeasured_no_labels", SpanAgreement: "unmeasured_no_labels", Counts: counts{FailureCodes: map[string]int{}}}
	r.Mode, r.Rotate, r.RotationHint = o.mode, o.rotate, o.hint
	r.Build = build
	r.ExecutableProvenance = provenance
	r.CheckoutRevision = provenance.CheckoutRevision
	r.CheckoutDirty = provenance.CheckoutDirty
	r.Counts.PlannedDocuments = len(m.Documents)
	for _, s := range m.Documents {
		r.Counts.PlannedReferenceRows += len(s.Expected.Items)
	}
	if executable, e := os.Executable(); e == nil {
		if b, e := readBounded(executable, 64*1024*1024); e == nil {
			r.BinarySHA = hash(b)
		}
	}
	if r.BinarySHA == "" {
		return errors.New("executable_provenance_required")
	}
	if _, e = writePrivateBytes(dir, "frozen-manifest-copy.json", manifestBytes); e != nil {
		return e
	}
	for i, in := range inputs {
		if ctx.Err() != nil {
			break
		}
		var result haiku.Result
		var evidence any
		var callErr error
		doc := docResult{Index: i + 1, ReferenceRows: len(m.Documents[i].Expected.Items)}
		if o.mode == "receipt" {
			call := client.ExtractReceipt
			if o.hint {
				call = client.ProbeExtractReceiptRotationHint
			}
			rr, err := call(ctx, in)
			result, evidence, callErr = rr.Result, rr, err
			doc.Useful, doc.Headers = rr.Useful(), rr.Headers
		} else {
			result, callErr = client.Extract(ctx, in)
			evidence = result
		}
		h, e := writePrivate(dir, fmt.Sprintf("attempt-%02d.json", i+1), evidence)
		if e != nil {
			return e
		}
		r.EvidenceSHA = append(r.EvidenceSHA, h)
		before := r.Counts.Associated
		accumulate(&r.Counts, m.Documents[i], result, callErr)
		doc.Matched = r.Counts.Associated - before
		if o.mode == "receipt" {
			r.Documents = append(r.Documents, doc)
		}
		// Stop on scope-exposing auth/request errors; caller escalates them before
		// changing the contract. No blind repeat calls or silent model fallback.
		if result.Failure != nil && (result.Failure.Code == "http_invalid_request" || result.Failure.Code == "http_auth" || result.Failure.Code == "http_permission" || result.Failure.Code == "http_not_found" || result.Failure.Code == "http_billing") {
			break
		}
	}
	r.FinishedAt = time.Now().UTC()
	r.Counts.Unattempted = r.Counts.PlannedDocuments - r.Counts.Calls
	r.Counts.ElapsedMS = r.FinishedAt.Sub(r.StartedAt).Milliseconds()
	// Current <=100k prompt price, no cache requested: $0.10/$0.50 per MTok.
	r.Counts.EstimatedCostNanodollars = r.Counts.Usage.InputTokens*100 + r.Counts.Usage.OutputTokens*500
	if _, e = writePrivate(dir, "report.json", r); e != nil {
		return e
	}
	// Only aggregate counts reach the console. Private payloads stay in dir.
	safe, _ := json.Marshal(r.Counts)
	if o.mode == "receipt" {
		if upright {
			control = r.Documents
		}
		safe, _ = json.Marshal(map[string]any{"counts": r.Counts, "variant": summarize(r.Documents, control)})
	}
	fmt.Println(string(safe))
	if o.mode == "receipt" {
		if r.Counts.Calls != 10 {
			return errors.New("live_contract_incomplete_see_private_evidence")
		}
		return nil
	}
	if r.Counts.Calls != 10 || r.Counts.Extracted == 0 {
		return errors.New("live_contract_incomplete_see_private_evidence")
	}
	return nil
}
