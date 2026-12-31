package state

import (
	"testing"
	"time"
)

func TestRecordEvidence(t *testing.T) {
	s := openTestStore(t)
	may := time.Date(2026, 5, 20, 21, 0, 0, 0, time.UTC)
	jun := time.Date(2026, 6, 10, 19, 0, 0, 0, time.UTC)
	if err := s.RecordEvidence("A1", Evidence{CompletedAt: &may}, false); err != nil {
		t.Fatal(err) // no row yet: a no-op, not an error
	}
	if err := s.Upsert(BookState{ASIN: "A1", Status: StatusFinished, PercentComplete: 100}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordEvidence("A1", Evidence{CompletedAt: &may, ResetSeenAt: &jun}, false); err != nil {
		t.Fatal(err)
	}
	// A later Upsert (a sync advancing the state) keeps the evidence.
	if err := s.Upsert(BookState{ASIN: "A1", Status: StatusInProgress, PercentComplete: 5}); err != nil {
		t.Fatal(err)
	}
	// A nil field keeps the stored value.
	if err := s.RecordEvidence("A1", Evidence{LastListenedAt: &jun}, false); err != nil {
		t.Fatal(err)
	}
	bs, _ := s.Get("A1")
	if bs.CompletedAt == nil || !bs.CompletedAt.Equal(may) || bs.ResetSeenAt == nil || !bs.ResetSeenAt.Equal(jun) || bs.LastListenedAt == nil {
		t.Fatalf("evidence = %+v, want completion, reset and last listen kept", bs.Evidence)
	}
	if err := s.RecordEvidence("A1", Evidence{}, true); err != nil {
		t.Fatal(err)
	}
	if bs, _ := s.Get("A1"); bs.ResetSeenAt != nil || bs.CompletedAt == nil {
		t.Errorf("after clearing the reset: %+v, want only the reset cleared", bs.Evidence)
	}
}

func TestHeldActivity(t *testing.T) {
	s := openTestStore(t)
	if err := s.Hold("A1", "first"); err != nil {
		t.Fatal(err)
	}
	if err := s.Hold("A1", "second"); err != nil {
		t.Fatal(err)
	}
	held, err := s.Held()
	if err != nil || len(held) != 1 || held[0].Reason != "second" {
		t.Fatalf("held = %+v, %v; want one with the newer reason", held, err)
	}
	if err := s.Release("A1"); err != nil {
		t.Fatal(err)
	}
	if held, _ := s.Held(); len(held) != 0 {
		t.Errorf("held after release = %+v", held)
	}
}

func TestStartDate(t *testing.T) {
	s := openTestStore(t)
	if _, ok, err := s.StartDate(); ok || err != nil {
		t.Fatalf("unset start date: ok %v, err %v", ok, err)
	}
	want := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	if err := s.SetStartDate(want); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := s.StartDate(); !ok || err != nil || !got.Equal(want) {
		t.Errorf("start date = %v, %v, %v; want %v", got, ok, err, want)
	}
}
