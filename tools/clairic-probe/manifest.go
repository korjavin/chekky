package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"
	_ "time/tzdata"
)

func referenceDate(receivedAt string) (string, error) {
	received, err := time.Parse(time.RFC3339, receivedAt)
	if err != nil {
		return "", errors.New("original_received_at_required_RFC3339")
	}
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		return "", errors.New("Berlin_timezone_unavailable")
	}
	return received.In(berlin).Format("2006-01-02"), nil
}
func fileHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, 20*1024*1024+1))
	if err != nil {
		return "", err
	}
	if n > 20*1024*1024 {
		return "", errors.New("source_exceeds_20_MiB_experiment_limit")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func seal(m Manifest) string {
	m.Seal = ""
	b, _ := json.Marshal(m)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func equalHashes(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
func validatePlan(m Manifest) error {
	if !regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`).MatchString(m.ExperimentID) {
		return errors.New("opaque_experiment_id_required")
	}
	seen := map[string]bool{}
	features := map[string]bool{}
	itemCases := map[string]bool{}
	positives := 0
	for _, s := range m.Samples {
		if !regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`).MatchString(s.ID) || seen[s.ID] {
			return errors.New("invalid_or_repeated_sample_id")
		}
		seen[s.ID] = true
		if s.Source == "" || len(s.Images) < 1 || len(s.Images) > 4 {
			return errors.New("one_source_and_1_to_4_images_required")
		}
		timestamp := s.ReceivedAt
		if timestamp == "" {
			timestamp = s.IntakeAt
		}
		if _, err := referenceDate(timestamp); err != nil {
			return err
		}
		if s.Expected == nil {
			return errors.New("human_labels_required_before_freeze")
		}
		for _, field := range s.UnresolvedFields {
			if !validUnresolvedField(field) {
				return errors.New("unknown_unresolved_field_name")
			}
		}
		switch s.SourceKind {
		case "camera_original", "telegram_photo", "image_document", "screenshot", "pdf":
		default:
			return errors.New("source_kind_provenance_required")
		}
		switch s.Role {
		case "legible":
			positives++
			features[s.SourceKind] = true
			if !m.Synthetic {
				if s.SourceKind != "camera_original" || len(s.Images) != 1 {
					return errors.New("owner_camera_profile_requires_one_original_image_per_document")
				}
				if s.Expected.Date != nil {
					if _, err := time.Parse("2006-01-02", *s.Expected.Date); err != nil {
						return errors.New("invalid_labeled_date")
					}
				}
				if s.Expected.Total != nil && !decimalPattern.MatchString(*s.Expected.Total) {
					return errors.New("invalid_labeled_total")
				}
				if s.Expected.Currency != nil {
					switch *s.Expected.Currency {
					case "EUR", "TRY", "USD", "GEL":
					default:
						return errors.New("unsupported_labeled_currency")
					}
				}
				for field, value := range map[string]*string{"date": s.Expected.Date, "total": s.Expected.Total, "currency": s.Expected.Currency} {
					if value == nil && !unresolved(s, field) {
						return errors.New("missing_reference_must_be_marked_unresolved")
					}
				}
			}
		case "unreadable_control":
		case "nonreceipt_control":
		default:
			return errors.New("predeclared_role_required")
		}
		for _, f := range s.Features {
			features[f] = true
		}
		if len(s.ItemCases) > 0 {
			if s.Role != "legible" || len(s.Expected.Items) == 0 {
				return errors.New("item_case_requires_legible_row_labels")
			}
			for _, c := range s.ItemCases {
				switch c {
				case "repeat_names", "fractional_quantity", "discount_deposit":
					itemCases[c] = true
				default:
					return errors.New("unknown_item_case")
				}
			}
			for i, row := range s.Expected.Items {
				if row.Row != i+1 || row.DiscoveryText == "" || row.Name == nil || row.Amount == nil {
					return errors.New("item_case_requires_ordered_spans_names_amounts")
				}
				validCategory := false
				for _, name := range categories {
					if row.Category == name {
						validCategory = true
					}
				}
				if !validCategory {
					return errors.New("invalid_labeled_category")
				}
			}
		}
	}
	if len(m.Samples) == 0 {
		return errors.New("empty_corpus")
	}
	if m.Synthetic {
		return nil
	}
	if positives != 10 || len(m.Samples) != 10 {
		return errors.New("owner_camera_profile_requires_exactly_10_documents")
	}
	if m.LabelStatus != "provisional_machine_reference" || m.AnnotationModel == "" || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(m.AnnotationInstructionsSHA256) || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(m.AnnotationRawSHA256) {
		return errors.New("provisional_annotation_provenance_required")
	}
	return nil
}
func freezeManifest(path, output string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var m Manifest
	if json.Unmarshal(b, &m) != nil {
		return errors.New("malformed_manifest")
	}
	if len(m.Samples) == 0 {
		m, err = importPMManifest(b)
		if err != nil {
			return err
		}
	}
	if m.FrozenAt != "" || m.Seal != "" {
		return errors.New("already_frozen_use_new_experiment_for_changes")
	}
	if err = validatePlan(m); err != nil {
		return err
	}
	seenSources := map[string]bool{}
	for i := range m.Samples {
		s := &m.Samples[i]
		if !filepath.IsAbs(s.Source) {
			s.Source = filepath.Join(filepath.Dir(path), s.Source)
		}
		s.Source, err = filepath.Abs(s.Source)
		if err != nil {
			return err
		}
		declaredHash := s.SourceSHA256
		if s.SourceSHA256, err = fileHash(s.Source); err != nil {
			return err
		}
		if declaredHash != "" && declaredHash != s.SourceSHA256 {
			return errors.New("declared_source_hash_mismatch")
		}
		if seenSources[s.SourceSHA256] {
			return errors.New("duplicate_source_in_frozen_corpus")
		}
		seenSources[s.SourceSHA256] = true
		for j, p := range s.Images {
			if !filepath.IsAbs(p) {
				p = filepath.Join(filepath.Dir(path), p)
			}
			s.Images[j], err = filepath.Abs(p)
			if err != nil {
				return err
			}
		}
		if _, s.ImageSHA256, err = loadImages("", s.Images); err != nil {
			return err
		}
		if s.SourceKind == "camera_original" && s.SourceSHA256 != s.ImageSHA256[0] {
			return errors.New("camera_profile_requires_original_bytes_as_is")
		}
		timestamp := s.ReceivedAt
		if timestamp == "" {
			timestamp = s.IntakeAt
		}
		if s.ReferenceDate, err = referenceDate(timestamp); err != nil {
			return err
		}
		if s.ReferenceArtifact != "" {
			if !filepath.IsAbs(s.ReferenceArtifact) {
				s.ReferenceArtifact = filepath.Join(filepath.Dir(path), s.ReferenceArtifact)
			}
			s.ReferenceArtifact, err = filepath.Abs(s.ReferenceArtifact)
			if err != nil {
				return err
			}
			h, hashErr := fileHash(s.ReferenceArtifact)
			if hashErr != nil {
				return hashErr
			}
			if h != s.ReferenceSHA256 {
				return errors.New("reference_artifact_hash_mismatch")
			}
		}
	}
	m.FrozenAt = time.Now().UTC().Format(time.RFC3339Nano)
	m.Seal = seal(m)
	if err = privateDir(output); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(output, "original-reference-manifest.json"), b, 0600); err != nil {
		return err
	}
	return writeJSON(output, "frozen-manifest.json", m)
}

func unresolved(s Sample, field string) bool {
	for _, name := range s.UnresolvedFields {
		if name == "doc_date" {
			name = "date"
		}
		if name == field {
			return true
		}
	}
	return false
}

func validUnresolvedField(field string) bool {
	switch field {
	case "merchant", "date", "doc_date", "total", "currency", "is_receipt", "items":
		return true
	}
	return regexp.MustCompile(`^items\[[0-9]+\]\.(name|qty|quantity|unit|unit_price|line_total|amount|category|category_id)$`).MatchString(field)
}
func validateFrozen(m Manifest) error {
	if err := validatePlan(m); err != nil {
		return err
	}
	if _, err := time.Parse(time.RFC3339Nano, m.FrozenAt); err != nil || m.Seal != seal(m) {
		return errors.New("valid_frozen_manifest_required")
	}
	// Validate every byte hash before the first provider call, not lazily after some inference.
	for _, s := range m.Samples {
		if !filepath.IsAbs(s.Source) {
			return errors.New("frozen_source_must_be_absolute")
		}
		h, err := fileHash(s.Source)
		if err != nil {
			return err
		}
		if h != s.SourceSHA256 {
			return errors.New("frozen_source_hash_mismatch")
		}
		for _, p := range s.Images {
			if !filepath.IsAbs(p) {
				return errors.New("frozen_images_must_be_absolute")
			}
		}
		_, hashes, err := loadImages("", s.Images)
		if err != nil {
			return err
		}
		if !equalHashes(hashes, s.ImageSHA256) {
			return errors.New("frozen_image_hash_mismatch")
		}
		if s.SourceKind == "camera_original" && s.SourceSHA256 != hashes[0] {
			return errors.New("camera_profile_requires_original_bytes_as_is")
		}
		if _, err = time.Parse("2006-01-02", s.ReferenceDate); err != nil {
			return errors.New("frozen_reference_date_required")
		}
		if s.ReferenceArtifact != "" {
			h, hashErr := fileHash(s.ReferenceArtifact)
			if hashErr != nil {
				return hashErr
			}
			if h != s.ReferenceSHA256 {
				return errors.New("reference_artifact_hash_mismatch")
			}
		}
	}
	return nil
}

// Accept PM's frozen label-export vocabulary without rewriting its source file.
// The conversion is structural only; it does not inspect images or relabel anything.
func importPMManifest(b []byte) (Manifest, error) {
	var pm struct {
		FrozenAt   string `json:"frozen_at"`
		Annotation struct {
			Model           string `json:"model"`
			InstructionsSHA string `json:"instructions_script_sha256"`
			LabelsSHA       string `json:"labels_json_sha256"`
		} `json:"annotation"`
		Documents []struct {
			ID           string   `json:"id"`
			Source       string   `json:"source"`
			SourceSHA    string   `json:"source_sha256"`
			Kind         string   `json:"source_kind"`
			Role         string   `json:"role"`
			IntakeAt     string   `json:"corpus_intake_at"`
			Images       []string `json:"images"`
			Features     []string `json:"edge_cases"`
			Unresolved   []string `json:"unresolved_fields"`
			RawReference string   `json:"raw_reference"`
			RawSHA       string   `json:"raw_reference_sha256"`
			Expected     struct {
				Merchant *string `json:"merchant"`
				Date     *string `json:"doc_date"`
				Total    *string `json:"total"`
				Currency *string `json:"currency"`
				Items    []struct {
					Name     *string `json:"name"`
					Quantity *string `json:"qty"`
					Amount   *string `json:"line_total"`
				} `json:"items"`
			} `json:"expected"`
		} `json:"documents"`
	}
	if json.Unmarshal(b, &pm) != nil || len(pm.Documents) == 0 {
		return Manifest{}, errors.New("malformed_PM_reference_manifest")
	}
	if _, err := time.Parse(time.RFC3339, pm.FrozenAt); err != nil {
		return Manifest{}, errors.New("PM_references_must_be_frozen_before_import")
	}
	h := sha256.Sum256(b)
	digest := hex.EncodeToString(h[:])
	m := Manifest{ExperimentID: "camera-" + digest[:16], LabelStatus: "provisional_machine_reference", AnnotationModel: pm.Annotation.Model, AnnotationInstructionsSHA256: pm.Annotation.InstructionsSHA, AnnotationRawSHA256: pm.Annotation.LabelsSHA, SourceManifestSHA256: digest, LabelFrozenAt: pm.FrozenAt}
	for _, doc := range pm.Documents {
		d := &Document{Merchant: doc.Expected.Merchant, Date: doc.Expected.Date, Total: doc.Expected.Total, Currency: doc.Expected.Currency}
		for i, row := range doc.Expected.Items {
			d.Items = append(d.Items, Item{Row: i + 1, Name: row.Name, Quantity: row.Quantity, Amount: row.Amount})
		}
		s := Sample{ID: doc.ID, Source: doc.Source, SourceKind: doc.Kind, Role: doc.Role, IntakeAt: doc.IntakeAt, Images: doc.Images, Expected: d, Features: doc.Features, UnresolvedFields: doc.Unresolved, SourceSHA256: doc.SourceSHA, ReferenceArtifact: doc.RawReference, ReferenceSHA256: doc.RawSHA}
		m.Samples = append(m.Samples, s)
	}
	return m, nil
}
