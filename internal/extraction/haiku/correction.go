package haiku

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata"
	"unicode/utf8"

	"github.com/korjavin/chekky/internal/corrections"
)

const (
	CorrectionPromptVersion = "haiku-correction-v1"
	CorrectionSchemaVersion = "haiku-correction-v1"
	CorrectionVersion       = "haiku-correction-v1.categories-v1"
)

// CorrectionInput is private, already authorized and resolved to ONE source.
// MessageTime is the original correction message's Telegram timestamp, not the
// receipt time or worker clock. Snapshot contains current effective overrides.
type CorrectionInput struct {
	Snapshot    corrections.Snapshot
	Text        string
	MessageTime time.Time
}

// CorrectionEvidence is neutral private response evidence for the caller to
// map to storage.InterpretationEvidence. It is never an extraction result.
type CorrectionEvidence struct {
	Version string
	Raw     []byte
}

// CorrectionDecision is a detached copy returned only by Checked. Kind is apply,
// clarify, no_correction, or error. Only apply has Patch; only clarify has Question.
// Pass this ORIGINAL Revision with Patch to Store.ApplyCorrection. On conflict,
// reread and reinterpret; never attach a fresh token to this patch.
type CorrectionDecision struct {
	Kind           string
	Question       string
	Patch          *corrections.Patch
	Revision       corrections.Revision
	SnapshotSHA256 string
	ReferenceDate  string
	Evidence       CorrectionEvidence
	Failure        *Failure
}

// CorrectionResult is an opaque in-process capability. Its private immutable
// state binds the entire trusted revision and effective snapshot/item IDs.
// Zero/manufactured/deserialized results cannot yield an applicable patch.
// Persist Evidence/Decision, not this capability; replay requires interpretation.
type CorrectionResult struct{ state *correctionState }
type correctionState struct {
	decision CorrectionDecision
	snapshot correctionSnapshot
}

func (CorrectionResult) String() string   { return "haiku: private correction result" }
func (CorrectionResult) GoString() string { return "haiku: private correction result" }

// Decoding invalidates even an existing capability; persisted JSON cannot be
// promoted back into trusted provider output.
func (r *CorrectionResult) UnmarshalJSON([]byte) error {
	r.state = nil
	return &Failure{Code: "correction_result_unvalidated"}
}

// Checked returns a fresh deep copy, so editing one access cannot change the
// sealed result or a later access. Failures remain operator-only decisions.
func (r CorrectionResult) Checked() (CorrectionDecision, error) {
	if r.state == nil {
		return CorrectionDecision{}, &Failure{Code: "correction_result_unvalidated"}
	}
	d := r.state.decision
	if d.Kind == "apply" && (d.Patch == nil || validateCorrectionPatch(*d.Patch, r.state.snapshot.Items) != nil) {
		return CorrectionDecision{}, &Failure{Code: "correction_result_unvalidated"}
	}
	return cloneDecision(d), nil
}

func cloneDecision(d CorrectionDecision) CorrectionDecision {
	b, _ := json.Marshal(d)
	var out CorrectionDecision
	_ = json.Unmarshal(b, &out)
	return out
}

// correctionSnapshot is the only receipt data sent to the model. No revision,
// author/chat/source IDs, private provenance, projections or original bytes.
type correctionSnapshot struct {
	Merchant *string            `json:"merchant"`
	Date     *string            `json:"date"`
	Total    *string            `json:"total"`
	Currency *string            `json:"currency"`
	Category *string            `json:"category"`
	Items    []corrections.Item `json:"items"`
}

var correctionItemID = regexp.MustCompile(`^[mu]:[1-9][0-9]*:[1-9][0-9]*$`)

func correctionBaseline(s corrections.Snapshot) (correctionSnapshot, error) {
	r := s.Revision
	if r.SourceID <= 0 || r.Overlay < 0 || r.MachineAttemptID <= 0 || !hashPattern.MatchString(r.MachineResultSHA256) || len(s.Items) > corrections.MaxItems {
		return correctionSnapshot{}, corrections.ErrInvalid
	}
	f := func(v *string) corrections.Field { return corrections.Field{Present: true, Value: v} }
	p := corrections.Patch{Merchant: f(s.Merchant), Date: f(s.Date), Total: f(s.Total), Currency: f(s.Currency), Category: f(s.Category)}
	seen := map[string]bool{}
	for _, i := range s.Items {
		if len(i.ID) > 64 || !correctionItemID.MatchString(i.ID) || seen[i.ID] || i.Name == nil {
			return correctionSnapshot{}, corrections.ErrInvalid
		}
		seen[i.ID] = true
		p.Items = append(p.Items, corrections.ItemOperation{Kind: "change", ID: i.ID, Patch: corrections.ItemPatch{Name: f(i.Name), Quantity: f(i.Quantity), UnitPrice: f(i.UnitPrice), LineTotal: f(i.LineTotal), Category: f(i.Category)}})
	}
	if err := p.Validate(); err != nil {
		return correctionSnapshot{}, err
	}
	snapshot := correctionSnapshot{s.Merchant, s.Date, s.Total, s.Currency, s.Category, s.Items}
	// Detach caller-owned pointers before any network call.
	b, _ := json.Marshal(snapshot)
	var detached correctionSnapshot
	_ = json.Unmarshal(b, &detached)
	return detached, nil
}

func validateCorrectionPatch(p corrections.Patch, items []corrections.Item) error {
	// These IDs exist solely for shared local membership/list-bound validation.
	// Storage alone assigns durable added IDs; none are returned in the patch.
	_, err := p.ResolveItems(items, func(n int) string { return fmt.Sprintf("validation-only:%d", n) })
	return err
}

// InterpretCorrection makes at most one Messages structured-output call and
// never retries. All errors are content-free *Failure, never user clarifications.
func (c *Client) InterpretCorrection(ctx context.Context, input CorrectionInput) (CorrectionResult, error) {
	d := CorrectionDecision{Kind: "error", Revision: input.Snapshot.Revision, Evidence: CorrectionEvidence{Version: CorrectionVersion}}
	snapshot, err := correctionBaseline(input.Snapshot)
	finish := func(f *Failure) (CorrectionResult, error) {
		d.Failure = f
		if f != nil {
			d.Kind, d.Question, d.Patch = "error", "", nil
		}
		result := CorrectionResult{state: &correctionState{decision: cloneDecision(d), snapshot: snapshot}}
		if f != nil {
			return result, f
		}
		return result, nil
	}
	if err != nil {
		return finish(&Failure{Code: "correction_input_snapshot"})
	}
	if !utf8.ValidString(input.Text) || strings.TrimSpace(input.Text) == "" || len(input.Text) > corrections.MaxTextBytes {
		return finish(&Failure{Code: "correction_input_text"})
	}
	if input.MessageTime.IsZero() || input.MessageTime.Unix() <= 0 || input.MessageTime.Year() > 9999 {
		return finish(&Failure{Code: "correction_input_time"})
	}
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		return finish(&Failure{Code: "correction_input_time"})
	}
	d.ReferenceDate = input.MessageTime.In(berlin).Format("2006-01-02")
	if len(d.ReferenceDate) != 10 {
		return finish(&Failure{Code: "correction_input_time"})
	}
	b, _ := json.Marshal(snapshot)
	d.SnapshotSHA256 = digest(b)
	data, _ := json.Marshal(struct {
		ReferenceDate string             `json:"reference_date"`
		Receipt       correctionSnapshot `json:"receipt"`
		HumanText     string             `json:"human_text"`
	}{d.ReferenceDate, snapshot, input.Text})
	body, _ := json.Marshal(map[string]any{"model": Model, "max_tokens": c.tokens, "stream": false, "system": correctionPrompt, "messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": string(data)}}}}, "output_config": map[string]any{"format": map[string]any{"type": "json_schema", "schema": json.RawMessage(correctionSchema())}}})
	response := c.sendMessages(ctx, body, corrections.MaxRawBytes)
	// Oversized responses are rejected in full, never clipped and then accepted.
	d.Evidence.Raw = response.raw
	if response.clipped || len(d.Evidence.Raw) > corrections.MaxRawBytes {
		d.Evidence.Raw = nil
		return finish(&Failure{Code: "response_limit"})
	}
	if response.failure != nil {
		return finish(response.failure)
	}
	text, failure := correctionResponseText(response.raw)
	if failure != nil {
		return finish(failure)
	}
	kind, question, patch, err := parseCorrection(text, snapshot.Items)
	if err != nil {
		return finish(&Failure{Code: "correction_contract"})
	}
	d.Kind, d.Question, d.Patch = kind, question, patch
	return finish(nil)
}
