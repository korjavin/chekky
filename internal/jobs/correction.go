package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/korjavin/chekky/internal/corrections"
	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/notifications"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

// WorkCorrection is the single bounded durable interpreter consumer. Target and
// original Telegram date come from accepted intake, never from provider output.
func (r *Runtime) WorkCorrection(ctx context.Context) error {
	now := r.now()
	claim, err := r.Store.ClaimNextCorrection(ctx, now, now.Add(claimLease))
	if err != nil || claim == nil {
		return err
	}
	event, err := r.Store.CorrectionEvent(ctx, claim.EventID)
	if err != nil {
		return err
	}
	local := storage.InterpretationEvidence{Version: "routing-v1"}
	finish := func(kind string, q *string, evidence storage.InterpretationEvidence) error {
		_, err := r.Store.FinishCorrection(ctx, *claim, kind, q, evidence, r.now())
		return err
	}
	if event.SourceID == nil {
		return ErrRuntime
	}
	source, err := r.Store.Source(ctx, *event.SourceID)
	if err != nil {
		return err
	}
	if !r.authorized(source) {
		return finish("failed", nil, local)
	}
	if claim.BaselineUnavailable {
		if err := finish("failed", nil, local); err != nil {
			return err
		}
		return r.correctionOperator(event.ID, "baseline_unavailable")
	}
	snapshot, err := r.Store.EffectiveReceipt(ctx, source.ID)
	if err != nil {
		return err
	}
	if r.Interpreter == nil {
		return ErrRuntime
	}
	if !r.authorized(source) {
		return finish("failed", nil, local)
	}
	answer, err := r.Store.CorrectionAnswerContext(ctx, event.ID)
	if err != nil {
		return err
	}
	op, cancel := context.WithTimeout(ctx, operationTimeout)
	result, interpretErr := r.Interpreter.InterpretCorrection(op, haiku.CorrectionInput{Snapshot: snapshot, Text: event.Message.Text, MessageTime: event.Message.Date, Context: answer})
	cancel()
	// ALWAYS inspect the sealed result, including failures returned with err.
	decision, checkedErr := result.Checked()
	cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer done()
	evidence := local
	if checkedErr == nil {
		evidence = storage.InterpretationEvidence{Version: decision.Evidence.Version, Raw: decision.Evidence.Raw}
	}
	finishResult := func(kind string, q *string) error {
		_, err := r.Store.FinishCorrection(cleanup, *claim, kind, q, evidence, r.now())
		return err
	}
	if checkedErr != nil || interpretErr != nil || decision.Kind == "error" {
		retry := checkedErr == nil && decision.Failure != nil && decision.Failure.Retryable
		if retry && event.Attempts < storage.MaxCorrectionAttempts {
			err = r.Store.RetryCorrection(cleanup, *claim, storage.Retry{Reason: storage.ReasonProviderFailure, NextAt: r.now().Add(backoff(event.Attempts))}, r.now())
		} else {
			err = finishResult("failed", nil)
		}
		if err != nil {
			return err
		}
		if err = r.correctionOperator(event.ID, "provider_failure"); err != nil {
			return err
		}
		return ctx.Err()
	}
	if !r.authorized(source) {
		return finishResult("failed", nil)
	}
	switch decision.Kind {
	case "apply":
		if decision.Patch == nil {
			return ErrRuntime
		}
		_, err = r.Store.ApplyCorrection(cleanup, *claim, decision.Revision, *decision.Patch, evidence, r.now())
	case "clarify":
		_, err = r.Store.FinishCorrectionProposal(cleanup, *claim, decision.Question, decision.Proposal, evidence, r.now())
	case "no_correction":
		err = finishResult("no_correction", nil)
	default:
		return ErrRuntime
	}
	if errors.Is(err, corrections.ErrConflict) {
		// Apply AND proposal persistence fence the entire original revision.
		if event.Attempts < storage.MaxCorrectionAttempts {
			return r.Store.RetryCorrection(cleanup, *claim, storage.Retry{Reason: storage.ReasonUnavailable, NextAt: r.now().Add(backoff(event.Attempts))}, r.now())
		}
		question := "Данные чека изменились. Какое исправление нужно применить сейчас?"
		return finishResult("clarification", &question)
	}
	if err != nil {
		return err
	}
	return ctx.Err()
}

func (r *Runtime) correctionOperator(eventID int64, code string) error {
	r.operatorMu.Lock()
	defer r.operatorMu.Unlock()
	if r.Operator != nil {
		_, err := fmt.Fprintf(r.Operator, "Correction operator status: event=%d code=%s.\n", eventID, code)
		return err
	}
	return nil
}

func (r *Runtime) DeliverCorrections(ctx context.Context) error {
	due, err := r.Store.DueCorrectionOutputs(ctx, 100)
	if err != nil {
		return err
	}
	for _, out := range due {
		if err := ctx.Err(); err != nil {
			return err
		}
		if r.Gate == nil || out.ChatID >= 0 || !r.Gate.Allows(out.ChatID) {
			continue
		}
		text := notifications.CorrectionGuidance
		sid := out.Key()
		kind := storage.ClarificationReference
		if out.SourceID != nil {
			source, err := r.Store.Source(ctx, *out.SourceID)
			if err != nil {
				return err
			}
			if source.Key.ChatID != out.ChatID || !r.authorized(source) {
				continue
			}
			sid = sourceID(source.ID)
		}
		switch out.Kind {
		case "confirmation":
			if out.SourceID == nil {
				return ErrRuntime
			}
			snapshot, err := r.Store.EffectiveReceipt(ctx, *out.SourceID)
			if err != nil {
				return err
			}
			text = notifications.EffectiveReceiptText(snapshot, out.EventID)
			kind = storage.CorrectionSummaryReference
		case "clarification":
			if out.Question == nil {
				return ErrRuntime
			}
			text = notifications.CorrectionQuestion(*out.Question)
		case "unresolved":
		default:
			return ErrRuntime
		}
		a := notifications.NewAction(notifications.Action{Kind: notifications.Reply, ChatID: out.ChatID, ChatType: "supergroup", MessageID: out.MessageID, SourceID: sid, Text: text})
		if !a.Valid() {
			return ErrRuntime
		}
		// Persist BEFORE getChat, authorization preflight or sending. Restart,
		// interruption and ambiguous delivery never create another text attempt.
		attempt, err := r.Store.MarkCorrectionOutputAttempted(ctx, out.EventID, r.now())
		if errors.Is(err, storage.ErrNotificationSuppressed) {
			continue
		}
		if err != nil {
			return err
		}
		op, cancel := context.WithTimeout(ctx, outputTimeout)
		result := r.Sender.Send(op, a, r.Gate)
		cancel()
		delivery := deliveryOutcome(result, 0, r.now())
		if result.Status == telegram.OutputSent && result.MessageID > 0 && out.SourceID != nil {
			delivery.SentReference = &storage.SentReference{ChatID: out.ChatID, MessageID: result.MessageID, SourceID: *out.SourceID, Kind: kind}
			delivery.SentAt = result.SentAt
		}
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err = r.Store.RecordCorrectionOutput(cleanup, attempt, delivery, r.now())
		done()
		if err != nil {
			return err
		}
	}
	return nil
}
