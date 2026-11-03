package haiku

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"
)

// Captured by running this probe on fresh origin/main 03625f1 before the PDF
// changes, with only timestamps normalized. The requests, prompt/schema bytes,
// raw responses and historical result JSON must remain byte-identical.
func TestPhotoCompatibilityGolden(t *testing.T) {
	for _, tc := range []struct {
		receipt                   bool
		request, response, result string
	}{
		{false, "366ab9a6ba44d1afc4d6a07c6d815d1cdb3279a7c5a4e929095d95793fbca07b", "8c8db720933cdc3ee56938e469250858eb4afa29106c881d73ca4a042dafd25d", "c3a796d2aa4f0b9f3b9355060793d9443a4434987f4a40c9584e911b27c7815a"},
		{true, "5c4a1eef6347a67195af5e450e07e3c93638e3d50c86a12578008060881a9f5f", "b7b5fdda04a0f57b4b2c4b9a832cfdbf4453d52d5ad1e4eeeae685e0cc21d7fa", "820614328b3e767b24c35eb6d4b5facf4da95514f74728cf400b9d1a22d6490f"},
	} {
		in := testInput()
		// Freeze the original synthetic PNG too: png.Encode's compression bytes
		// changed in Go 1.27.3. Generating it at runtime changes the request and
		// image provenance even though the decoded pixels are identical.
		var err error
		in.Images[0].Bytes, err = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAgAAAAICAYAAADED76LAAAAE0lEQVR4nGJiIABGiAJAAAAA//8KUAARDGBPuAAAAABJRU5ErkJggg==")
		if err != nil {
			t.Fatal(err)
		}
		in.PreprocessorVersion = OriginalPreprocessorVersion
		payload := `{"complete":true,"rows":[` + syntheticRow + `]}`
		if tc.receipt {
			payload = receiptPayload(fullHeaders, syntheticRow, true)
		}
		c := clientFor(t, response(payload, "end_turn"), 200)
		var result any
		var base *Result
		if tc.receipt {
			r, err := c.ExtractReceipt(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			base, result = &r.Result, &r
		} else {
			r, err := c.Extract(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			base, result = &r, &r
		}
		base.Provenance.StartedAt = time.Unix(1, 0).UTC()
		base.Provenance.FinishedAt = time.Unix(2, 0).UTC()
		b, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		for _, check := range []struct{ name, got, want string }{
			{"request", digest(base.RawRequest), tc.request},
			{"response", digest(base.RawResponse), tc.response},
			{"result", digest(b), tc.result},
		} {
			if check.got != check.want {
				t.Errorf("receipt=%t historical photo %s digest: got %s, want %s", tc.receipt, check.name, check.got, check.want)
			}
		}
		// A prior persisted receipt has no write seal; reading and re-encoding it
		// still preserves its original JSON hash, including omitted new fields.
		if tc.receipt {
			var old ReceiptResult
			if json.Unmarshal(b, &old) != nil {
				t.Fatal("old JSON unreadable")
			}
			again, _ := json.Marshal(old)
			if digest(again) != tc.result || old.ValidateWrite() == nil || old.PDFRejection != nil || old.Provenance.Document != nil {
				t.Fatal("old photo serialization/seal contract changed")
			}
		}
	}
}
