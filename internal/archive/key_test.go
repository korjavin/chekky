package archive

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/korjavin/chekky/internal/contracts"
)

func TestKeyMatchesArchiveWithAndWithoutPrefix(t *testing.T) {
	for _, prefix := range []string{"", "originals/v1"} {
		t.Run(prefix, func(t *testing.T) {
			cfg := testConfig()
			cfg.Prefix = prefix
			fake := &fakeR2{objects: make(map[string][]byte)}
			// Reuse the adapter's existing fake SDK transport to preserve its
			// conditional PUT + streamed GET verification assertions.
			r := testR2(t, cfg, fake)
			data := []byte("synthetic key bridge")
			s := captured(data)
			key, err := r.Key(s)
			if err != nil {
				t.Fatal(err)
			}
			want := "sha256/" + (*s.SHA256)[:2] + "/" + *s.SHA256
			if prefix != "" {
				want = prefix + "/" + want
			}
			if key != want || len(fake.calls()) != 0 {
				t.Fatal("key format changed or helper made network call")
			}
			v, err := r.Archive(context.Background(), s, bytes.NewReader(data))
			if err != nil || v.State != Verified || v.Key != key {
				t.Fatalf("helper/archive mismatch: %v", err)
			}
		})
	}
}

func TestKeyRejectsInvalidStoredSource(t *testing.T) {
	r := &R2{prefix: "namespace"}
	for _, mutate := range []func(*contracts.Source){
		func(s *contracts.Source) { s.ID = 0 }, func(s *contracts.Source) { s.Status = "pending" },
		func(s *contracts.Source) { s.SHA256 = nil }, func(s *contracts.Source) { v := "bad"; s.SHA256 = &v },
		func(s *contracts.Source) { s.ByteSize = nil }, func(s *contracts.Source) { v := MaxOriginalSize + 1; s.ByteSize = &v },
		func(s *contracts.Source) { v := int64(0); s.ByteSize = &v }, func(s *contracts.Source) { s.BlobPath = nil },
		func(s *contracts.Source) { v := "originals/wrong"; s.BlobPath = &v },
	} {
		s := captured([]byte("synthetic"))
		mutate(&s)
		key, err := r.Key(s)
		var typed *Error
		if key != "" || !errors.As(err, &typed) || typed.Kind != InvalidSource {
			t.Fatal("invalid source accepted")
		}
	}
}
