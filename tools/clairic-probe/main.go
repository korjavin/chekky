// clairic-probe is an explicitly invoked integration experiment, not an app adapter.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

type Sample struct {
	ID                string    `json:"id"`
	Source            string    `json:"source"`
	SourceKind        string    `json:"source_kind"`
	Role              string    `json:"role"`
	ReceivedAt        string    `json:"original_received_at"`
	IntakeAt          string    `json:"corpus_intake_at,omitempty"`
	UnresolvedFields  []string  `json:"unresolved_fields"`
	ReferenceArtifact string    `json:"reference_artifact,omitempty"`
	ReferenceSHA256   string    `json:"reference_sha256,omitempty"`
	ReferenceDate     string    `json:"reference_date"`
	SourceSHA256      string    `json:"source_sha256"`
	ImageSHA256       []string  `json:"image_sha256"`
	Features          []string  `json:"features"`
	ItemCases         []string  `json:"item_cases"`
	Images            []string  `json:"images"`
	Expected          *Document `json:"expected,omitempty"`
}
type Manifest struct {
	ExperimentID                 string   `json:"experiment_id"`
	FrozenAt                     string   `json:"frozen_at"`
	Seal                         string   `json:"seal_sha256"`
	Synthetic                    bool     `json:"synthetic"`
	AnnotationModel              string   `json:"annotation_model"`
	AnnotationInstructionsSHA256 string   `json:"annotation_instructions_sha256"`
	AnnotationRawSHA256          string   `json:"annotation_raw_sha256"`
	LabelStatus                  string   `json:"label_status"`
	SourceManifestSHA256         string   `json:"source_manifest_sha256,omitempty"`
	LabelFrozenAt                string   `json:"label_frozen_at,omitempty"`
	Samples                      []Sample `json:"samples"`
}
type Summary struct {
	Contract                 string    `json:"contract"`
	Synthetic                bool      `json:"synthetic"`
	Samples                  int       `json:"samples"`
	Completed                int       `json:"completed"`
	Failed                   int       `json:"failed"`
	Labeled                  int       `json:"labeled"`
	ReceiptDenominator       int       `json:"receipt_denominator"`
	CorrectDateAndTotal      int       `json:"correct_date_and_total"`
	CorrectCurrency          int       `json:"correct_currency"`
	NegativeControlsRejected int       `json:"negative_controls_without_header_success"`
	Items                    ItemScore `json:"items"`
	GatePassed               bool      `json:"gate_passed"`
	DiagnosticTargetsMet     bool      `json:"diagnostic_targets_met"`
	ValidHeaders             int       `json:"valid_headers"`
	UnresolvedReferences     int       `json:"unresolved_references"`
	LabeledDates             int       `json:"labeled_dates"`
	LabeledTotals            int       `json:"labeled_totals"`
	LabeledCurrencies        int       `json:"labeled_currencies"`
	MatchingDates            int       `json:"matching_dates"`
	MatchingTotals           int       `json:"matching_totals"`
	MissingDates             int       `json:"missing_dates"`
	MissingTotals            int       `json:"missing_totals"`
	MissingCurrencies        int       `json:"missing_currencies"`
	CallAttempts             int       `json:"call_attempts"`
	CallFailures             int       `json:"call_failures"`
	RowCallFailures          int       `json:"row_call_failures"`
	RowCallAttempts          int       `json:"row_call_attempts"`
	ItemContractErrors       int       `json:"item_contract_errors"`
}
type Experiment struct {
	StartedAt          string               `json:"started_at"`
	FinishedAt         string               `json:"finished_at"`
	Commit             string               `json:"git_commit"`
	Dirty              bool                 `json:"git_dirty"`
	GoVersion          string               `json:"go_version"`
	Renderer           string               `json:"renderer"`
	TokenKey           string               `json:"token_key"`
	AccountKey         string               `json:"account_key"`
	ManifestSHA256     string               `json:"manifest_sha256"`
	InputSchemaSHA256  string               `json:"input_schema_sha256"`
	OutputSchemaSHA256 string               `json:"output_schema_sha256"`
	Contract           string               `json:"contract"`
	Taxonomy           string               `json:"taxonomy"`
	Model              string               `json:"model"`
	Executable         ExecutableProvenance `json:"executable"`
}

const tokenKey = "secrets/chekky/cf-ai-token"
const accountKey = "secrets/chekky/cf-account-id"

type API struct {
	client                                 *http.Client
	token, account                         string
	calls, failures, rowCalls, rowFailures int
}

func main() {
	generate := flag.String("generate", "", "create synthetic PDF/PNG corpus and manifest in a new directory (requires pdftoppm)")
	freeze := flag.String("freeze", "", "validate and freeze a private labeled manifest before any inference")
	manifest := flag.String("manifest", "", "frozen local manifest; private sources stay outside git")
	output := flag.String("private-output", "", "new private directory outside every git checkout; never stdout raw responses")
	checkProvenance := flag.Bool("check-provenance", false, "check executable/checkout provenance without credentials, files or inference")
	flag.Parse()
	if *checkProvenance {
		p, err := currentProvenance()
		_ = json.NewEncoder(os.Stdout).Encode(p)
		if err != nil {
			fmt.Fprintln(os.Stderr, safeError(err))
			os.Exit(1)
		}
		return
	}
	if *generate != "" {
		if err := generateFixtures(*generate); err != nil {
			fmt.Fprintln(os.Stderr, safeError(err))
			os.Exit(1)
		}
		fmt.Println("synthetic corpus generated")
		return
	}
	if *freeze != "" {
		if *output == "" {
			fmt.Fprintln(os.Stderr, "private_output_required")
			os.Exit(2)
		}
		if err := freezeManifest(*freeze, *output); err != nil {
			fmt.Fprintln(os.Stderr, safeError(err))
			os.Exit(1)
		}
		fmt.Println("corpus frozen; no inference performed")
		return
	}
	if *manifest == "" || *output == "" {
		flag.Usage()
		os.Exit(2)
	}
	summary, err := run(*manifest, *output)
	if err != nil {
		fmt.Fprintln(os.Stderr, safeError(err))
		os.Exit(1)
	}
	_ = json.NewEncoder(os.Stdout).Encode(summary)
	if !summary.GatePassed {
		os.Exit(1)
	}
}

// Only constant diagnostic text is returned. Filesystem errors never reveal local paths.
func safeError(err error) string {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		if errors.Is(err, os.ErrExist) {
			return "local_output_already_exists"
		}
		if errors.Is(err, os.ErrNotExist) {
			return "local_path_missing"
		}
		return "local_file_io_failed"
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return "external_command_failed"
	}
	var commandErr *exec.Error
	if errors.As(err, &commandErr) {
		return "required_command_unavailable"
	}
	return err.Error()
}

func privateDir(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	// Resolve parent symlinks before checking for a checkout. The new leaf cannot exist.
	parent, err := filepath.EvalSymlinks(filepath.Dir(absolute))
	if err != nil {
		return err
	}
	for p := parent; ; p = filepath.Dir(p) {
		if _, err = os.Lstat(filepath.Join(p, ".git")); err == nil {
			return errors.New("private output inside checkout")
		}
		if filepath.Dir(p) == p {
			break
		}
	}
	return os.Mkdir(filepath.Join(parent, filepath.Base(absolute)), 0700)
}
func writeJSON(dir, name string, value any) error {
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), append(b, '\n'), 0600)
}
func stash(key string) (string, error) {
	if !strings.HasPrefix(key, "secrets/") {
		return "", errors.New("credential must use secrets stash key")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "kv", "get", key).Output()
	if err != nil {
		return "", errors.New("stash prerequisite missing")
	}
	s := strings.TrimSpace(string(out))
	if s == "" {
		return "", errors.New("empty stash value")
	}
	return s, nil
}
func newAPI() (*API, error) {
	token, err := stash(tokenKey)
	if err != nil {
		return nil, errors.New("token_stash_key_unavailable")
	}
	a := &API{token: token, client: &http.Client{Timeout: 120 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect refused") }}}
	a.account, err = stash(accountKey)
	if err != nil {
		return nil, errors.New("account_stash_key_unavailable")
	}
	if !regexp.MustCompile(`^[a-fA-F0-9]{32}$`).MatchString(a.account) {
		return nil, errors.New("invalid account ID")
	}
	return a, nil
}
func (a *API) http(method, url string, body []byte) ([]byte, int, error) {
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		return nil, 0, errors.New("request creation failed")
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Content-Type", "application/json")
	response, err := a.client.Do(req)
	if err != nil {
		return nil, 0, errors.New("provider transport failed")
	}
	defer response.Body.Close()
	b, err := io.ReadAll(io.LimitReader(response.Body, 16*1024*1024+1))
	if err != nil || len(b) > 16*1024*1024 {
		return nil, response.StatusCode, errors.New("response read or size limit")
	}
	return b, response.StatusCode, nil
}
func (a *API) call(dir, pass string, request Request) (result Result, err error) {
	a.calls++
	if pass == "rows" {
		a.rowCalls++
	}
	defer func() {
		if err != nil {
			a.failures++
			if pass == "rows" {
				a.rowFailures++
			}
		}
	}()
	if err := writeJSON(dir, pass+"-request.json", request); err != nil {
		return result, err
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return result, err
	}
	if len(payload) > 16*1024*1024 {
		return result, errors.New("request body limit")
	}
	raw, status, err := a.http("POST", "https://api.cloudflare.com/client/v4/accounts/"+a.account+"/ai/run/"+model, payload)
	if err != nil {
		return result, err
	}
	if err = os.WriteFile(filepath.Join(dir, pass+"-response.json"), raw, 0600); err != nil {
		return result, err
	}
	if err = writeJSON(dir, pass+"-http.json", map[string]int{"status": status}); err != nil {
		return result, err
	}
	if status != http.StatusOK {
		return result, fmt.Errorf("provider HTTP %d", status)
	}
	var envelope struct {
		Success bool   `json:"success"`
		Result  Result `json:"result"`
	}
	if json.Unmarshal(raw, &envelope) != nil || !envelope.Success {
		return result, errors.New("invalid Workers AI envelope")
	}
	result = envelope.Result
	if err = writeJSON(dir, pass+"-usage.json", result.Usage); err != nil {
		return result, err
	}
	return result, checkedResult(result)
}
func loadImages(base string, paths []string) ([]EmbeddedImage, []string, error) {
	if len(paths) < 1 || len(paths) > 4 {
		return nil, nil, errors.New("require 1 to 4 rendered images")
	}
	var images []EmbeddedImage
	var hashes []string
	total := 0
	for _, path := range paths {
		p := path
		if !filepath.IsAbs(p) {
			p = filepath.Join(base, p)
		}
		f, err := os.Open(p)
		if err != nil {
			return nil, nil, errors.New("image unavailable")
		}
		b, readErr := io.ReadAll(io.LimitReader(f, 4*1024*1024+1))
		_ = f.Close()
		if readErr != nil || len(b) > 4*1024*1024 {
			return nil, nil, errors.New("image size limit")
		}
		total += len(b)
		if total > 8*1024*1024 {
			return nil, nil, errors.New("combined image limit")
		}
		mime := http.DetectContentType(b)
		if mime != "image/png" && mime != "image/jpeg" && mime != "image/webp" {
			return nil, nil, errors.New("only PNG JPEG WebP; render PDFs locally first")
		}
		sum := sha256.Sum256(b)
		hashes = append(hashes, hex.EncodeToString(sum[:]))
		images = append(images, EmbeddedImage{ContentType: mime, Base64: base64.StdEncoding.EncodeToString(b)})
	}
	return images, hashes, nil
}
func run(manifestPath, output string) (Summary, error) {
	summary := Summary{Contract: contractVersion}
	b, err := os.ReadFile(manifestPath)
	if err != nil {
		return summary, err
	}
	var manifest Manifest
	if json.Unmarshal(b, &manifest) != nil {
		return summary, errors.New("malformed_manifest")
	}
	if err = validateFrozen(manifest); err != nil {
		return summary, err
	}
	if err = privateDir(output); err != nil {
		return summary, err
	}
	meta, provenanceErr := experiment(b)
	if err = writeJSON(output, "experiment.json", meta); err != nil {
		return summary, err
	}
	if provenanceErr != nil {
		return summary, provenanceErr
	}
	if err = writeJSON(output, "frozen-manifest.json", manifest); err != nil {
		return summary, err
	}
	api, err := newAPI()
	if err != nil {
		_ = writeJSON(output, "failure.json", map[string]string{"error": safeError(err)})
		return summary, err
	}
	summary, err = runSamples(manifest, filepath.Dir(manifestPath), output, api)
	if err != nil {
		return summary, err
	}
	meta.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if err = writeJSON(output, "summary.json", struct {
		Summary    Summary    `json:"summary"`
		Experiment Experiment `json:"experiment"`
	}{summary, meta}); err != nil {
		return summary, err
	}
	return summary, nil
}

// The live and injected-transport paths share the same corpus accounting.
func runSamples(manifest Manifest, base, output string, api *API) (Summary, error) {
	summary := Summary{Contract: contractVersion}
	var err error
	summary.Synthetic = manifest.Synthetic
	summary.Samples = len(manifest.Samples)
	for i, sample := range manifest.Samples {
		dir := filepath.Join(output, fmt.Sprintf("sample-%03d", i+1))
		if err = os.Mkdir(dir, 0700); err != nil {
			return summary, err
		}
		if sample.Expected != nil {
			summary.Labeled++
			summary.UnresolvedReferences += len(sample.UnresolvedFields)
			if sample.Expected.Date != nil && !unresolved(sample, "date") {
				summary.LabeledDates++
			}
			if sample.Expected.Total != nil && !unresolved(sample, "total") {
				summary.LabeledTotals++
			}
			if sample.Expected.Currency != nil && !unresolved(sample, "currency") {
				summary.LabeledCurrencies++
			}
			if sample.Role == "legible" {
				summary.ReceiptDenominator++
			}
		}
		document, probeErr := probeSample(api, base, dir, sample)
		if sample.Expected != nil && len(sample.Expected.Items) > 0 {
			// A failed header call still owns its frozen row/case denominator.
			if probeErr != nil {
				summary.Items.add(evaluateItems(sample.Expected.Items, Document{}))
			} else {
				summary.Items.add(evaluateItems(sample.Expected.Items, document))
			}
		}
		if probeErr != nil {
			summary.Failed++
			if err = writeJSON(dir, "failure.json", map[string]string{"error": safeError(probeErr)}); err != nil {
				return summary, err
			}
			continue
		}
		summary.Completed++
		if document.Date == nil {
			summary.MissingDates++
		}
		if document.Total == nil {
			summary.MissingTotals++
		}
		if document.Currency == nil {
			summary.MissingCurrencies++
		}
		if document.ItemStatus == "contract_error" {
			summary.ItemContractErrors++
		}
		if document.HeaderStatus == "success" {
			summary.ValidHeaders++
		}
		if err = writeJSON(dir, "document.json", document); err != nil {
			return summary, err
		}
		if sample.Expected != nil {
			both := matchingDateAndTotal(*sample.Expected, document)
			both = both && !unresolved(sample, "date") && !unresolved(sample, "total")
			if sample.Expected.Date != nil && !unresolved(sample, "date") && equalString(sample.Expected.Date, document.Date) {
				summary.MatchingDates++
			}
			if sample.Expected.Total != nil && !unresolved(sample, "total") && equalDecimal(sample.Expected.Total, document.Total) {
				summary.MatchingTotals++
			}
			if both {
				summary.CorrectDateAndTotal++
			}
			if sample.Role == "legible" && sample.Expected.Currency != nil && !unresolved(sample, "currency") && equalString(sample.Expected.Currency, document.Currency) {
				summary.CorrectCurrency++
			}
			if sample.Role != "legible" && document.HeaderStatus != "success" {
				summary.NegativeControlsRejected++
			}
			if err = writeJSON(dir, "evaluation.json", map[string]bool{"correct_date_and_total": both}); err != nil {
				return summary, err
			}
		}
	}
	finalizeSummary(manifest, &summary, api)
	return summary, nil
}

func gatePassed(manifest Manifest, summary Summary) bool {
	// Owner 12085: quality scores and item recall are diagnostic, never gates.
	return !manifest.Synthetic && summary.Completed == 10 && summary.ValidHeaders > 0 && summary.CallFailures == 0 && summary.ItemContractErrors == 0
}
func finalizeSummary(manifest Manifest, summary *Summary, api *API) {
	summary.CallAttempts = api.calls
	summary.CallFailures = api.failures
	summary.RowCallAttempts = api.rowCalls
	summary.RowCallFailures = api.rowFailures
	summary.DiagnosticTargetsMet = summary.CorrectDateAndTotal >= 9 && summary.CorrectCurrency == 10
	summary.GatePassed = gatePassed(manifest, *summary)
}
func probeSample(api *API, base, dir string, sample Sample) (Document, error) {
	images, hashes, err := loadImages(base, sample.Images)
	if err != nil {
		return Document{}, err
	}
	if err = writeJSON(dir, "provenance.json", map[string]any{"sha256": hashes, "contract": contractVersion, "taxonomy": taxonomyVersion, "model": model, "input_schema_sha256": inputSchemaSHA256, "output_schema_sha256": outputSchemaSHA256}); err != nil {
		return Document{}, err
	}
	if !equalHashes(hashes, sample.ImageSHA256) {
		return Document{}, errors.New("frozen_image_hash_mismatch")
	}
	first, err := api.call(dir, "discovery", discovery(images, sample.ReferenceDate))
	if err != nil {
		return Document{}, err
	}
	// Validate header fields first; item quality never changes the header status.
	preliminary, preErr := convert(first, nil)
	if preErr == nil {
		return preliminary, nil
	}
	if !errors.Is(preErr, errRowsPassMissing) {
		return preliminary, preErr
	}
	rows, err := discoverRows(first)
	if err != nil {
		return Document{}, err
	}
	second, err := api.call(dir, "rows", rowRequest(images, sample.ReferenceDate, rows))
	if err != nil {
		preliminary.ItemStatus = "provider_error"
		preliminary.ItemError = safeError(err)
		return preliminary, nil
	}
	return convert(first, &second)
}

func experiment(manifest []byte) (Experiment, error) {
	provenance, provenanceErr := currentProvenance()
	renderer, err := exec.Command("pdftoppm", "-v").CombinedOutput()
	rendererVersion := "unavailable"
	if err == nil {
		rendererVersion = strings.SplitN(string(renderer), "\n", 2)[0]
	}
	sum := sha256.Sum256(manifest)
	commit := provenance.BinaryRevision
	if provenance.Mode == "verified_go_run_checkout" {
		commit = provenance.CheckoutRevision
	}
	if commit == "" {
		commit = "unavailable"
	}
	return Experiment{StartedAt: time.Now().UTC().Format(time.RFC3339Nano), Commit: commit, Dirty: provenance.CheckoutDirty || provenance.BinaryModified == "true", GoVersion: runtime.Version(), Renderer: rendererVersion, TokenKey: tokenKey, AccountKey: accountKey, ManifestSHA256: hex.EncodeToString(sum[:]), InputSchemaSHA256: inputSchemaSHA256, OutputSchemaSHA256: outputSchemaSHA256, Contract: contractVersion, Taxonomy: taxonomyVersion, Model: model, Executable: provenance}, provenanceErr
}
