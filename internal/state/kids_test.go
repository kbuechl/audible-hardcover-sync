package state

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestSeeReviewBook_KidsSharedFollowsAudible(t *testing.T) {
	s := openTestStore(t)
	if err := s.SeeReviewBook(ReviewBook{ASIN: "K1", Title: "Kid book", Status: StatusInProgress, KidsShared: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDecision([]string{"K1"}, DecisionSync); err != nil {
		t.Fatal(err)
	}
	if b := mustReview(t, s, "K1"); !b.KidsShared || b.Decision != DecisionSync {
		t.Fatalf("row = %+v, want KidsShared and the Sync decision kept", b)
	}
	// Unshared on Audible: the flag clears, the decision stays.
	if err := s.SeeReviewBook(ReviewBook{ASIN: "K1", Title: "Kid book", Status: StatusInProgress}); err != nil {
		t.Fatal(err)
	}
	if b := mustReview(t, s, "K1"); b.KidsShared || b.Decision != DecisionSync {
		t.Fatalf("row = %+v, want KidsShared cleared and Sync kept", b)
	}
}

func TestStore_Open_AddsKidsSharedToExistingReviewBooks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// review_books as it existed before kids_shared was added.
	if _, err := db.Exec(`CREATE TABLE review_books (
		asin TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '', author TEXT NOT NULL DEFAULT '',
		cover_url TEXT NOT NULL DEFAULT '', shared INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL,
		percent_complete REAL NOT NULL DEFAULT 0, decision TEXT NOT NULL DEFAULT '',
		notified INTEGER NOT NULL DEFAULT 0, first_seen TEXT NOT NULL);
		INSERT INTO review_books (asin, status, decision, first_seen) VALUES ('OLD', 'finished', 'sync', '2026-01-01T00:00:00Z');`); err != nil {
		t.Fatalf("seed old schema: %v", err)
	}
	db.Close()

	for i := 0; i < 2; i++ { // second open must not fail on the existing column
		s, err := Open(path)
		if err != nil {
			t.Fatalf("Open() #%d error = %v", i+1, err)
		}
		got, err := s.ReviewBook("OLD")
		s.Close()
		if err != nil || got == nil || got.KidsShared || got.Decision != DecisionSync {
			t.Fatalf("ReviewBook(OLD) = %+v, %v; want the old row, not kids-shared", got, err)
		}
	}
}
