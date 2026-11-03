package storage

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/corrections"
)

func acceptCorrectionSource(t *testing.T, s *Store, source contracts.Source, user int64, ambiguous bool) int64 {
	t.Helper()
	m := contracts.CaptureSourceMetadata(&contracts.UserSnapshot{ID: ptr(user)}, nil, nil)
	offset, e := s.TelegramOffset(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	if e = s.AcceptTelegramWithEligibility(context.Background(), offset, source.UpdateID+1, &source, "supergroup", nil, &m, SourceEligibility{Ambiguous: ambiguous}); e != nil {
		t.Fatal(e)
	}
	saved, e := s.SourceByKey(context.Background(), source.Key)
	if e != nil {
		t.Fatal(e)
	}
	return saved.ID
}

func correctionMessage(source contracts.Source, user, number int64, delta time.Duration) HumanMessage {
	return HumanMessage{ChatID: source.Key.ChatID, MessageID: number, UpdateID: 1000 + number, AuthorUserID: user, ChatType: "supergroup", Date: source.ReceivedAt.Add(delta), Text: "synthetic correction"}
}

func acceptCorrection(t *testing.T, s *Store, m HumanMessage) CorrectionEvent {
	t.Helper()
	offset, e := s.TelegramOffset(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	event, e := s.AcceptCorrectionMessage(context.Background(), offset, m.UpdateID+1, m)
	if e != nil || event == nil {
		t.Fatal("accept correction", e)
	}
	return *event
}

func TestCorrectionIntakeWindowSenderAndReopen(t *testing.T) {
	for _, delta := range []int{-1, 0, 600, 601} {
		t.Run(fmt.Sprint(delta), func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			s := openTest(t, dir)
			source := sourceFixture()
			source.MediaGroupID = nil
			id := acceptCorrectionSource(t, s, source, 42, false)
			s.Close()
			s = openTest(t, dir)
			other := acceptCorrection(t, s, correctionMessage(source, 43, 20, time.Second))
			if other.SourceID != nil || other.Resolution != "unresolved" {
				t.Fatal("other human stole slot")
			}
			own := acceptCorrection(t, s, correctionMessage(source, 42, 21, time.Duration(delta)*time.Second))
			valid := delta >= 0 && delta <= 600
			if valid && (own.SourceID == nil || *own.SourceID != id || own.Resolution != "next") {
				t.Fatal("valid boundary lost")
			}
			if !valid && (own.SourceID != nil || own.Resolution != "expired") {
				t.Fatal("invalid boundary accepted")
			}
			again := acceptCorrection(t, s, correctionMessage(source, 42, 22, 2*time.Second))
			if again.SourceID != nil {
				t.Fatal("slot consumed twice")
			}
			offset, _ := s.TelegramOffset(ctx)
			if offset != again.Message.UpdateID+1 {
				t.Fatal("cursor not committed")
			}
		})
	}
}

func TestCorrectionIntakeDuplicateRollbackAndSlotReplacement(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	first := sourceFixture()
	first.MediaGroupID = nil
	acceptCorrectionSource(t, s, first, 42, false)
	m := correctionMessage(first, 42, 20, time.Second)
	offset, _ := s.TelegramOffset(ctx)
	// Fail after slot consumption/event insertion but before cursor commit.
	if _, e := s.db.Exec(`CREATE TRIGGER cursor_fail BEFORE UPDATE ON telegram_cursor BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`); e != nil {
		t.Fatal(e)
	}
	if _, e := s.AcceptCorrectionMessage(ctx, offset, m.UpdateID+1, m); e != ErrLedger {
		t.Fatal("failed commit escaped", e)
	}
	var count int
	_ = s.db.QueryRow(`SELECT count(*) FROM correction_events`).Scan(&count)
	if count != 0 {
		t.Fatal("event survived rollback")
	}
	got, _ := s.TelegramOffset(ctx)
	if got != offset {
		t.Fatal("cursor advanced without event")
	}
	if _, e := s.db.Exec(`DROP TRIGGER cursor_fail`); e != nil {
		t.Fatal(e)
	}
	one := acceptCorrection(t, s, m)
	newer := first
	newer.Key.MessageID = 30
	newer.UpdateID = 103
	newer.Kind = "document"
	newer.MIMEType = ptr("application/pdf")
	newer.ReceivedAt = first.ReceivedAt.Add(10 * time.Second)
	id := acceptCorrectionSource(t, s, newer, 42, false)
	duplicate := acceptCorrection(t, s, m)
	if duplicate.ID != one.ID || !reflect.DeepEqual(duplicate.SourceID, one.SourceID) {
		t.Fatal("dedup lost")
	}
	s.Close()
	s = openTest(t, dir)
	two := acceptCorrection(t, s, correctionMessage(newer, 42, 40, time.Second))
	if two.SourceID == nil || *two.SourceID != id {
		t.Fatal("duplicate consumed replacement")
	}
	// Re-delivery of an accepted attachment must not rearm a consumed source.
	acceptCorrectionSource(t, s, newer, 42, false)
	if again := acceptCorrection(t, s, correctionMessage(newer, 42, 41, 2*time.Second)); again.SourceID != nil {
		t.Fatal("source replay rearmed slot")
	}
	m.Text = "changed synthetic text"
	offset, _ = s.TelegramOffset(ctx)
	if _, e := s.AcceptCorrectionMessage(ctx, offset, m.UpdateID+1, m); e != corrections.ErrConflict {
		t.Fatal("identity mutation accepted", e)
	}
}

func TestCorrectionIntakeAlbumChatterNonTextAndFakeSender(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"album", "explicit_ambiguous", "chatter", "nontext", "sender_chat"} {
		t.Run(mode, func(t *testing.T) {
			s := openTest(t, t.TempDir())
			source := sourceFixture()
			if mode != "album" {
				source.MediaGroupID = nil
			}
			if mode == "sender_chat" {
				m := contracts.CaptureSourceMetadata(&contracts.UserSnapshot{ID: ptr(int64(42))}, &contracts.ChatSnapshot{ID: ptr(int64(-999)), Type: "channel"}, nil)
				if e := s.AcceptTelegramWithEligibility(ctx, 0, 102, &source, "supergroup", nil, &m, SourceEligibility{}); e != nil {
					t.Fatal(e)
				}
			} else {
				acceptCorrectionSource(t, s, source, 42, mode == "explicit_ambiguous")
			}
			if mode == "album" {
				second := source
				second.Key.MessageID = 2
				second.UpdateID = 102
				acceptCorrectionSource(t, s, second, 42, false)
			}
			m := correctionMessage(source, 42, 20, time.Second)
			if mode == "nontext" {
				m.Text = ""
				offset, _ := s.TelegramOffset(ctx)
				if event, e := s.AcceptCorrectionMessage(ctx, offset, m.UpdateID+1, m); e != nil || event != nil {
					t.Fatal("nontext intake", e)
				}
				// A non-text retry cannot consume a newly registered source.
				newer := source
				newer.Key.MessageID = 30
				newer.UpdateID = 103
				id := acceptCorrectionSource(t, s, newer, 42, false)
				offset, _ = s.TelegramOffset(ctx)
				if _, e := s.AcceptCorrectionMessage(ctx, offset, m.UpdateID+1, m); e != nil {
					t.Fatal(e)
				}
				if next := acceptCorrection(t, s, correctionMessage(source, 42, 40, 2*time.Second)); next.SourceID == nil || *next.SourceID != id {
					t.Fatal("nontext replay consumed new slot")
				}
				return
			}
			event := acceptCorrection(t, s, m)
			if mode == "album" || mode == "explicit_ambiguous" {
				if event.SourceID != nil || event.Resolution != "ambiguous" {
					t.Fatal("album guessed a source")
				}
			}
			if mode == "sender_chat" && event.SourceID != nil {
				t.Fatal("compatibility fake eligible")
			}
			if mode == "chatter" {
				if event.SourceID == nil {
					t.Fatal("chatter did not consume candidate")
				}
				if next := acceptCorrection(t, s, correctionMessage(source, 42, 21, 2*time.Second)); next.SourceID != nil {
					t.Fatal("chatter retained slot")
				}
			}
		})
	}
}

func TestCorrectionIntakeReplyBindingAndInputBounds(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, t.TempDir())
	source := sourceFixture()
	source.MediaGroupID = nil
	id := acceptCorrectionSource(t, s, source, 42, false)
	// Fixture uses the internal confirmed-reference transaction; public writes
	// are only successful output completion, tested separately below.
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = recordSentReference(ctx, tx, SentReference{ChatID: source.Key.ChatID, MessageID: 90, SourceID: id, Kind: SummaryReference}); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	m := correctionMessage(source, 43, 20, 24*time.Hour)
	m.Reply = &MessageKey{source.Key.ChatID, 90}
	if event := acceptCorrection(t, s, m); event.SourceID == nil || *event.SourceID != id || event.Resolution != "reply" {
		t.Fatal("any-member reply/time limit")
	}
	for n, key := range []MessageKey{{source.Key.ChatID, 91}, {source.Key.ChatID - 1, 90}} {
		newer := source
		newer.Key.MessageID = int64(30 + n)
		newer.UpdateID = int64(200 + n)
		acceptCorrectionSource(t, s, newer, 42, false)
		m = correctionMessage(source, 42, int64(50+n), time.Second)
		m.Reply = &key
		if event := acceptCorrection(t, s, m); event.SourceID != nil || event.Resolution != "invalid_reply" {
			t.Fatal("invalid reply fell back")
		}
		if event := acceptCorrection(t, s, correctionMessage(source, 42, int64(60+n), time.Second)); event.SourceID != nil {
			t.Fatal("reply didn't consume own next message")
		}
	}
	base := correctionMessage(source, 42, 80, time.Second)
	for _, change := range []func(*HumanMessage){func(m *HumanMessage) { m.Text = strings.Repeat("x", corrections.MaxTextBytes+1) }, func(m *HumanMessage) { m.AuthorUserID = 0 }, func(m *HumanMessage) { m.SenderChat = true }, func(m *HumanMessage) { m.ChatType = "private" }, func(m *HumanMessage) { m.ChatID = 123 }, func(m *HumanMessage) { m.Date = time.Time{} }, func(m *HumanMessage) { m.Text = string([]byte{0xff}) }} {
		m := base
		change(&m)
		offset, _ := s.TelegramOffset(ctx)
		if _, e = s.AcceptCorrectionMessage(ctx, offset, m.UpdateID+1, m); e != corrections.ErrInvalid {
			t.Fatal("invalid intake persisted", e)
		}
	}
	base.Text = strings.Repeat("x", corrections.MaxTextBytes)
	acceptCorrection(t, s, base)
	tx, e = s.db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = recordSentReference(ctx, tx, SentReference{ChatID: source.Key.ChatID - 1, MessageID: 90, SourceID: id, Kind: SummaryReference}); e != corrections.ErrInvalid {
		t.Fatal("foreign source/chat mapping", e)
	}
	tx.Rollback()
}
