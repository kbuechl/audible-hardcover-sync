package sync

import (
	"context"
	"testing"
	"time"

	"github.com/kbuechl/audible-hardcover-sync/internal/audible"
	"github.com/kbuechl/audible-hardcover-sync/internal/hardcover"
	"github.com/kbuechl/audible-hardcover-sync/internal/state"
)

var allModes = []string{ModeAll, ModeSkipShared, ModeConfirmShared, ModeConfirmAll}

func runPolicy(t *testing.T, p Policy, items []audible.LibraryItem, fh *fakeHardcover, store *state.Store) Result {
	t.Helper()
	res, err := Run(context.Background(), Deps{
		Audible: &fakeAudible{items: items}, Hardcover: fh, Store: store, Notifier: &fakeNotifier{},
		MatchConfidence: 0.95, SyncMode: p.Mode, AskKids: p.AskKids,
	})
	if err != nil {
		t.Fatalf("Run(%+v) error = %v", p, err)
	}
	return res
}

func TestAllowed_AskKids(t *testing.T) {
	kids := audible.LibraryItem{ASIN: "K", KidsShared: true}
	for _, mode := range allModes {
		ask := Policy{Mode: mode, AskKids: true}
		if allowed(ask, kids, nil) || allowed(ask, kids, &state.ReviewBook{}) {
			t.Errorf("%s: undecided kids-profile book allowed while asking", mode)
		}
		if !allowed(ask, kids, &state.ReviewBook{Decision: state.DecisionSync}) {
			t.Errorf("%s: kids-profile book chosen to sync was refused", mode)
		}
		if allowed(ask, kids, &state.ReviewBook{Decision: state.DecisionNotWanted}) {
			t.Errorf("%s: Not wanted kids-profile book allowed", mode)
		}
		// Unticked, a kids-profile book is like any other book.
		off := Policy{Mode: mode}
		if got, want := allowed(off, kids, nil), allowed(off, audible.LibraryItem{ASIN: "K"}, nil); got != want {
			t.Errorf("%s, not asking: allowed = %v, want %v as for any book", mode, got, want)
		}
	}
}

func TestPolicyWaiting(t *testing.T) {
	for _, mode := range allModes {
		for _, shared := range []bool{false, true} {
			base := Held(mode, shared, state.DecisionNone)
			b := state.ReviewBook{ASIN: "K", Shared: shared, KidsShared: true}
			if !(Policy{Mode: mode, AskKids: true}).Waiting(b) {
				t.Errorf("%s shared=%v: undecided kids-profile book not waiting while asking", mode, shared)
			}
			if got := (Policy{Mode: mode}).Waiting(b); got != base {
				t.Errorf("%s shared=%v, not asking: Waiting = %v, want Held's %v", mode, shared, got, base)
			}
			b.Decision = state.DecisionSync
			if (Policy{Mode: mode, AskKids: true}).Waiting(b) {
				t.Errorf("%s shared=%v: decided kids-profile book still waiting", mode, shared)
			}
		}
	}
}

func TestRun_AskKidsHoldsNewBook(t *testing.T) {
	fh := newFakeHardcover()
	fh.byASIN = map[string]int64{"K1": 777, "A1": 888}
	store := newTestStore(t)
	items := []audible.LibraryItem{
		{ASIN: "K1", Title: "Kid book", IsFinished: true, PercentComplete: 100, KidsShared: true},
		{ASIN: "A1", Title: "Own book", IsFinished: true, PercentComplete: 100},
	}
	res := runPolicy(t, Policy{Mode: ModeAll, AskKids: true}, items, fh, store)
	if res.Waiting != 1 || res.KidsShared != 1 || res.Synced != 1 {
		t.Errorf("Result = %+v, want Waiting 1 KidsShared 1 Synced 1", res)
	}
	if _, ok := fh.inserted[777]; ok {
		t.Error("kids-profile book was written while waiting")
	}
	if bs, _ := store.Get("K1"); bs != nil {
		t.Errorf("waiting book got sync state %+v", bs)
	}
	rb, _ := store.ReviewBook("K1")
	if rb == nil || !rb.KidsShared || rb.Decision != state.DecisionNone {
		t.Fatalf("review row = %+v, want kids-shared and undecided", rb)
	}

	// Chosen on the Review page: the next sync writes it.
	if err := store.SetDecision([]string{"K1"}, state.DecisionSync); err != nil {
		t.Fatal(err)
	}
	res = runPolicy(t, Policy{Mode: ModeAll, AskKids: true}, items, fh, store)
	if _, ok := fh.inserted[777]; !ok || res.Waiting != 0 {
		t.Errorf("Result = %+v inserted %v, want the chosen book synced", res, fh.inserted)
	}
}

func TestRun_NotAskingSyncsKidsBooks(t *testing.T) {
	fh := newFakeHardcover()
	fh.byASIN = map[string]int64{"K1": 777}
	store := newTestStore(t)
	items := []audible.LibraryItem{{ASIN: "K1", IsFinished: true, PercentComplete: 100, KidsShared: true}}
	res := runPolicy(t, Policy{Mode: ModeAll}, items, fh, store)
	if res.Synced != 1 || res.Waiting != 0 || res.KidsShared != 0 {
		t.Errorf("Result = %+v, want Synced 1", res)
	}
}

func TestRun_AskKidsLeavesDecidedBookAlone(t *testing.T) {
	// Not wanted: no writes, and nothing already on Hardcover is removed.
	fh := newFakeHardcover()
	fh.byASIN = map[string]int64{"K1": 777}
	fh.userBooks[777] = hardcover.UserBook{ID: 50, StatusID: hardcover.StatusCurrentlyReading}
	store := newTestStore(t)
	if err := store.SeeReviewBook(state.ReviewBook{ASIN: "K1", Status: state.StatusInProgress}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetDecision([]string{"K1"}, state.DecisionNotWanted); err != nil {
		t.Fatal(err)
	}
	items := []audible.LibraryItem{{ASIN: "K1", PercentComplete: 60, RuntimeSeconds: 3600, KidsShared: true}}
	res := runPolicy(t, Policy{Mode: ModeAll, AskKids: true}, items, fh, store)
	if res.Skipped != 1 || res.Waiting != 0 {
		t.Errorf("Result = %+v, want Skipped 1", res)
	}
	if len(fh.inserted) != 0 || len(fh.progress) != 0 || len(fh.statusUpdates) != 0 {
		t.Errorf("wrote to Hardcover: inserted %v progress %v status %v", fh.inserted, fh.progress, fh.statusUpdates)
	}
	if _, ok := fh.userBooks[777]; !ok {
		t.Error("existing Hardcover entry was removed")
	}
}

func TestNotifyWaiting_CountsKidsBooks(t *testing.T) {
	store := newTestStore(t)
	for _, b := range []state.ReviewBook{
		{ASIN: "K1", Status: state.StatusFinished, KidsShared: true},
		{ASIN: "A1", Status: state.StatusFinished},
	} {
		if err := store.SeeReviewBook(b); err != nil {
			t.Fatal(err)
		}
	}
	n := &reviewNotifier{}
	if err := NotifyWaiting(context.Background(), store, n, Policy{Mode: ModeAll, AskKids: true}, "after_sync", time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(n.counts) != 1 || n.counts[0] != 1 {
		t.Errorf("review messages = %v, want one for 1 book", n.counts)
	}
}
