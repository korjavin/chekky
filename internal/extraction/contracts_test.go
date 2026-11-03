package extraction

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/png"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/extraction/haiku"
)

func TestOriginalReceiptInput(t *testing.T) {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 8, 8)))
	data := b.Bytes()
	sum := sha256.Sum256(data)
	h := hex.EncodeToString(sum[:])
	size := int64(len(data))
	s := contracts.Source{ID: 1, Status: "stored", SHA256: &h, ByteSize: &size, ReceivedAt: time.Date(2026, 7, 1, 22, 30, 0, 0, time.UTC)}
	in, e := OriginalReceiptInput(s, data)
	if e != nil || in.ReferenceDate != "2026-07-02" || in.Images[0].MediaType != "image/png" || !bytes.Equal(data, in.Images[0].Bytes) || in.PreprocessorVersion != OriginalPreprocessorVersion {
		t.Fatal("original binding/date lost")
	}
	data[0] ^= 1
	if _, e = OriginalReceiptInput(s, data); e == nil {
		t.Fatal("changed original accepted")
	}
	data[0] ^= 1 // Restore matching bytes so this case isolates the status guard.
	s.Status = "pending"
	if _, e = OriginalReceiptInput(s, data); e == nil || e.Error() != "stored_original_required" {
		t.Fatalf("pending original must require stored status: %v", e)
	}
}

func TestTentativeCategoryCountsAndTies(t *testing.T) {
	r := haiku.ReceiptResult{Result: haiku.Result{Status: "useful", Rows: []haiku.Row{{Category: "groceries"}, {Category: "groceries"}, {Category: "other"}, {Category: "health"}}, Quality: "machine_prediction_unverified"}, StructuralValid: true}
	s := SummarizeReceipt(r)
	if s.AcceptedItems != 4 || s.TentativeCategory == nil || *s.TentativeCategory != "groceries" || !s.Useful || s.Headers.Currency != nil {
		t.Fatal("wrong compact outcome")
	}
	r.Rows = append(r.Rows, haiku.Row{Category: "health"})
	if SummarizeReceipt(r).TentativeCategory != nil {
		t.Fatal("invented dominant category in tie")
	}
	r.Rows = []haiku.Row{{Category: "other"}}
	if SummarizeReceipt(r).TentativeCategory != nil {
		t.Fatal("other counted as known category")
	}
}
