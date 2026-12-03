package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/currency"
	"github.com/korjavin/chekky/internal/extraction"
	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/notifications"
	"github.com/korjavin/chekky/internal/spend"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

func TestPDFProviderFailuresRemainOperatorOnly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		stop   string
		retry  bool
		reason storage.Reason
	}{
		{"unavailable", 503, "", true, storage.ReasonUnavailable},
		{"rate", 429, "", true, storage.ReasonRateLimited},
		{"auth", 401, "", false, storage.ReasonAuth},
		{"config", 404, "", false, storage.ReasonConfig},
		{"unknown400", 400, "", false, storage.ReasonConfig},
		{"unknown413", 413, "", false, storage.ReasonProviderFailure},
		{"refusal", 200, "refusal", false, storage.ReasonProviderFailure},
		{"truncation", 200, "max_tokens", true, storage.ReasonProviderFailure},
		{"network", 0, "", true, storage.ReasonUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			s := savedPDF(h, 1, "")
			must(t, h.r.Reconcile(ctx))
			h.provider = func(*http.Request) (*http.Response, error) {
				if tc.status == 0 {
					return nil, errors.New("synthetic network failure")
				}
				if tc.status != 200 {
					return response(tc.status, []byte(`{"error":{"type":"invalid_request_error","message":"PDF encrypted invalid too many pages context limit"}}`)), nil
				}
				return response(200, bytes.Replace(h.fixture, []byte(`"stop_reason":"end_turn"`), []byte(`"stop_reason":"`+tc.stop+`"`), 1)), nil
			}
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			j := pdfJob(h, s)
			want := storage.JobParked
			if tc.retry {
				want = storage.JobRetry
			}
			if j.State != want || j.Reason != tc.reason {
				t.Fatalf("want %s/%s got %s/%s", want, tc.reason, j.State, j.Reason)
			}
			record, err := h.r.Store.JobReceiptResult(ctx, j.ID)
			must(t, err)
			if record == nil || record.Result.PDFRejection != nil || record.Result.Useful() || record.Result.Provenance.Document == nil || !record.Result.Provenance.Document.WholeOriginalIncluded {
				t.Fatal("operator failure became document guidance")
			}
			// Only an auth/config park gets the fixed, content-free notice.
			notices := 0
			if tc.reason == storage.ReasonAuth || tc.reason == storage.ReasonConfig {
				notices = 1
			}
			must(t, h.r.PlanOutput(ctx))
			if len(h.texts()) != notices || h.notices() != notices {
				t.Fatal("operator failure blamed PDF")
			}
			h.restart()
			h.advance(time.Hour)
			must(t, h.r.Reconcile(ctx))
			must(t, h.r.PlanOutput(ctx))
			if len(h.texts()) != notices || h.notices() != notices {
				t.Fatal("restart invented deferred guidance")
			}
			h.provider = nil
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			wantCalls := int64(1)
			if tc.retry {
				wantCalls = 2
			}
			if h.providerCalls.Load() != wantCalls {
				t.Fatal("retry/park budget changed")
			}
			if tc.retry && pdfJob(h, s).State != storage.JobDone {
				t.Fatal("ordinary retry did not finish native PDF")
			}
		})
	}
}

func TestPDFEmptyAndTypedLocalRejectionOutput(t *testing.T) {
	for _, localLimit := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty", true: "local_limit"}[localLimit], func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			var data []byte
			if localLimit {
				// Offline persisted-result boundary fixture. Normal intake and
				// runtime original() retain their stricter 20MB source bound.
				data = bytes.Repeat([]byte("x"), 20_000_001)
			} else {
				data = []byte("%PDF-1.7 synthetic empty")
			}
			s := h.capture(h.accept(1, "", data, "application/pdf"), data)
			h.data = data
			h.fixture = fixtureWithReceipt(t, h.fixture, `{"complete":true,"merchant":null,"date":null,"total":null,"currency":null,"rows":[]}`)
			must(t, h.r.Reconcile(ctx))
			if localLimit {
				c, err := h.r.Store.ClaimDue(ctx, h.r.now(), h.r.now().Add(claimLease), []storage.JobKind{storage.ExtractionJob})
				must(t, err)
				key, err := storage.ReceiptAttemptKey(*c)
				must(t, err)
				a, err := h.r.Store.BeginReceiptAttempt(ctx, s.ID, key)
				must(t, err)
				input, err := extraction.OriginalPDFReceiptInput(s, data)
				must(t, err)
				result, _ := h.r.Extractor.ExtractReceipt(ctx, input)
				if !policyFor(s).matches(s, c.Job, result) || !policyFor(s).terminal(result) {
					t.Fatal("typed local rejection not terminal")
				}
				_, err = h.r.Store.FinishReceiptAttempt(ctx, a.ID, result)
				must(t, err)
				must(t, h.r.Store.CompleteExtraction(ctx, *c, a.ID, h.r.now()))
			} else {
				must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			}
			job := pdfJob(h, s)
			record, err := h.r.Store.JobReceiptResult(ctx, job.ID)
			must(t, err)
			if record.Summary.EffectiveCurrency != nil || record.Summary.EffectiveSpend != nil || record.Result.Useful() {
				t.Fatal("derived fields invented usefulness")
			}
			must(t, h.r.PlanOutput(ctx))
			texts := h.texts()
			if len(texts) != 1 {
				t.Fatal("missing truthful PDF outcome")
			}
			var p intentPayload
			must(t, json.Unmarshal(texts[0].Intent.Payload, &p))
			want := "PDF сохранён, но прочитать данные чека не удалось. Пришлите фото чека."
			calls := int64(1)
			if localLimit {
				want = "PDF сохранён, но слишком большой для распознавания. Пришлите фото чека."
				calls = 0
			}
			if p.Action.Text != want || h.providerCalls.Load() != calls {
				t.Fatal("wrong PDF guidance/provider count")
			}
			w, err := h.r.Store.SourceWork(ctx, s.ID)
			must(t, err)
			ss, rs, _, _, err := h.r.snapshots(ctx, w, storage.InboxEntry{ChatType: "group"})
			must(t, err)
			for _, a := range notifications.Plan(ss, rs, nil) {
				if a.Emoji == notifications.ExtractedEmoji {
					t.Fatal("empty/rejected PDF claimed success")
				}
			}
		})
	}
}

func TestPDFSpendCurrencyAndNullableEvidence(t *testing.T) {
	for _, total := range []string{`"-33.8500"`, `"33.8500"`, `"-0.00"`, `"0.000000"`, `"-123456789012.000001"`, "null", `"+1.00"`, `"1e3"`, `"01"`} {
		for _, cc := range []string{"null", `"USD"`, `"€"`} {
			t.Run(total+"/"+cc, func(t *testing.T) {
				h := setup(t)
				ctx := context.Background()
				s := savedPDF(h, 1, "")
				h.fixture = fixtureWithReceipt(t, h.fixture, `{"complete":false,"merchant":null,"date":null,"total":`+total+`,"currency":`+cc+`,"rows":[{"ordinal":1,"image_index":null,"name":"Discount","quantity":"-1.00","unit_price":"2.000","line_total":"-2.000","category":"other"}]}`)
				must(t, h.r.Reconcile(ctx))
				must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
				job := pdfJob(h, s)
				record, err := h.r.Store.JobReceiptResult(ctx, job.ID)
				must(t, err)
				before, err := json.Marshal(record)
				must(t, err)
				h.restart()
				record, err = h.r.Store.JobReceiptResult(ctx, job.ID)
				must(t, err)
				after, err := json.Marshal(record)
				must(t, err)
				if !bytes.Equal(before, after) {
					t.Fatal("reopen changed raw/hash/signed evidence")
				}
				var raw string
				_ = json.Unmarshal([]byte(total), &raw)
				wantSpend := spend.Resolve(&raw)
				if raw == "" || raw == "+1.00" || raw == "1e3" || raw == "01" {
					if record.Result.Headers.Total != nil || record.Summary.EffectiveSpend != nil {
						t.Fatal("fabricated amount")
					}
				} else if record.Summary.EffectiveSpend == nil || wantSpend == nil || *record.Summary.EffectiveSpend != *wantSpend || record.Result.Headers.Total == nil || *record.Result.Headers.Total != raw {
					t.Fatal("precision/sign projection changed evidence")
				}
				wantCurrency := currency.Effective{Code: "EUR", Provenance: currency.Defaulted}
				if cc == `"USD"` {
					wantCurrency = currency.Effective{Code: "USD", Provenance: currency.Extracted}
				}
				if record.Summary.EffectiveCurrency == nil || *record.Summary.EffectiveCurrency != wantCurrency {
					t.Fatal("wrong currency projection")
				}
				row := record.Result.Rows[0]
				if *row.Quantity != "-1.00" || *row.UnitPrice != "2.000" || *row.LineTotal != "-2.000" || row.Evidence != nil {
					t.Fatal("PDF row values/evidence changed")
				}
				must(t, h.r.PlanOutput(ctx))
				texts := h.texts()
				if len(texts) != 1 {
					t.Fatal("useful named row lost reply")
				}
				var p intentPayload
				must(t, json.Unmarshal(texts[0].Intent.Payload, &p))
				if record.Summary.EffectiveSpend == nil {
					if strings.Contains(p.Action.Text, "Сумма") {
						t.Fatal("item total became header amount")
					}
				} else if !strings.Contains(p.Action.Text, "Сумма "+strings.ReplaceAll(wantSpend.Amount, ".", ",")+" "+wantCurrency.Code) {
					t.Fatal("wrong exact spend reply")
				}
				if (strings.Contains(p.Action.Text, "по умолчанию")) != (record.Summary.EffectiveSpend != nil && wantCurrency.Provenance == currency.Defaulted) {
					t.Fatal("wrong default marker")
				}
				if h.providerCalls.Load() != 1 {
					t.Fatal("projection reran inference")
				}
			})
		}
	}
}

func TestPDFProgrammerProvenanceErrorsNeverBlameDocument(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	s := savedPDF(h, 1, "")
	must(t, h.r.Reconcile(ctx))
	original := h.r.Extractor
	h.r.Extractor = extractorFunc(func(ctx context.Context, in haiku.Input) (haiku.ReceiptResult, error) {
		in.Images = []haiku.Image{{Bytes: h.data}}
		return original.ExtractReceipt(ctx, in)
	})
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	job := pdfJob(h, s)
	record, err := h.r.Store.JobReceiptResult(ctx, job.ID)
	must(t, err)
	if job.State != storage.JobParked || record.Result.PDFRejection != nil || h.providerCalls.Load() != 0 {
		t.Fatal("programmer error became invalid PDF")
	}
	must(t, h.r.PlanOutput(ctx))
	if len(h.texts()) != 0 {
		t.Fatal("programmer error blamed document")
	}
	// Contract mismatches fail selection even if a caller supplies a known job.
	copyResult := record.Result
	copyResult.Provenance.SchemaVersion = haiku.ReceiptSchemaVersion
	if policyFor(s).matches(s, job, copyResult) || reflect.DeepEqual(copyResult, record.Result) {
		t.Fatal("wrong schema selected")
	}
}

func TestPDFNonUsefulUpgradeDoesNotReacknowledgeAlbum(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		merchant string
	}{
		{"empty", 200, "null"},
		{"provider", 503, "null"},
		{"no_visible_header", 200, `"@@@"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			photoData, photoFixture := h.data, h.fixture
			s := savedPDF(h, 2, "mixed")
			legacy, _ := seedLegacyPDF(h, s, storage.DeliverySent)
			photo := h.capture(h.accept(1, "mixed", photoData, ""), photoData)
			must(t, h.r.Store.EnsureSourceWork(ctx, photo.ID, ExtractionVersion))
			pdfData, pdfFixture := h.data, h.fixture
			h.data, h.fixture = photoData, photoFixture
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			h.data, h.fixture = pdfData, pdfFixture
			seedLegacyAlbumStored(h, photo, s, *h.job(photo, storage.ExtractionJob).ResultAttemptID, *legacy.ResultAttemptID)
			must(t, h.r.Reconcile(ctx))
			h.fixture = fixtureWithReceipt(t, h.fixture, `{"complete":true,"merchant":`+tc.merchant+`,"date":null,"total":null,"currency":null,"rows":[]}`)
			h.provider = func(*http.Request) (*http.Response, error) { return response(tc.status, h.fixture), nil }
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			job := pdfJob(h, s)
			w, err := h.r.Store.SourceWork(ctx, s.ID)
			must(t, err)
			_, _, resultID, evidence, err := h.r.snapshots(ctx, w, storage.InboxEntry{ChatType: "group"})
			must(t, err)
			if evidence != sourceID(*legacy.ResultAttemptID)+":unsupported:done" {
				t.Fatal("non-useful upgrade changed historical album state")
			}
			if tc.status == 200 && (resultID == nil || *resultID != *job.ResultAttemptID) {
				t.Fatal("reaction continuity selected old result for reply")
			}
			if tc.status != 200 && resultID != nil {
				t.Fatal("provider failure selected old result for output")
			}
			h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
				if a.Kind == notifications.Reaction {
					t.Error("non-useful upgrade reacknowledged historical album")
				}
				return telegram.OutputOutcome{Status: telegram.OutputSent}
			})
			for i := 0; i < 3; i++ {
				must(t, h.r.Deliver(ctx))
				h.advance(3 * time.Second)
			}
		})
	}
}
