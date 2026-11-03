// Explicitly invoked, one synthetic native-PDF + structured-output request.
// Credential exists only in process memory; private evidence is outside Git.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/extraction/haiku/testdata/pdffixture"
)

func hash(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "pdf-smoke: "+err.Error())
		os.Exit(1)
	}
}
func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), 110*time.Second)
	defer cancel()
	// A new private directory directly under /tmp, never a checkout.
	dir, err := os.MkdirTemp("/tmp", "ck-00h.5-pdf-evidence-")
	if err != nil {
		return fmt.Errorf("private_evidence_directory")
	}
	keyCtx, keyCancel := context.WithTimeout(ctx, 10*time.Second)
	defer keyCancel()
	key, err := exec.CommandContext(keyCtx, "kv", "get", "secrets/chekky/anthropic-api-key").Output()
	if err != nil {
		return fmt.Errorf("stash_credential_unavailable")
	}
	c, err := haiku.New(haiku.Options{APIKey: strings.TrimSpace(string(key))})
	if err != nil {
		return fmt.Errorf("credential_invalid")
	}
	pdf := pdffixture.Text()
	in := haiku.Input{SourceSHA256: hash(pdf), ReferenceDate: "2026-11-03", PreprocessorVersion: haiku.PDFOriginalInputVersion, Document: &haiku.Document{Bytes: pdf, MediaType: "application/pdf"}}
	r, callErr := c.ExtractReceipt(ctx, in) // Exactly ONE call, no fallback/retry.
	b, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("evidence_encode")
	}
	for name, content := range map[string][]byte{"result.json": b, "request.json": r.RawRequest, "response.json": r.RawResponse} {
		if err = os.WriteFile(filepath.Join(dir, name), content, 0600); err != nil {
			return fmt.Errorf("evidence_write")
		}
	}
	rejectedCodes := make([]string, 0, len(r.Rejected))
	for _, row := range r.Rejected {
		rejectedCodes = append(rejectedCodes, row.Code)
	}
	safe, _ := json.Marshal(map[string]any{"calls": 1, "requested_model": r.Provenance.RequestedModel, "returned_model": r.Provenance.ReturnedModel, "api_version": r.Provenance.APIVersion, "http_status": r.Provenance.HTTPStatus, "status": r.Status, "failure": r.Failure, "pdf_rejection": r.PDFRejection, "usage": r.Usage, "source_sha256": hash(pdf), "request_sha256": hash(r.RawRequest), "response_sha256": hash(r.RawResponse), "result_sha256": hash(b), "structural_valid": r.StructuralValid, "candidate_rows": r.CandidateRows, "accepted_items": len(r.Rows), "rejected_rows": len(r.Rejected), "rejected_codes": rejectedCodes, "reported_complete": r.ReportedComplete, "whole_original_included": r.Provenance.Document.WholeOriginalIncluded})
	fmt.Println(string(safe))
	if callErr != nil || !r.Useful() {
		return fmt.Errorf("live_contract_not_demonstrated")
	}
	return nil
}
