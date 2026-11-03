package extraction

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/extraction/haiku"
)

const PDFOriginalInputVersion = haiku.PDFOriginalInputVersion

// OriginalPDFReceiptInput verifies the immutable stored original. It does not
// parse/decompress the PDF: the provider validates format, encryption and pages.
// Runtime must select this constructor and the PDF job version explicitly.
func OriginalPDFReceiptInput(source contracts.Source, original []byte) (haiku.Input, error) {
	if source.ID < 1 || source.Status != "stored" || source.SHA256 == nil || source.ByteSize == nil || int64(len(original)) != *source.ByteSize || len(original) == 0 {
		return haiku.Input{}, errors.New("stored_original_required")
	}
	sum := sha256.Sum256(original)
	if hex.EncodeToString(sum[:]) != *source.SHA256 {
		return haiku.Input{}, errors.New("original_hash_mismatch")
	}
	reference, err := ReferenceDate(source.ReceivedAt)
	if err != nil {
		return haiku.Input{}, err
	}
	return haiku.Input{SourceSHA256: *source.SHA256, ReferenceDate: reference, PreprocessorVersion: PDFOriginalInputVersion,
		Document: &haiku.Document{Bytes: original, MediaType: "application/pdf"}}, nil
}
