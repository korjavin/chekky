package extraction

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/extraction/haiku/testdata/pdffixture"
)

func TestOriginalPDFReceiptInput(t *testing.T) {
	data := pdffixture.Text()
	sum := sha256.Sum256(data)
	h, size := hex.EncodeToString(sum[:]), int64(len(data))
	s := contracts.Source{ID: 1, Status: "stored", SHA256: &h, ByteSize: &size, ReceivedAt: time.Date(2026, 7, 1, 22, 30, 0, 0, time.UTC)}
	in, err := OriginalPDFReceiptInput(s, data)
	if err != nil || in.ReferenceDate != "2026-07-02" || in.Document == nil || !bytes.Equal(in.Document.Bytes, data) || in.Document.MediaType != "application/pdf" || in.PreprocessorVersion != PDFOriginalInputVersion || in.SourceSHA256 != h || len(in.Images) != 0 || in.Coverage != (haiku.Coverage{}) {
		t.Fatal("source contract lost", err)
	}
	for _, change := range []func(*contracts.Source){
		func(s *contracts.Source) { s.Status = "pending" },
		func(s *contracts.Source) { s.SHA256 = nil },
		func(s *contracts.Source) { s.ByteSize = nil },
		func(s *contracts.Source) { n := size + 1; s.ByteSize = &n },
		func(s *contracts.Source) { s.ID = 0 },
		func(s *contracts.Source) { s.ReceivedAt = time.Time{} },
	} {
		bad := s
		change(&bad)
		if _, err := OriginalPDFReceiptInput(bad, data); err == nil {
			t.Fatal("unverified source accepted")
		}
	}
	changed := append([]byte(nil), data...)
	changed[10] ^= 1
	if _, err := OriginalPDFReceiptInput(s, changed); err == nil || err.Error() != "original_hash_mismatch" {
		t.Fatal("changed bytes accepted")
	}
	// Corrupt originals are still submitted whole for provider validation; no
	// local parser, sniff-based invalid-file diagnosis or invented page count.
	data = []byte("not a PDF")
	sum = sha256.Sum256(data)
	h = hex.EncodeToString(sum[:])
	size = int64(len(data))
	if _, err := OriginalPDFReceiptInput(s, data); err != nil {
		t.Fatal("constructor pretends to validate PDF format")
	}
}
