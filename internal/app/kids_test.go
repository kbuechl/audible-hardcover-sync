package app

import (
	"strings"
	"testing"

	"github.com/kbuechl/audible-hardcover-sync/internal/state"
)

func TestPreferences_AskKids(t *testing.T) {
	a := newTestApp(t, nil)
	if p, err := a.Preferences(); err != nil || p.AskKids != "off" {
		t.Fatalf("default = %+v, %v; want askKids off", p, err)
	}
	base := state.Preferences{SyncInterval: "30m", MatchConfidence: "strict"}
	bad := base
	bad.AskKids = "maybe"
	if err := a.SavePreferences(bad); err == nil || !strings.Contains(err.Error(), "isn't one of the offered choices") {
		t.Errorf("SavePreferences(askKids maybe) error = %v", err)
	}
	on := base
	on.AskKids = "on"
	if err := a.SavePreferences(on); err != nil {
		t.Fatal(err)
	}
	p, _ := a.Preferences()
	if p.AskKids != "on" || !policyOf(p).AskKids {
		t.Errorf("askKids = %q, policy %+v; want on", p.AskKids, policyOf(p))
	}
}

func TestReviewWaiting_KidsBooks(t *testing.T) {
	a := newTestApp(t, nil)
	if err := a.store.SeeReviewBook(state.ReviewBook{ASIN: "K1", Title: "Kid", Status: state.StatusFinished, KidsShared: true}); err != nil {
		t.Fatal(err)
	}
	if err := a.SavePreferences(state.Preferences{SyncInterval: "30m", MatchConfidence: "strict", SyncMode: "all"}); err != nil {
		t.Fatal(err)
	}
	if n, _ := a.WaitingCount(); n != 0 {
		t.Errorf("waiting = %d with the box unticked, want 0", n)
	}
	if err := a.SavePreferences(state.Preferences{SyncInterval: "30m", MatchConfidence: "strict", SyncMode: "all", AskKids: "on"}); err != nil {
		t.Fatal(err)
	}
	items, err := a.ReviewBooks(ReviewWaiting, "")
	if err != nil || len(items) != 1 || !items[0].KidsShared {
		t.Errorf("waiting = %+v, %v; want the kids-profile book", items, err)
	}
	hidden, err := a.HiddenFromMatches([]string{"K1"})
	if err != nil || !hidden["K1"] {
		t.Errorf("HiddenFromMatches = %v, %v; want K1 hidden while it waits", hidden, err)
	}
}
