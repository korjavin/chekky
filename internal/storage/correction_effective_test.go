package storage

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/corrections"
	"github.com/korjavin/chekky/internal/currency"
	"github.com/korjavin/chekky/internal/extraction/haiku"
)

var correctionEvidence = InterpretationEvidence{Version: "synthetic-correction-v1", Raw: []byte("synthetic interpretation")}

func correctionBaseline(t *testing.T, s *Store, dir string) (contracts.Source, haiku.Input, ReceiptRecord) {
	t.Helper()
	ctx := context.Background()
	acceptCorrectionSource(t, s, sourceFixture(), 42, false)
	id, in := storedReceiptFixture(t, s, dir)
	a, e := s.BeginReceiptAttempt(ctx, id, "baseline")
	if e != nil {
		t.Fatal(e)
	}
	row2 := strings.Replace(receiptRow, `"ordinal":1`, `"ordinal":2`, 1)
	r, e := s.FinishReceiptAttempt(ctx, a.ID, receiptResultFixture(t, in, `"merchant":"Synthetic shop","date":"2026-06-30","total":"-12.3000","currency":"USD"`, receiptRow+","+row2, true, 200, "end_turn"))
	if e != nil {
		t.Fatal(e)
	}
	source, e := s.Source(ctx, id)
	if e != nil {
		t.Fatal(e)
	}
	n, e := s.EnsureNotification(ctx, NotificationIntent{StableKey: "synthetic-summary", SourceID: id, ResultAttemptID: &a.ID, ChatID: source.Key.ChatID, MessageID: source.Key.MessageID, Kind: TextNotification, Payload: []byte("synthetic summary")})
	if e != nil {
		t.Fatal(e)
	}
	attempt, e := s.MarkAttempted(ctx, n.ID, workNow, workNow.Add(time.Minute))
	if e != nil {
		t.Fatal(e)
	}
	if e = s.RecordOutcome(ctx, attempt, DeliveryOutcome{State: DeliverySent, Reason: DeliveryReasonSent, SentReference: &SentReference{ChatID: source.Key.ChatID, SourceID: id, MessageID: 90, Kind: SummaryReference}}, workNow); e != nil {
		t.Fatal(e)
	}
	return source, in, r
}

func correctionClaim(t *testing.T, s *Store, source contracts.Source, number int64) CorrectionClaim {
	t.Helper()
	m := correctionMessage(source, 77, number, 2*time.Second)
	m.Reply = &MessageKey{source.Key.ChatID, 90}
	event := acceptCorrection(t, s, m)
	claim, e := s.ClaimNextCorrection(context.Background(), workNow, workNow.Add(time.Minute))
	if e != nil || claim == nil || claim.EventID != event.ID {
		t.Fatal("claim", e)
	}
	return *claim
}

func effective(t *testing.T, s *Store, sourceID int64) corrections.Snapshot {
	t.Helper()
	snapshot, e := s.EffectiveReceipt(context.Background(), sourceID)
	if e != nil {
		t.Fatal(e)
	}
	return snapshot
}

func applyCorrection(t *testing.T, s *Store, source contracts.Source, number int64, p corrections.Patch) CorrectionOutcome {
	t.Helper()
	claim := correctionClaim(t, s, source, number)
	snapshot := effective(t, s, source.ID)
	out, e := s.ApplyCorrection(context.Background(), claim, snapshot.Revision, p, correctionEvidence, workNow)
	if e != nil {
		t.Fatal("apply", e)
	}
	return out
}

func TestCorrectionEffectiveClearReprocessReopenAndImmutableEvidence(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	source, in, machine := correctionBaseline(t, s, dir)
	beforeJSON, _ := json.Marshal(machine)
	metadata, metadataErr := s.SourceMetadata(ctx, source.ID)
	initial := effective(t, s, source.ID)
	if initial.Currency == nil || *initial.Currency != "USD" || initial.CurrencyProjection.Provenance != currency.Extracted || initial.SpendProjection.Amount != "12.3000" || !initial.SpendProjection.SignNormalized || len(initial.Items) != 2 || initial.Items[0].ID == initial.Items[1].ID {
		t.Fatal("base projection/duplicate identity")
	}
	applyCorrection(t, s, source, 20, corrections.Patch{Currency: corrections.Field{Present: true}, Category: corrections.Field{Present: true}, Merchant: corrections.Field{Present: true, Value: ptr("Corrected synthetic shop")}})
	for round := 0; round < 3; round++ {
		if round == 1 {
			s.Close()
			s = openTest(t, dir)
		}
		if round == 2 {
			a, e := s.BeginReceiptAttempt(ctx, source.ID, "rerun")
			if e != nil {
				t.Fatal(e)
			}
			row := strings.Replace(receiptRow, "Synthetic apples", "Synthetic rerun", 1)
			if _, e = s.FinishReceiptAttempt(ctx, a.ID, receiptResultFixture(t, in, `"merchant":"Other machine merchant","date":"2026-07-01","total":"44.00","currency":"GBP"`, row, true, 200, "end_turn")); e != nil {
				t.Fatal(e)
			}
		}
		got := effective(t, s, source.ID)
		if got.Currency != nil || !got.Provenance["currency"].Cleared || got.CurrencyProjection != (currency.Effective{Code: "EUR", Provenance: currency.Defaulted}) || got.Category != nil || !got.Provenance["category"].Cleared || *got.Merchant != "Corrected synthetic shop" {
			t.Fatal("user clears/set lost")
		}
		if got.Provenance["currency"].AuthorUserID != 77 || !got.Provenance["currency"].MessageDate.Equal(source.ReceivedAt.Add(2*time.Second)) {
			t.Fatal("original author/time lost")
		}
		if round == 2 && (len(got.Items) != 1 || *got.Items[0].Name != "Synthetic rerun" || *got.Total != "44.00" || *got.Date != "2026-07-01") {
			t.Fatal("header edit froze rows/omitted fields")
		}
	}
	applyCorrection(t, s, source, 21, corrections.Patch{Currency: corrections.Field{Present: true, Value: ptr("CHF")}})
	got := effective(t, s, source.ID)
	if got.Currency == nil || *got.Currency != "CHF" || got.Provenance["currency"].Cleared || got.CurrencyProjection.Provenance != currency.UserSelected || got.Category != nil {
		t.Fatal("new explicit currency/category independence")
	}
	after, e := s.ReceiptResult(ctx, machine.Attempt.ID)
	if e != nil {
		t.Fatal(e)
	}
	afterJSON, _ := json.Marshal(after)
	if string(beforeJSON) != string(afterJSON) {
		t.Fatal("original result/raw/request/hash changed")
	}
	unchanged, e := s.Source(ctx, source.ID)
	if e != nil || !reflect.DeepEqual(source, unchanged) {
		t.Fatal("original/sender/source changed")
	}
	afterMetadata, afterErr := s.SourceMetadata(ctx, source.ID)
	if afterErr != metadataErr || !reflect.DeepEqual(metadata, afterMetadata) {
		t.Fatal("source metadata changed")
	}
}

func TestCorrectionItemsResolveDuplicatesAndFreezeOrderedList(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	source, in, _ := correctionBaseline(t, s, dir)
	base := effective(t, s, source.ID)
	patch := corrections.Patch{Category: corrections.Field{Present: true, Value: ptr("health")}, Items: []corrections.ItemOperation{
		{Kind: "change", ID: base.Items[1].ID, Patch: corrections.ItemPatch{LineTotal: corrections.Field{Present: true, Value: ptr("7.00")}, Quantity: corrections.Field{Present: true}}},
		{Kind: "remove", ID: base.Items[0].ID},
		{Kind: "add", Patch: corrections.ItemPatch{Name: corrections.Field{Present: true, Value: ptr("Synthetic milk")}, LineTotal: corrections.Field{Present: true, Value: ptr("1.99")}, Category: corrections.Field{Present: true, Value: ptr("groceries")}}},
	}}
	applyCorrection(t, s, source, 20, patch)
	changed := effective(t, s, source.ID)
	if len(changed.Items) != 2 || changed.Items[0].ID != base.Items[1].ID || *changed.Items[0].LineTotal != "7.00" || *changed.Items[1].Name != "Synthetic milk" || *changed.Total != "-12.3000" || *changed.Category != "health" {
		t.Fatal("duplicate-ID edit/removal/add/category/total")
	}
	a, e := s.BeginReceiptAttempt(ctx, source.ID, "reordered")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.FinishReceiptAttempt(ctx, a.ID, receiptResultFixture(t, in, `"merchant":"Rerun shop","date":null,"total":"90.00","currency":"GBP"`, strings.Replace(receiptRow, "Synthetic apples", "Other machine item", 1), true, 200, "end_turn")); e != nil {
		t.Fatal(e)
	}
	s.Close()
	s = openTest(t, dir)
	rerun := effective(t, s, source.ID)
	if !reflect.DeepEqual(rerun.Items, changed.Items) || *rerun.Category != "health" || *rerun.Total != "90.00" || *rerun.Merchant != "Rerun shop" {
		t.Fatal("item override/order lost or header frozen")
	}
	applyCorrection(t, s, source, 21, corrections.Patch{Items: []corrections.ItemOperation{{Kind: "remove", ID: rerun.Items[0].ID}, {Kind: "remove", ID: rerun.Items[1].ID}}})
	final := effective(t, s, source.ID)
	if len(final.Items) != 0 || *final.Category != "health" || final.Provenance["items"].Revision != 2 {
		t.Fatal("empty explicit list/category override")
	}
}

func TestCorrectionApplyFencesOverlayAndMachineBindingAndExactlyOnce(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	first := openTest(t, dir)
	source, in, _ := correctionBaseline(t, first, dir)
	base := effective(t, first, source.ID)
	claim := correctionClaim(t, first, source, 20)
	patch := corrections.Patch{Total: corrections.Field{Present: true, Value: ptr("23.40")}}
	// Roll back the revision AND confirmation AND claim completion on failure.
	if _, e := first.db.Exec(`CREATE TRIGGER outcome_fail BEFORE INSERT ON correction_outcomes BEGIN SELECT RAISE(ABORT,'synthetic'); END`); e != nil {
		t.Fatal(e)
	}
	if _, e := first.ApplyCorrection(ctx, claim, base.Revision, patch, correctionEvidence, workNow); e != ErrLedger {
		t.Fatal("partial apply", e)
	}
	if got := effective(t, first, source.ID); got.Revision.Overlay != 0 || *got.Total != "-12.3000" {
		t.Fatal("revision survived failed confirmation")
	}
	if _, e := first.db.Exec(`DROP TRIGGER outcome_fail`); e != nil {
		t.Fatal(e)
	}
	second := openTest(t, dir)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	outcomes := make(chan CorrectionOutcome, 2)
	for _, s := range []*Store{first, second} {
		wg.Add(1)
		go func(s *Store) {
			defer wg.Done()
			o, e := s.ApplyCorrection(ctx, claim, base.Revision, patch, correctionEvidence, workNow)
			errs <- e
			outcomes <- o
		}(s)
	}
	wg.Wait()
	close(errs)
	close(outcomes)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	var key string
	for o := range outcomes {
		if key != "" && key != o.Key() {
			t.Fatal("duplicate output identity")
		}
		key = o.Key()
	}
	if got := effective(t, first, source.ID); got.Revision.Overlay != 1 {
		t.Fatal("duplicate appended revision")
	}
	next := correctionClaim(t, first, source, 21)
	if _, e := first.ApplyCorrection(ctx, next, base.Revision, patch, correctionEvidence, workNow); e != corrections.ErrConflict {
		t.Fatal("stale overlay accepted", e)
	}
	current := effective(t, first, source.ID)
	a, e := first.BeginReceiptAttempt(ctx, source.ID, "rerun-fence")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = first.FinishReceiptAttempt(ctx, a.ID, receiptResultFixture(t, in, receiptNulls, receiptRow, true, 200, "end_turn")); e != nil {
		t.Fatal(e)
	}
	if _, e = first.ApplyCorrection(ctx, next, current.Revision, patch, correctionEvidence, workNow); e != corrections.ErrConflict {
		t.Fatal("stale machine accepted", e)
	}
	current = effective(t, first, source.ID)
	if _, e = first.ApplyCorrection(ctx, next, current.Revision, patch, correctionEvidence, workNow); e != nil {
		t.Fatal(e)
	}
	var revisions, confirmations int
	_ = first.db.QueryRow(`SELECT count(*) FROM correction_revisions`).Scan(&revisions)
	_ = first.db.QueryRow(`SELECT count(*) FROM correction_outcomes WHERE kind='confirmation'`).Scan(&confirmations)
	if revisions != 2 || confirmations != 2 {
		t.Fatal("apply/outcome count")
	}
}

func TestCorrectionInvalidPatchHasNoPartialRevisionAndAllHeaderClearsPersist(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	source, in, _ := correctionBaseline(t, s, dir)
	claim := correctionClaim(t, s, source, 20)
	snapshot := effective(t, s, source.ID)
	for _, p := range []corrections.Patch{
		{Merchant: corrections.Field{Present: true, Value: ptr("Must not partially apply")}, Total: corrections.Field{Present: true, Value: ptr("1e2")}},
		{Items: []corrections.ItemOperation{{Kind: "remove", ID: "m:999999:1"}}},
		{Items: []corrections.ItemOperation{{Kind: "remove", ID: "index-1"}}},
	} {
		if _, e := s.ApplyCorrection(ctx, claim, snapshot.Revision, p, correctionEvidence, workNow); e != corrections.ErrInvalid {
			t.Fatal("invalid patch accepted", e)
		}
		if current := effective(t, s, source.ID); current.Revision != snapshot.Revision || *current.Merchant != *snapshot.Merchant {
			t.Fatal("partial invalid patch")
		}
	}
	p := corrections.Patch{Merchant: corrections.Field{Present: true}, Date: corrections.Field{Present: true}, Total: corrections.Field{Present: true}}
	if _, e := s.ApplyCorrection(ctx, claim, snapshot.Revision, p, correctionEvidence, workNow); e != nil {
		t.Fatal(e)
	}
	a, e := s.BeginReceiptAttempt(ctx, source.ID, "header-clears-rerun")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.FinishReceiptAttempt(ctx, a.ID, receiptResultFixture(t, in, `"merchant":"New machine","date":"2026-07-02","total":"400.00","currency":"GBP"`, receiptRow, true, 200, "end_turn")); e != nil {
		t.Fatal(e)
	}
	s.Close()
	s = openTest(t, dir)
	current := effective(t, s, source.ID)
	if current.Merchant != nil || current.Date != nil || current.Total != nil || current.SpendProjection != nil || !current.Provenance["merchant"].Cleared || !current.Provenance["date"].Cleared || !current.Provenance["total"].Cleared || *current.Currency != "GBP" {
		t.Fatal("header clears or omitted currency lost")
	}
	execReject(t, s, `UPDATE correction_revisions SET raw_interpretation=x'01'`)
	execReject(t, s, `DELETE FROM correction_revisions`)
	execReject(t, s, `INSERT OR REPLACE INTO correction_revisions SELECT * FROM correction_revisions`)
	execReject(t, s, `INSERT OR REPLACE INTO correction_outcomes SELECT * FROM correction_outcomes`)
}
