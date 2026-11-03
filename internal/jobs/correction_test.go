package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/corrections"
	"github.com/korjavin/chekky/internal/currency"
	"github.com/korjavin/chekky/internal/extraction"
	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/notifications"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

func cp(v string) *string           { return &v }
func cf(v string) corrections.Field { return corrections.Field{Present: true, Value: cp(v)} }

func correctionJSON(kind, question string, patch *corrections.Patch) []byte {
	// Synthetic official Messages structured-output text-block envelope:
	// https://platform.claude.com/docs/en/api/messages/create
	var wirePatch any
	if patch != nil {
		wirePatch = map[string]any{"merchant": patch.Merchant, "date": patch.Date, "total": patch.Total, "currency": patch.Currency, "category": patch.Category, "items": append([]corrections.ItemOperation{}, patch.Items...)}
	}
	payload, _ := json.Marshal(map[string]any{"kind": kind, "question": question, "patch": wirePatch})
	body, _ := json.Marshal(map[string]any{"id": "msg_synthetic_correction", "type": "message", "role": "assistant", "model": haiku.Model, "content": []any{map[string]any{"type": "text", "text": string(payload)}}, "stop_reason": "end_turn", "stop_sequence": nil, "stop_details": nil, "usage": map[string]any{"input_tokens": 100, "output_tokens": 80}})
	return body
}

func interpreter(h *harness, run func(*http.Request) (*http.Response, error)) {
	h.t.Helper()
	client, err := haiku.New(haiku.Options{APIKey: "synthetic", Transport: tripFunc(func(req *http.Request) (*http.Response, error) {
		// Intake must already be durable; this is the real .2 client, not a
		// fabricated CorrectionResult (its seal would reject it).
		offset, err := h.r.Store.TelegramOffset(req.Context())
		must(h.t, err)
		if offset == 0 {
			h.t.Error("provider before durable intake")
		}
		return run(req)
	})})
	must(h.t, err)
	h.r.Interpreter = client
}

func correctionMessage(h *harness, message, author, seconds int64, text string, reply *telegram.ReplyMessage) telegram.Update {
	h.t.Helper()
	offset, err := h.r.Store.TelegramOffset(context.Background())
	must(h.t, err)
	u := telegram.Update{UpdateID: offset, Message: &telegram.Message{MessageID: message, Date: 1793650000 + seconds, Chat: telegram.Chat{ID: -123, Type: "group"}, From: &contracts.UserSnapshot{ID: &author}, Text: text, ReplyToMessage: reply}}
	must(h.t, (&telegram.Ingress{Gate: h.gate, Store: h.r.Store, BotUserID: 777}).Accept(context.Background(), offset, u))
	return u
}

func botReply(id int64, text string) *telegram.ReplyMessage {
	bot := int64(777)
	return &telegram.ReplyMessage{MessageID: id, Chat: telegram.Chat{ID: -123, Type: "group"}, From: &contracts.UserSnapshot{ID: &bot, IsBot: true}, Text: text}
}

func seedCorrectionSummary(h *harness, s contracts.Source, sentID int64) (storage.Notification, notifications.Action) {
	h.t.Helper()
	ctx := context.Background()
	must(h.t, h.r.PlanOutput(ctx))
	texts := h.texts()
	if len(texts) != 1 {
		h.t.Fatal("expected one ordinary summary")
	}
	n := texts[0]
	var p intentPayload
	must(h.t, json.Unmarshal(n.Intent.Payload, &p))
	a, err := h.r.Store.MarkAttempted(ctx, n.ID, h.r.now(), h.r.now().Add(time.Minute))
	must(h.t, err)
	d := storage.DeliveryOutcome{State: storage.DeliverySent, Reason: storage.DeliveryReasonSent}
	if sentID > 0 {
		d.SentReference = &storage.SentReference{ChatID: s.Key.ChatID, SourceID: s.ID, MessageID: sentID, Kind: storage.SummaryReference}
	}
	must(h.t, h.r.Store.RecordOutcome(ctx, a, d, h.r.now()))
	return n, p.Action
}

func TestCorrectionEndToEndPhotoPDFAndImmutableHistory(t *testing.T) {
	for _, pdf := range []bool{false, true} {
		t.Run(map[bool]string{false: "photo", true: "pdf"}[pdf], func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			var s contracts.Source
			if pdf {
				s = savedPDF(h, 1, "")
			} else {
				s = h.saved(1, "")
			}
			must(t, h.r.Reconcile(ctx))
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			w, err := h.r.Store.SourceWork(ctx, s.ID)
			must(t, err)
			original, err := h.r.Store.ReceiptResult(ctx, *w.UsefulResultAttemptID)
			must(t, err)
			originalBytes, _ := json.Marshal(original)
			metadata, err := h.r.Store.SourceMetadata(ctx, s.ID)
			must(t, err)
			n, oldAction := seedCorrectionSummary(h, s, 900)
			snapshot, err := h.r.Store.EffectiveReceipt(ctx, s.ID)
			must(t, err)
			patch := corrections.Patch{Total: cf("-23.4000"), Currency: corrections.Field{Present: true}, Category: cf("health"), Items: []corrections.ItemOperation{{Kind: "change", ID: snapshot.Items[0].ID, Patch: corrections.ItemPatch{LineTotal: cf("1.99"), Quantity: corrections.Field{Present: true}}}}}
			calls := 0
			interpreter(h, func(req *http.Request) (*http.Response, error) {
				calls++
				body, _ := io.ReadAll(req.Body)
				if bytes.Contains(body, []byte("Private Sender")) || bytes.Contains(body, []byte("image/jpeg")) || bytes.Contains(body, []byte("document")) {
					t.Error("correction leaked sender/original")
				}
				return response(200, correctionJSON("apply", "", &patch)), nil
			})
			// Another group member may reply after the implicit window expires.
			u := correctionMessage(h, 20, 1234, 86400, "сумма 23,40, категория аптека, исправь позицию", botReply(900, oldAction.Text))
			must(t, h.r.WorkCorrection(ctx))
			got, err := h.r.Store.EffectiveReceipt(ctx, s.ID)
			must(t, err)
			if got.Total == nil || *got.Total != "-23.4000" || got.SpendProjection.Amount != "23.4000" || got.Currency != nil || got.CurrencyProjection != (currency.Effective{Code: "EUR", Provenance: currency.Defaulted}) || *got.Category != "health" || *got.Items[0].LineTotal != "1.99" || got.Items[0].Quantity != nil || got.Provenance["total"].AuthorUserID != 1234 {
				t.Fatal("effective correction/projections lost")
			}
			var sent []notifications.Action
			h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
				if a.Kind == notifications.Reply {
					sent = append(sent, a)
				}
				return telegram.OutputOutcome{Status: telegram.OutputSent, MessageID: 901}
			})
			must(t, h.r.DeliverCorrections(ctx))
			h.restart()
			// Redelivered update and restart cannot reapply or resend.
			offset, err := h.r.Store.TelegramOffset(ctx)
			must(t, err)
			must(t, (&telegram.Ingress{Gate: h.gate, Store: h.r.Store, BotUserID: 777}).Accept(ctx, offset, u))
			must(t, h.r.WorkCorrection(ctx))
			must(t, h.r.DeliverCorrections(ctx))
			must(t, h.r.Deliver(ctx))
			if calls != 1 || len(sent) != 1 || !strings.Contains(sent[0].Text, "23,4000 EUR (по умолчанию)") || !strings.Contains(sent[0].Text, "здоровье") || !strings.Contains(sent[0].Text, "позиции") {
				t.Fatal("confirmation/duplicate/history", calls, len(sent))
			}
			ref, err := h.r.Store.BotMessageReference(ctx, storage.MessageKey{ChatID: -123, MessageID: 901})
			must(t, err)
			if ref == nil || ref.SourceID != s.ID || ref.Kind != storage.CorrectionSummaryReference {
				t.Fatal("actual sent reference missing")
			}
			after, err := h.r.Store.ReceiptResult(ctx, original.Attempt.ID)
			must(t, err)
			afterBytes, _ := json.Marshal(after)
			old, err := h.r.Store.Notification(ctx, n.ID)
			must(t, err)
			metaAfter, err := h.r.Store.SourceMetadata(ctx, s.ID)
			must(t, err)
			if !bytes.Equal(originalBytes, afterBytes) || !bytes.Equal(n.Intent.Payload, old.Intent.Payload) || !reflect.DeepEqual(metadata, metaAfter) {
				t.Fatal("immutable machine/summary/metadata changed")
			}
			verified, err := h.r.Blobs.VerifiedSource(ctx, s.Key)
			must(t, err)
			if *verified.SHA256 != *s.SHA256 {
				t.Fatal("original changed")
			}
			// A new machine result may update omitted fields but cannot erase edits.
			attempt, err := h.r.Store.BeginReceiptAttempt(ctx, s.ID, "synthetic-rerun")
			must(t, err)
			var in haiku.Input
			if pdf {
				in, err = extraction.OriginalPDFReceiptInput(s, h.data)
			} else {
				in, err = extraction.OriginalReceiptInput(s, h.data)
			}
			must(t, err)
			result, err := h.r.Extractor.ExtractReceipt(ctx, in)
			must(t, err)
			_, err = h.r.Store.FinishReceiptAttempt(ctx, attempt.ID, result)
			must(t, err)
			got, err = h.r.Store.EffectiveReceipt(ctx, s.ID)
			must(t, err)
			if got.Revision.Overlay != 1 || *got.Total != "-23.4000" || got.Currency != nil || *got.Items[0].LineTotal != "1.99" {
				t.Fatal("rerun erased overrides")
			}
			must(t, h.r.Deliver(ctx))
			if len(sent) != 1 {
				t.Fatal("overlay/rerun manufactured old summary resend")
			}
		})
	}
}

func TestCorrectionLegacyUniqueCollisionAndWrongReply(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		collision                  bool
		replyID                    int64
		foreign, wrongBot, partial bool
	}{
		{name: "unique", replyID: 900}, {name: "collision", collision: true, replyID: 900}, {name: "unknown", replyID: 900, partial: true}, {name: "foreign", replyID: 900, foreign: true}, {name: "wrong bot", replyID: 900, wrongBot: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			s := h.saved(1, "")
			must(t, h.r.Reconcile(ctx))
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			_, a := seedCorrectionSummary(h, s, 0) // Historical confirmed sent, no ID.
			if tc.collision {
				s2 := h.saved(2, "")
				must(t, h.r.Reconcile(ctx))
				must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
				_, a2 := seedCorrectionSummary(h, s2, 0)
				if a.Text != a2.Text {
					t.Fatal("collision fixture")
				}
			}
			reply := botReply(tc.replyID, a.Text)
			if tc.partial {
				reply.Text += " extra"
			}
			if tc.foreign {
				reply.Chat.ID = -999
			}
			if tc.wrongBot {
				*reply.From.ID = 778
			}
			correctionMessage(h, 20, 987, 1, "сумма 2", reply)
			e, err := h.r.Store.CorrectionEvent(ctx, 1)
			must(t, err)
			if tc.name == "unique" {
				if e.SourceID == nil || *e.SourceID != s.ID || e.Resolution != "reply" {
					t.Fatal("unique legacy not recovered")
				}
			} else if e.SourceID != nil || e.Resolution != "invalid_reply" {
				t.Fatal("unknown/collision reply fell back")
			}
		})
	}
}

func TestCorrectionChatterClarificationReplyAndNoTargetGuidance(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	s := h.saved(1, "")
	must(t, h.r.Reconcile(ctx))
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	_, a := seedCorrectionSummary(h, s, 900)
	call := 0
	interpreter(h, func(*http.Request) (*http.Response, error) {
		call++
		switch call {
		case 1:
			return response(200, correctionJSON("no_correction", "", nil)), nil
		case 2:
			return response(200, correctionJSON("clarify", "Какую сумму указать?", nil)), nil
		default:
			return response(200, correctionJSON("apply", "", &corrections.Patch{Total: cf("2.00")})), nil
		}
	})
	var sent []notifications.Action
	h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
		sent = append(sent, a)
		return telegram.OutputOutcome{Status: telegram.OutputSent, MessageID: int64(900 + len(sent))}
	})
	correctionMessage(h, 20, 987, 600, "спасибо", nil)
	must(t, h.r.WorkCorrection(ctx))
	must(t, h.r.DeliverCorrections(ctx))
	if len(sent) != 0 {
		t.Fatal("chatter was not silent")
	}
	correctionMessage(h, 21, 987, 601, "сумма 2", nil)
	must(t, h.r.DeliverCorrections(ctx))
	if len(sent) != 1 || sent[0].Text != notifications.CorrectionGuidance || call != 1 {
		t.Fatal("unresolved guidance/provider")
	}
	correctionMessage(h, 22, 43, 900, "сумма другая", botReply(900, a.Text))
	must(t, h.r.WorkCorrection(ctx))
	must(t, h.r.DeliverCorrections(ctx))
	if len(sent) != 2 || sent[1].Text != "Какую сумму указать?" {
		t.Fatal("one question")
	}
	ref, err := h.r.Store.BotMessageReference(ctx, storage.MessageKey{ChatID: -123, MessageID: 902})
	must(t, err)
	if ref == nil || ref.Kind != storage.ClarificationReference {
		t.Fatal("question reference")
	}
	correctionMessage(h, 23, 44, 100000, "2,00", botReply(902, sent[1].Text))
	must(t, h.r.WorkCorrection(ctx))
	must(t, h.r.DeliverCorrections(ctx))
	got, err := h.r.Store.EffectiveReceipt(ctx, s.ID)
	must(t, err)
	if *got.Total != "2.00" || len(sent) != 3 || call != 3 {
		t.Fatal("clarification reply did not bind source")
	}
}

func TestCorrectionPendingTerminalAndRevocation(t *testing.T) {
	for _, mode := range []string{"pending", "terminal", "revoked"} {
		t.Run(mode, func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			h.saved(1, "")
			calls := 0
			interpreter(h, func(*http.Request) (*http.Response, error) {
				calls++
				return response(200, correctionJSON("no_correction", "", nil)), nil
			})
			correctionMessage(h, 20, 987, 1, "сумма 2", nil)
			must(t, h.r.Reconcile(ctx))
			must(t, h.r.WorkCorrection(ctx))
			e, err := h.r.Store.CorrectionEvent(ctx, 1)
			must(t, err)
			if e.Attempts != 0 || calls != 0 {
				t.Fatal("pending recognition spent attempts")
			}
			if mode == "pending" {
				return
			}
			if mode == "terminal" {
				h.provider = func(*http.Request) (*http.Response, error) {
					return response(401, []byte(`{"error":{"type":"authentication_error","message":"synthetic private"}}`)), nil
				}
			}
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			if mode == "revoked" {
				h.gate.revoked.Store(true)
			}
			must(t, h.r.WorkCorrection(ctx))
			must(t, h.r.DeliverCorrections(ctx))
			o, err := h.r.Store.CorrectionOutcome(ctx, 1)
			must(t, err)
			if o.Kind != "failed" || calls != 0 {
				t.Fatal("terminal/revoked invoked provider or invented baseline")
			}
		})
	}
}

func TestCorrectionProviderErrorsBoundedOperatorOnly(t *testing.T) {
	for _, status := range []int{0, 429, 503, 401, 400} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			h.saved(1, "")
			must(t, h.r.Reconcile(ctx))
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			calls := 0
			interpreter(h, func(*http.Request) (*http.Response, error) {
				calls++
				if status == 0 {
					return nil, errors.New("private transport failure")
				}
				return response(status, []byte(`{"error":{"type":"synthetic","message":"private provider body"}}`)), nil
			})
			var logs bytes.Buffer
			h.r.Operator = &logs
			correctionMessage(h, 20, 987, 1, "private correction", nil)
			for n := 0; n < 4; n++ {
				must(t, h.r.WorkCorrection(ctx))
				h.advance(time.Hour)
				h.restart()
			}
			out, err := h.r.Store.CorrectionOutcome(ctx, 1)
			must(t, err)
			event, err := h.r.Store.CorrectionEvent(ctx, 1)
			must(t, err)
			want := 1
			if status == 0 || status == 429 || status == 503 {
				want = 3
			}
			if calls != want || event.Attempts != want || out.Kind != "failed" {
				t.Fatal("retry budget", calls, event.Attempts, out.Kind)
			}
			if out.Evidence.Version != haiku.CorrectionVersion || status != 0 && len(out.Evidence.Raw) == 0 {
				t.Fatal("accompanying sealed error evidence discarded")
			}
			due, err := h.r.Store.DueCorrectionOutputs(ctx, 100)
			must(t, err)
			if len(due) != 0 || strings.Contains(logs.String(), "private") {
				t.Fatal("provider failure became public/blame/private log")
			}
		})
	}
}

type correctionFunc func(context.Context, haiku.CorrectionInput) (haiku.CorrectionResult, error)

func (f correctionFunc) InterpretCorrection(ctx context.Context, in haiku.CorrectionInput) (haiku.CorrectionResult, error) {
	return f(ctx, in)
}

func TestCorrectionSourceOrderAndReinterpretMachineConflict(t *testing.T) {
	for _, change := range []string{"machine", "overlay"} {
		t.Run(change, func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			s := h.saved(1, "")
			must(t, h.r.Reconcile(ctx))
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			_, a := seedCorrectionSummary(h, s, 900)
			calls := 0
			interpreter(h, func(req *http.Request) (*http.Response, error) {
				calls++
				return response(200, correctionJSON("apply", "", &corrections.Patch{Total: cf("23.40")})), nil
			})
			base := h.r.Interpreter
			correctionMessage(h, 20, 43, 1000, "сумма 23,40", botReply(900, a.Text))
			correctionMessage(h, 21, 44, 1001, "сумма 23,40", botReply(900, a.Text))
			if change == "machine" {
				h.r.Interpreter = correctionFunc(func(ctx context.Context, in haiku.CorrectionInput) (haiku.CorrectionResult, error) {
					result, err := base.InterpretCorrection(ctx, in)
					if calls == 1 {
						attempt, e := h.r.Store.BeginReceiptAttempt(ctx, s.ID, "changed-machine")
						must(t, e)
						input, e := extraction.OriginalReceiptInput(s, h.data)
						must(t, e)
						machine, e := h.r.Extractor.ExtractReceipt(ctx, input)
						must(t, e)
						_, e = h.r.Store.FinishReceiptAttempt(ctx, attempt.ID, machine)
						must(t, e)
					}
					return result, err
				})
				must(t, h.r.WorkCorrection(ctx))
			} else {
				// A second worker cannot overtake the claimed earlier event. Commit
				// it, then deliberately return its sealed old token for the next one.
				claim, e := h.r.Store.ClaimNextCorrection(ctx, h.r.now(), h.r.now().Add(time.Minute))
				must(t, e)
				blocked, e := h.r.Store.ClaimNextCorrection(ctx, h.r.now(), h.r.now().Add(time.Minute))
				must(t, e)
				if blocked != nil {
					t.Fatal("same-source event overtook running predecessor")
				}
				snap, e := h.r.Store.EffectiveReceipt(ctx, s.ID)
				must(t, e)
				stale, e := base.InterpretCorrection(ctx, haiku.CorrectionInput{Snapshot: snap, Text: "сумма 23,40", MessageTime: s.ReceivedAt})
				must(t, e)
				_, e = h.r.Store.ApplyCorrection(ctx, *claim, snap.Revision, corrections.Patch{Merchant: cf("User merchant")}, storage.InterpretationEvidence{Version: "synthetic-v1"}, h.r.now())
				must(t, e)
				first := true
				h.r.Interpreter = correctionFunc(func(ctx context.Context, in haiku.CorrectionInput) (haiku.CorrectionResult, error) {
					if first {
						first = false
						return stale, nil
					}
					return base.InterpretCorrection(ctx, in)
				})
				must(t, h.r.WorkCorrection(ctx))
			}
			before, err := h.r.Store.EffectiveReceipt(ctx, s.ID)
			must(t, err)
			if before.Total != nil && *before.Total == "23.40" {
				t.Fatal("stale patch applied")
			}
			// Earlier source retry prevents a later event from consuming a claim.
			must(t, h.r.WorkCorrection(ctx))
			h.advance(time.Hour)
			must(t, h.r.WorkCorrection(ctx))
			must(t, h.r.WorkCorrection(ctx))
			after, err := h.r.Store.EffectiveReceipt(ctx, s.ID)
			must(t, err)
			if *after.Total != "23.40" || after.Revision.Overlay != 2 {
				t.Fatal("fresh reinterpretation/source order")
			}
		})
	}
}

func TestCorrectionOutputSuccessOnlyReferencesAndAmbiguousSuppression(t *testing.T) {
	for _, status := range []telegram.OutputStatus{telegram.OutputSent, telegram.OutputAmbiguous, telegram.OutputRetryable, telegram.OutputRejected} {
		t.Run(string(status), func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			s := h.saved(1, "")
			must(t, h.r.Reconcile(ctx))
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			ordinary := 0
			h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
				if a.Kind == notifications.Reply {
					ordinary++
				}
				return telegram.OutputOutcome{Status: status, MessageID: 900}
			})
			must(t, h.r.Deliver(ctx))
			ref, err := h.r.Store.BotMessageReference(ctx, storage.MessageKey{ChatID: -123, MessageID: 900})
			must(t, err)
			if (ref != nil) != (status == telegram.OutputSent) {
				t.Fatal("ordinary success-only actual ID")
			}
			correctionMessage(h, 20, 987, 1, "сумма 2", nil)
			interpreter(h, func(*http.Request) (*http.Response, error) {
				return response(200, correctionJSON("apply", "", &corrections.Patch{Total: cf("2.00")})), nil
			})
			must(t, h.r.WorkCorrection(ctx))
			calls := 0
			h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
				calls++
				out, err := h.r.Store.CorrectionOutcome(ctx, 1)
				must(t, err)
				if out.DeliveryState != storage.DeliveryAttempted {
					t.Error("send before durable attempt")
				}
				return telegram.OutputOutcome{Status: status, MessageID: 901}
			})
			must(t, h.r.DeliverCorrections(ctx))
			h.restart()
			must(t, h.r.DeliverCorrections(ctx))
			ref, err = h.r.Store.BotMessageReference(ctx, storage.MessageKey{ChatID: -123, MessageID: 901})
			must(t, err)
			if calls != 1 || ordinary != 1 || (ref != nil) != (status == telegram.OutputSent) || ref != nil && ref.SourceID != s.ID {
				t.Fatal("attempt suppression/reference")
			}
		})
	}
}
