package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/corrections"
	"github.com/korjavin/chekky/internal/extraction"
	"github.com/korjavin/chekky/internal/notifications"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

func followthroughReceipt(t *testing.T) (*harness, contracts.Source) {
	t.Helper()
	h := setup(t)
	s := h.saved(1, "")
	must(t, h.r.Reconcile(context.Background()))
	must(t, h.r.WorkOne(context.Background(), storage.ExtractionJob))
	seedCorrectionSummary(h, s, 900)
	h.clock.Store(time.Unix(1793653000, 0).UnixNano())
	return h, s
}

// All transport bodies are synthetic; only the public trace's relevant category
// token and 16:15:40 -> 16:25:57 (617s) boundary are pinned, not private bodies.
func pendingCategoryQuestion(t *testing.T, h *harness, patch bool, status telegram.OutputStatus, withDate bool) {
	t.Helper()
	interpreter(h, func(*http.Request) (*http.Response, error) {
		var p *corrections.Patch
		if patch {
			p = &corrections.Patch{Category: cf("clothing")}
		}
		return response(200, correctionJSON("clarify", "Изменить категорию на одежду?", p)), nil
	})
	correctionMessage(h, 20, 987, 900, "Возможно, это категория одежды?", botReply(900, ""))
	must(t, h.r.WorkCorrection(context.Background()))
	h.r.Sender = senderFunc(func(context.Context, notifications.Action, telegram.Gate) telegram.OutputOutcome {
		out := telegram.OutputOutcome{Status: status, MessageID: 901}
		if withDate {
			out.SentAt = time.Unix(1793651000, 0)
		}
		return out
	})
	must(t, h.r.DeliverCorrections(context.Background()))
}

func pendingLegacyCategoryQuestion(t *testing.T, h *harness, withDate bool) {
	t.Helper()
	ctx := context.Background()
	interpreter(h, func(*http.Request) (*http.Response, error) {
		return response(200, correctionJSON("no_correction", "", nil)), nil
	})
	correctionMessage(h, 20, 987, 900, "Одежда", botReply(900, ""))
	claim, err := h.r.Store.ClaimNextCorrection(ctx, h.r.now(), h.r.now().Add(time.Minute))
	must(t, err)
	if claim == nil {
		t.Fatal("legacy fixture not claimed")
	}
	question := "Изменить категорию на одежду?"
	_, err = h.r.Store.FinishCorrection(ctx, *claim, "clarification", &question, storage.InterpretationEvidence{Version: "haiku-correction-v1.categories-v1", Raw: []byte("synthetic legacy response")}, h.r.now())
	must(t, err)
	h.r.Sender = senderFunc(func(context.Context, notifications.Action, telegram.Gate) telegram.OutputOutcome {
		out := telegram.OutputOutcome{Status: telegram.OutputSent, MessageID: 901}
		if withDate {
			out.SentAt = time.Unix(1793651000, 0)
		}
		return out
	})
	must(t, h.r.DeliverCorrections(ctx))
}

func TestCorrectionDirectCategoryTraceAndOwnReply(t *testing.T) {
	for _, mode := range []string{"summary", "own", "different_author", "unknown", "foreign"} {
		t.Run(mode, func(t *testing.T) {
			h, s := followthroughReceipt(t)
			ctx := context.Background()
			calls := 0
			interpreter(h, func(*http.Request) (*http.Response, error) {
				calls++
				return response(200, correctionJSON("no_correction", "", nil)), nil
			})
			if mode != "summary" {
				correctionMessage(h, 20, 987, 33, "спасибо", botReply(900, ""))
				must(t, h.r.WorkCorrection(ctx))
			}
			reply := botReply(900, "")
			author := int64(987)
			if mode != "summary" {
				reply = &telegram.ReplyMessage{MessageID: 20, Chat: telegram.Chat{ID: -123, Type: "group"}, From: &contracts.UserSnapshot{ID: &author}}
			}
			if mode == "different_author" {
				author = 988
			}
			if mode == "unknown" {
				reply.MessageID = 999
			}
			if mode == "foreign" {
				reply.Chat.ID = -124
			}
			correctionMessage(h, 21, author, 2000, "Одежда", reply)
			must(t, h.r.WorkCorrection(ctx))
			snap, err := h.r.Store.EffectiveReceipt(ctx, s.ID)
			must(t, err)
			valid := mode == "summary" || mode == "own"
			if (snap.Revision.Overlay == 1) != valid || valid && *snap.Category != "clothing" {
				t.Fatal("category/source inheritance", snap.Revision)
			}
			wantCalls := 1
			if mode == "summary" {
				wantCalls = 0
			}
			if calls != wantCalls {
				t.Fatal("clear category reached model", calls)
			}
			var texts []string
			h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
				texts = append(texts, a.Text)
				return telegram.OutputOutcome{Status: telegram.OutputSent, MessageID: 902}
			})
			must(t, h.r.DeliverCorrections(ctx))
			if valid && (len(texts) != 1 || !strings.Contains(texts[0], "одежда") || strings.Contains(texts[0], "clothing")) {
				t.Fatal("Russian confirmation", texts)
			}
		})
	}
}

func TestCorrectionQuestionActualSentWindowRestartAndDedup(t *testing.T) {
	for _, seconds := range []int64{-1, 599, 600, 601, 617} {
		t.Run(fmt.Sprint(seconds), func(t *testing.T) {
			h, s := followthroughReceipt(t)
			ctx := context.Background()
			pendingCategoryQuestion(t, h, true, telegram.OutputSent, true)
			before, err := h.r.Store.EffectiveReceipt(ctx, s.ID)
			must(t, err)
			if before.Revision.Overlay != 0 {
				t.Fatal("proposal applied before answer")
			}
			// A different author cannot consume the initiating human's slot.
			correctionMessage(h, 22, 988, 1001, "Да", nil)
			h.restart()
			u := correctionMessage(h, 23, 987, 1000+seconds, " Да! ", nil)
			event, err := h.r.Store.CorrectionEvent(ctx, 3)
			must(t, err)
			valid := seconds >= 0 && seconds <= 600
			if (event.SourceID != nil) != valid || !valid && event.Resolution != "expired" {
				t.Fatal("question timestamp boundary", event.Resolution)
			}
			answer, err := h.r.Store.CorrectionAnswerContext(ctx, event.ID)
			must(t, err)
			if valid && (answer == nil || answer.Proposal == nil || answer.Proposal.Snapshot.Revision != before.Revision) {
				t.Fatal("durable proposal lost")
			}
			must(t, h.r.WorkCorrection(ctx))
			offset, err := h.r.Store.TelegramOffset(ctx)
			must(t, err)
			must(t, (&telegram.Ingress{Gate: h.gate, Store: h.r.Store, BotUserID: 777}).Accept(ctx, offset, u))
			must(t, h.r.WorkCorrection(ctx))
			after, err := h.r.Store.EffectiveReceipt(ctx, s.ID)
			must(t, err)
			if (after.Revision.Overlay == 1) != valid || valid && *after.Category != "clothing" {
				t.Fatal("answer applied wrong number of times")
			}
			correctionMessage(h, 24, 987, 1002+seconds, "Да", nil)
			next, err := h.r.Store.CorrectionEvent(ctx, 4)
			must(t, err)
			if next.SourceID != nil {
				t.Fatal("slot consumed twice")
			}
		})
	}
}

func TestCorrectionExplicitAffirmationsOnceAnyMember(t *testing.T) {
	for _, text := range []string{"да", " ОК! ", "Ага.", "Ла", " YES?! "} {
		t.Run(text, func(t *testing.T) {
			h, s := followthroughReceipt(t)
			ctx := context.Background()
			pendingCategoryQuestion(t, h, true, telegram.OutputSent, true)
			// Another family member may explicitly answer an older question.
			correctionMessage(h, 22, 988, 2500, text, botReply(901, ""))
			must(t, h.r.WorkCorrection(ctx))
			correctionMessage(h, 23, 987, 2501, text, botReply(901, ""))
			must(t, h.r.WorkCorrection(ctx))
			snap, err := h.r.Store.EffectiveReceipt(ctx, s.ID)
			must(t, err)
			if snap.Revision.Overlay != 1 || *snap.Category != "clothing" || snap.Provenance["category"].AuthorUserID != 988 {
				t.Fatal("explicit confirmation/once")
			}
			answer, err := h.r.Store.CorrectionAnswerContext(ctx, 3)
			must(t, err)
			if answer != nil {
				t.Fatal("question consumed twice")
			}
		})
	}
}

func TestCorrectionQuestionNegativeChangedOrNoProposal(t *testing.T) {
	for _, text := range []string{"нет", "не надо", "да, но продукты", "yes no", "Да"} {
		t.Run(text, func(t *testing.T) {
			h, s := followthroughReceipt(t)
			ctx := context.Background()
			pendingCategoryQuestion(t, h, text != "Да", telegram.OutputSent, true)
			calls := 0
			interpreter(h, func(req *http.Request) (*http.Response, error) {
				calls++
				body, _ := io.ReadAll(req.Body)
				if !strings.Contains(string(body), "answer_context") || !strings.Contains(string(body), "original_text") {
					t.Error("missing linked context")
				}
				if text == "да, но продукты" {
					return response(200, correctionJSON("apply", "", &corrections.Patch{Category: cf("groceries")})), nil
				}
				return response(200, correctionJSON("no_correction", "", nil)), nil
			})
			correctionMessage(h, 22, 987, 1100, text, nil)
			must(t, h.r.WorkCorrection(ctx))
			snap, err := h.r.Store.EffectiveReceipt(ctx, s.ID)
			must(t, err)
			wantCalls := 1
			if text == "Да" {
				wantCalls = 0
			}
			if calls != wantCalls || snap.Category != nil && *snap.Category == "clothing" {
				t.Fatal("invented/auto-confirmed proposal")
			}
			if text == "да, но продукты" && (snap.Revision.Overlay != 1 || *snap.Category != "groceries") {
				t.Fatal("changed instructions lost")
			}
		})
	}
}

func TestCorrectionFailedOrUndatedQuestionHasNoImaginarySlot(t *testing.T) {
	for _, status := range []telegram.OutputStatus{telegram.OutputAmbiguous, telegram.OutputRejected, telegram.OutputRetryable, telegram.OutputSent} {
		t.Run(string(status), func(t *testing.T) {
			h, _ := followthroughReceipt(t)
			ctx := context.Background()
			pendingCategoryQuestion(t, h, true, status, status != telegram.OutputSent)
			h.restart()
			correctionMessage(h, 22, 987, 1100, "Да", nil)
			event, err := h.r.Store.CorrectionEvent(ctx, 2)
			must(t, err)
			if event.SourceID != nil {
				t.Fatal("unconfirmed timestamp/send opened slot")
			}
		})
	}
}

func TestCorrectionNewConversationSupersedesOnlyImplicit(t *testing.T) {
	for _, mode := range []string{"attachment", "message"} {
		t.Run(mode, func(t *testing.T) {
			h, s := followthroughReceipt(t)
			ctx := context.Background()
			pendingCategoryQuestion(t, h, true, telegram.OutputSent, true)
			if mode == "attachment" {
				h.saved(1000, "")
			} else {
				correctionMessage(h, 1000, 987, 1100, "новая тема", botReply(900, ""))
				interpreter(h, func(*http.Request) (*http.Response, error) {
					return response(200, correctionJSON("no_correction", "", nil)), nil
				})
				must(t, h.r.WorkCorrection(ctx))
			}
			correctionMessage(h, 1001, 987, 1200, "Да", nil)
			must(t, h.r.WorkCorrection(ctx))
			snap, err := h.r.Store.EffectiveReceipt(ctx, s.ID)
			must(t, err)
			if snap.Revision.Overlay != 0 {
				t.Fatal("superseded implicit proposal applied")
			}
			correctionMessage(h, 1002, 987, 2200, "Ла", botReply(901, ""))
			must(t, h.r.WorkCorrection(ctx))
			snap, err = h.r.Store.EffectiveReceipt(ctx, s.ID)
			must(t, err)
			if snap.Revision.Overlay != 1 || *snap.Category != "clothing" {
				t.Fatal("older explicit question lost")
			}
		})
	}
}

func TestCorrectionStaleProposalDoesNotOverwriteOverlayOrMachine(t *testing.T) {
	for _, mode := range []string{"overlay", "machine", "legacy_overlay", "legacy_machine"} {
		t.Run(mode, func(t *testing.T) {
			h, s := followthroughReceipt(t)
			ctx := context.Background()
			if strings.HasPrefix(mode, "legacy") {
				pendingLegacyCategoryQuestion(t, h, true)
			} else {
				pendingCategoryQuestion(t, h, true, telegram.OutputSent, true)
			}
			if strings.HasSuffix(mode, "overlay") {
				correctionMessage(h, 22, 988, 1050, "аптека", botReply(900, ""))
				must(t, h.r.WorkCorrection(ctx))
			} else {
				attempt, err := h.r.Store.BeginReceiptAttempt(ctx, s.ID, "new-machine")
				must(t, err)
				in, err := extraction.OriginalReceiptInput(s, h.data)
				must(t, err)
				result, err := h.r.Extractor.ExtractReceipt(ctx, in)
				must(t, err)
				_, err = h.r.Store.FinishReceiptAttempt(ctx, attempt.ID, result)
				must(t, err)
			}
			before, err := h.r.Store.EffectiveReceipt(ctx, s.ID)
			must(t, err)
			interpreter(h, func(*http.Request) (*http.Response, error) {
				t.Error("stale affirmative reached provider without a safe baseline")
				return response(200, correctionJSON("apply", "", &corrections.Patch{Category: cf("clothing")})), nil
			})
			correctionMessage(h, 23, 987, 1100, "Да", botReply(901, ""))
			must(t, h.r.WorkCorrection(ctx))
			after, err := h.r.Store.EffectiveReceipt(ctx, s.ID)
			must(t, err)
			if !reflect.DeepEqual(before, after) {
				t.Fatal("stale proposal overwrote current receipt")
			}
			eventID := int64(2)
			if strings.HasSuffix(mode, "overlay") {
				eventID = 3
			}
			answer, err := h.r.Store.CorrectionAnswerContext(ctx, eventID)
			must(t, err)
			if strings.HasPrefix(mode, "legacy") && (answer == nil || !answer.RecoveryUnsafe) {
				t.Fatal("legacy history guard missing")
			}
			out, err := h.r.Store.CorrectionOutcome(ctx, eventID)
			must(t, err)
			if out.Kind != "clarification" {
				t.Fatal("stale confirmation not revalidated")
			}
		})
	}
}

func TestCorrectionLegacyQuestionRecoversOnlyForNewAuthenticatedAnswer(t *testing.T) {
	h, s := followthroughReceipt(t)
	ctx := context.Background()
	// Undated old transport persists a confirmed sent reference/outcome but no
	// new question context. The authenticated quote later supplies Message.date.
	pendingLegacyCategoryQuestion(t, h, false)
	old, err := h.r.Store.CorrectionOutcome(ctx, 1)
	must(t, err)
	oldJSON, _ := json.Marshal(old)
	calls := 0
	interpreter(h, func(req *http.Request) (*http.Response, error) {
		calls++
		body, _ := io.ReadAll(req.Body)
		if !strings.Contains(string(body), "original_reference_date") || !strings.Contains(string(body), "answer_context") {
			t.Error("legacy context missing")
		}
		return response(200, correctionJSON("apply", "", &corrections.Patch{Category: cf("clothing")})), nil
	})
	reply := botReply(901, *old.Question)
	reply.Date = 1793651000
	correctionMessage(h, 22, 987, 2500, "Ла", reply)
	must(t, h.r.WorkCorrection(ctx))
	after, err := h.r.Store.CorrectionOutcome(ctx, 1)
	must(t, err)
	afterJSON, _ := json.Marshal(after)
	snap, err := h.r.Store.EffectiveReceipt(ctx, s.ID)
	must(t, err)
	if calls != 1 || snap.Revision.Overlay != 1 || *snap.Category != "clothing" || string(oldJSON) != string(afterJSON) {
		t.Fatal("legacy recovery replayed or failed")
	}
}

func TestCorrectionTraceQuestionAt161540AnswerAt162557RemainsExpired(t *testing.T) {
	h, _ := followthroughReceipt(t)
	ctx := context.Background()
	interpreter(h, func(*http.Request) (*http.Response, error) {
		return response(200, correctionJSON("clarify", "Изменить категорию на одежду?", &corrections.Patch{Category: cf("clothing")})), nil
	})
	questionTime, err := time.Parse(time.RFC3339, "2026-11-03T16:15:40Z")
	must(t, err)
	answerTime, err := time.Parse(time.RFC3339, "2026-11-03T16:25:57Z")
	must(t, err)
	h.clock.Store(questionTime.Add(time.Hour).UnixNano())
	correctionMessage(h, 21, 987, questionTime.Unix()-1793650000-5, "Возможно, это категория одежды?", botReply(900, ""))
	must(t, h.r.WorkCorrection(ctx))
	h.r.Sender = senderFunc(func(context.Context, notifications.Action, telegram.Gate) telegram.OutputOutcome {
		return telegram.OutputOutcome{Status: telegram.OutputSent, MessageID: 901, SentAt: questionTime}
	})
	must(t, h.r.DeliverCorrections(ctx))
	correctionMessage(h, 23, 987, answerTime.Unix()-1793650000, "Да", nil)
	event, err := h.r.Store.CorrectionEvent(ctx, 2)
	must(t, err)
	if answerTime.Sub(questionTime) != 617*time.Second || event.SourceID != nil || event.Resolution != "expired" {
		t.Fatal("trace617s was silently widened")
	}
}

func TestCorrectionRussianQuestionQuotesReceiptNameThroughOutput(t *testing.T) {
	h, s := followthroughReceipt(t)
	ctx := context.Background()
	snapshot, err := h.r.Store.EffectiveReceipt(ctx, s.ID)
	must(t, err)
	question := fmt.Sprintf("Какую позицию изменить: %s?", *snapshot.Items[0].Name)
	interpreter(h, func(*http.Request) (*http.Response, error) {
		return response(200, correctionJSON("clarify", question, nil)), nil
	})
	correctionMessage(h, 21, 987, 1000, "Исправь позицию", botReply(900, ""))
	must(t, h.r.WorkCorrection(ctx))
	var sent string
	h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
		sent = a.Text
		return telegram.OutputOutcome{Status: telegram.OutputSent, MessageID: 901, SentAt: time.Unix(1793651000, 0)}
	})
	must(t, h.r.DeliverCorrections(ctx))
	if sent != notifications.CorrectionQuestion(question) || !strings.Contains(sent, *snapshot.Items[0].Name) {
		t.Fatal("Russian receipt-name question failed silently or changed meaning", sent)
	}
}

func TestCorrectionUnusableSentTimePreservesDeliveryAndExplicitReply(t *testing.T) {
	for _, mode := range []string{"future", "before_request"} {
		t.Run(mode, func(t *testing.T) {
			h, s := followthroughReceipt(t)
			ctx := context.Background()
			interpreter(h, func(*http.Request) (*http.Response, error) {
				return response(200, correctionJSON("clarify", "Изменить категорию на одежду?", &corrections.Patch{Category: cf("clothing")})), nil
			})
			correctionMessage(h, 20, 987, 900, "Возможно, это категория одежды?", botReply(900, ""))
			must(t, h.r.WorkCorrection(ctx))
			sent := time.Unix(1793654000, 0)
			if mode == "before_request" {
				sent = time.Unix(1793650899, 0)
			}
			h.r.Sender = senderFunc(func(context.Context, notifications.Action, telegram.Gate) telegram.OutputOutcome {
				return telegram.OutputOutcome{Status: telegram.OutputSent, MessageID: 901, SentAt: sent}
			})
			must(t, h.r.DeliverCorrections(ctx))
			out, err := h.r.Store.CorrectionOutcome(ctx, 1)
			must(t, err)
			ref, err := h.r.Store.BotMessageReference(ctx, storage.MessageKey{ChatID: -123, MessageID: 901})
			must(t, err)
			if out.DeliveryState != storage.DeliverySent || ref == nil {
				t.Fatal("unusable time erased confirmed delivery/reference")
			}
			correctionMessage(h, 22, 987, 4100, "Да", nil)
			event, err := h.r.Store.CorrectionEvent(ctx, 2)
			must(t, err)
			if event.SourceID != nil {
				t.Fatal("unusable time opened implicit slot")
			}
			correctionMessage(h, 23, 987, 4200, "Ла", botReply(901, ""))
			must(t, h.r.WorkCorrection(ctx))
			snap, err := h.r.Store.EffectiveReceipt(ctx, s.ID)
			must(t, err)
			want := int64(0)
			if mode == "future" {
				want = 1
			}
			if snap.Revision.Overlay != want {
				t.Fatal("explicit reply lost usable context or invented from invalid date")
			}
		})
	}
}
