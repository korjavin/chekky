package storage

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/korjavin/chekky/internal/corrections"
	"github.com/korjavin/chekky/internal/currency"
	"github.com/korjavin/chekky/internal/extraction/haiku"
)

// Exercise .2 against real .1 effective snapshots and apply fencing, with an
// offline Messages fake. No runtime routing/worker/provider/deployment is added.
func TestCorrectionInterpreterEffectiveSnapshotAndOriginalToken(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	source, _, machine := correctionBaseline(t, s, dir)
	before, _ := json.Marshal(machine)
	applyCorrection(t, s, source, 20, corrections.Patch{Merchant: corrections.Field{Present: true, Value: ptr("User merchant")}, Currency: corrections.Field{Present: true}, Category: corrections.Field{Present: true}})
	snapshot := effective(t, s, source.ID)
	claim := correctionClaim(t, s, source, 21)
	patch := corrections.Patch{Total: corrections.Field{Present: true, Value: ptr("23.40")}, Items: []corrections.ItemOperation{
		{Kind: "remove", ID: snapshot.Items[0].ID},
		{Kind: "change", ID: snapshot.Items[1].ID, Patch: corrections.ItemPatch{LineTotal: corrections.Field{Present: true, Value: ptr("4.00")}}},
		{Kind: "add", Patch: corrections.ItemPatch{Name: corrections.Field{Present: true, Value: ptr("Milk")}, LineTotal: corrections.Field{Present: true, Value: ptr("1.99")}}},
	}}
	payload, _ := json.Marshal(map[string]any{"kind": "apply", "question": "", "patch": patch})
	c, e := haiku.New(haiku.Options{APIKey: "synthetic-key", Transport: receiptTransport(func(req *http.Request) (*http.Response, error) {
		var request struct {
			Messages []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"messages"`
		}
		b, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(b, &request)
		var data struct {
			Receipt struct {
				Merchant, Currency, Category *string
				Items                        []corrections.Item
			} `json:"receipt"`
		}
		if json.Unmarshal([]byte(request.Messages[0].Content[0].Text), &data) != nil || data.Receipt.Merchant == nil || *data.Receipt.Merchant != "User merchant" || data.Receipt.Currency != nil || data.Receipt.Category != nil || !reflect.DeepEqual(data.Receipt.Items, snapshot.Items) {
			t.Fatal("effective overrides not supplied")
		}
		envelope, _ := json.Marshal(map[string]any{"id": "msg_synthetic_correction", "type": "message", "role": "assistant", "model": haiku.Model, "content": []any{map[string]any{"type": "text", "text": string(payload)}}, "stop_reason": "end_turn", "stop_sequence": nil, "stop_details": nil, "usage": map[string]any{"input_tokens": 100, "output_tokens": 80}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(envelope)))}, nil
	})})
	if e != nil {
		t.Fatal(e)
	}
	r, e := c.InterpretCorrection(ctx, haiku.CorrectionInput{Snapshot: snapshot, Text: "сумма 23,40, удали первую указанную позицию, измени вторую и добавь Milk за 1,99", MessageTime: source.ReceivedAt})
	if e != nil {
		t.Fatal(e)
	}
	d, e := r.Checked()
	if e != nil || d.Kind != "apply" || d.Revision != snapshot.Revision || d.Patch.Validate() != nil {
		t.Fatal("adapter contract", e)
	}
	if _, e = s.ApplyCorrection(ctx, claim, d.Revision, *d.Patch, InterpretationEvidence{Version: d.Evidence.Version, Raw: d.Evidence.Raw}, workNow); e != nil {
		t.Fatal(e)
	}
	got := effective(t, s, source.ID)
	if *got.Total != "23.40" || *got.Merchant != "User merchant" || got.Currency != nil || got.CurrencyProjection != (currency.Effective{Code: "EUR", Provenance: currency.Defaulted}) || !got.Provenance["currency"].Cleared || got.Category != nil || !got.Provenance["category"].Cleared || len(got.Items) != 2 || got.Items[0].ID != snapshot.Items[1].ID || *got.Items[0].LineTotal != "4.00" || !strings.HasPrefix(got.Items[1].ID, "u:") || got.Items[1].Quantity != nil || got.Items[1].UnitPrice != nil {
		t.Fatal("effective patch/default/ID contract")
	}
	// A detached decision cannot refresh the original sealed result. A later
	// event must reinterpret after a conflict, not substitute a new revision.
	next := correctionClaim(t, s, source, 22)
	d.Revision = got.Revision
	original, e := r.Checked()
	if e != nil || original.Revision != snapshot.Revision {
		t.Fatal("original token lost")
	}
	if _, e = s.ApplyCorrection(ctx, next, original.Revision, *original.Patch, InterpretationEvidence{Version: original.Evidence.Version, Raw: original.Evidence.Raw}, workNow); e != corrections.ErrConflict {
		t.Fatal("stale adapter patch accepted", e)
	}
	after, e := s.ReceiptResult(ctx, machine.Attempt.ID)
	if e != nil {
		t.Fatal(e)
	}
	afterJSON, _ := json.Marshal(after)
	if string(before) != string(afterJSON) {
		t.Fatal("original extraction evidence changed")
	}
}
