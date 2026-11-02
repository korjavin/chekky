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
	"strings"
	"time"
)

type Sample struct {
	ID       string    `json:"id"`
	Images   []string  `json:"images"`
	Expected *Document `json:"expected,omitempty"`
}
type Manifest struct {
	Approved  bool     `json:"approved_for_workers_ai"`
	Synthetic bool     `json:"synthetic"`
	Samples   []Sample `json:"samples"`
}
type Summary struct {
	Contract            string `json:"contract"`
	Synthetic           bool   `json:"synthetic"`
	Samples             int    `json:"samples"`
	Completed           int    `json:"completed"`
	Failed              int    `json:"failed"`
	Labeled             int    `json:"labeled"`
	ExactDocuments      int    `json:"exact_documents"`
	ReceiptDenominator  int    `json:"receipt_denominator"`
	CorrectDateAndTotal int    `json:"correct_date_and_total"`
}
type API struct {
	client         *http.Client
	token, account string
}

func main() {
	generate := flag.String("generate", "", "create synthetic PDF/PNG corpus and manifest in a new directory (requires pdftoppm)")
	manifest := flag.String("manifest", "", "approved local manifest; image paths relative to manifest")
	output := flag.String("private-output", "", "new private directory outside every git checkout; never stdout raw responses")
	tokenKey := flag.String("token-key", "secrets/chekky/cf-ai-token", "existing stash token key; value read only into memory")
	accountKey := flag.String("account-key", "secrets/chekky/cf-account-id", "stash account ID key; empty: require exactly one accessible account")
	flag.Parse()
	if *generate != "" {
		if err := generateFixtures(*generate); err != nil {
			fmt.Fprintln(os.Stderr, "synthetic generation failed (requires new output directory and pdftoppm)")
			os.Exit(1)
		}
		fmt.Println("synthetic corpus generated")
		return
	}
	if *manifest == "" || *output == "" {
		flag.Usage()
		os.Exit(2)
	}
	summary, err := run(*manifest, *output, *tokenKey, *accountKey)
	if err != nil {
		fmt.Fprintln(os.Stderr, "probe prerequisite or contract failure; inspect private evidence if created")
		os.Exit(1)
	}
	_ = json.NewEncoder(os.Stdout).Encode(summary)
	if summary.Failed > 0 || summary.ExactDocuments < summary.Labeled {
		os.Exit(1)
	}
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
func newAPI(tokenKey, accountKey string) (*API, error) {
	token, err := stash(tokenKey)
	if err != nil {
		return nil, err
	}
	a := &API{token: token, client: &http.Client{Timeout: 120 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect refused") }}}
	if accountKey != "" {
		a.account, err = stash(accountKey)
		if err != nil {
			return nil, err
		}
	} else {
		b, status, err := a.http("GET", "https://api.cloudflare.com/client/v4/accounts?per_page=50", nil)
		if err != nil || status != 200 {
			return nil, errors.New("account lookup unavailable")
		}
		var accounts struct {
			Success bool `json:"success"`
			Result  []struct {
				ID string `json:"id"`
			} `json:"result"`
		}
		if json.Unmarshal(b, &accounts) != nil || !accounts.Success || len(accounts.Result) != 1 {
			return nil, errors.New("explicit account stash key required")
		}
		a.account = accounts.Result[0].ID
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
func (a *API) call(dir, pass string, request Request) (Result, error) {
	var result Result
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
func run(manifestPath, output, tokenKey, accountKey string) (Summary, error) {
	summary := Summary{Contract: contractVersion}
	b, err := os.ReadFile(manifestPath)
	if err != nil {
		return summary, err
	}
	var manifest Manifest
	if json.Unmarshal(b, &manifest) != nil || !manifest.Approved || len(manifest.Samples) == 0 {
		return summary, errors.New("approved manifest required")
	}
	seen := map[string]bool{}
	for _, sample := range manifest.Samples {
		if !regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`).MatchString(sample.ID) || seen[sample.ID] {
			return summary, errors.New("invalid or repeated sample ID")
		}
		seen[sample.ID] = true
	}
	if err = privateDir(output); err != nil {
		return summary, err
	}
	api, err := newAPI(tokenKey, accountKey)
	if err != nil {
		return summary, err
	}
	summary.Synthetic = manifest.Synthetic
	summary.Samples = len(manifest.Samples)
	for i, sample := range manifest.Samples {
		dir := filepath.Join(output, fmt.Sprintf("sample-%03d", i+1))
		if err = os.Mkdir(dir, 0700); err != nil {
			return summary, err
		}
		if sample.Expected != nil {
			summary.Labeled++
			if sample.Expected.Classification == "receipt" {
				summary.ReceiptDenominator++
			}
		}
		document, probeErr := probeSample(api, filepath.Dir(manifestPath), dir, sample)
		if probeErr != nil {
			summary.Failed++
			if err = writeJSON(dir, "failure.json", map[string]string{"error": probeErr.Error()}); err != nil {
				return summary, err
			}
			continue
		}
		summary.Completed++
		if err = writeJSON(dir, "document.json", document); err != nil {
			return summary, err
		}
		if sample.Expected != nil {
			exact, both := compare(*sample.Expected, document)
			if exact {
				summary.ExactDocuments++
			}
			if both {
				summary.CorrectDateAndTotal++
			}
			if err = writeJSON(dir, "evaluation.json", map[string]bool{"exact_document": exact, "correct_date_and_total": both}); err != nil {
				return summary, err
			}
		}
	}
	if err = writeJSON(output, "summary.json", summary); err != nil {
		return summary, err
	}
	return summary, nil
}
func probeSample(api *API, base, dir string, sample Sample) (Document, error) {
	images, hashes, err := loadImages(base, sample.Images)
	if err != nil {
		return Document{}, err
	}
	if err = writeJSON(dir, "provenance.json", map[string]any{"sha256": hashes, "contract": contractVersion, "taxonomy": taxonomyVersion, "model": model, "input_schema_sha256": inputSchemaSHA256, "output_schema_sha256": outputSchemaSHA256}); err != nil {
		return Document{}, err
	}
	first, err := api.call(dir, "discovery", discovery(images))
	if err != nil {
		return Document{}, err
	}
	// Convert once to enforce classification and boundary gates before any second pass.
	preliminary, preErr := convert(first, nil)
	if preErr == nil {
		return preliminary, nil
	}
	if !errors.Is(preErr, errRowsPassMissing) {
		return Document{}, preErr
	}
	rows, err := discoverRows(first)
	if err != nil {
		return Document{}, err
	}
	second, err := api.call(dir, "rows", rowRequest(images, rows))
	if err != nil {
		return Document{}, err
	}
	return convert(first, &second)
}
