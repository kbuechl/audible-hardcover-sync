package sync

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kbuechl/audible-hardcover-sync/internal/audible"
	"github.com/kbuechl/audible-hardcover-sync/internal/hardcover"
	"github.com/kbuechl/audible-hardcover-sync/internal/state"
)

var finishedNow = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

// queuedSlugs lists the slugs waiting to be messaged about.
func queuedSlugs(t *testing.T, store *state.Store) []string {
	t.Helper()
	books, err := store.FinishedQueue()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, b := range books {
		out = append(out, b.Slug)
	}
	return out
}

func runFinished(t *testing.T, fh *fakeHardcover, store *state.Store, n Notifier, on bool, items ...audible.LibraryItem) error {
	t.Helper()
	now = func() time.Time { return finishedNow }
	t.Cleanup(func() { now = time.Now })
	fh.byASIN = map[string]int64{"A1": 777, "A2": 778}
	_, err := Run(context.Background(), Deps{Audible: &fakeAudible{items: items}, Hardcover: fh, Store: store, Notifier: n, FinishedNotify: on})
	return err
}

func finishedItem(daysAgo int) audible.LibraryItem {
	at := finishedNow.AddDate(0, 0, -daysAgo)
	return audible.LibraryItem{ASIN: "A1", Title: "Emma", IsFinished: true, PercentComplete: 100, FinishedAt: &at}
}

func TestRun_QueuesFinishedBooks(t *testing.T) {
	entry := func(statusID int) *hardcover.UserBook {
		ub := &hardcover.UserBook{ID: 200, BookID: 777, StatusID: statusID, Slug: "emma"}
		if statusID == hardcover.StatusCurrentlyReading {
			// The open read started before the finish, so it is the one
			// the finish closes.
			started := finishedNow.AddDate(0, 0, -30)
			ub.OpenReads = []hardcover.Read{{ID: 450, StartedAt: &started}}
		}
		return ub
	}
	rated, noSlug := entry(hardcover.StatusCurrentlyReading), entry(hardcover.StatusCurrentlyReading)
	rated.Rated, noSlug.Slug = true, ""
	undated := finishedItem(1)
	undated.FinishedAt = nil
	audibleRated := finishedItem(1)
	audibleRated.Rating = intPtr(4)
	listening := audible.LibraryItem{ASIN: "A1", PercentComplete: 50, RuntimeSeconds: 10000}
	inProgress := &state.BookState{ASIN: "A1", Status: state.StatusInProgress, PercentComplete: 50, HardcoverBookID: int64Ptr(777)}
	relisten := &state.BookState{ASIN: "A1", Status: state.StatusInProgress, PercentComplete: 50, HardcoverBookID: int64Ptr(777), RelistenReadID: int64Ptr(450)}

	tests := []struct {
		name     string
		item     audible.LibraryItem
		existing *hardcover.UserBook
		prior    *state.BookState
		setup    func(*fakeHardcover)
		want     bool
	}{
		{name: "inserted as Read", item: finishedItem(1), want: true},
		{name: "moved up from Want to Read", item: finishedItem(1), existing: entry(hardcover.StatusWantToRead), want: true},
		{name: "moved from Currently Reading", item: finishedItem(1), existing: entry(hardcover.StatusCurrentlyReading), want: true},
		{name: "re-listen finished", item: finishedItem(1), existing: entry(hardcover.StatusRead), prior: relisten,
			setup: func(f *fakeHardcover) {
				f.reads[450] = &fakeRead{userBookID: 200, startedAt: finishedNow.AddDate(0, 0, -30)}
			}, want: true},
		{name: "re-listen closed elsewhere", item: finishedItem(1), existing: entry(hardcover.StatusRead), prior: relisten},
		{name: "already Read", item: finishedItem(1), existing: entry(hardcover.StatusRead)},
		{name: "Did Not Finish", item: finishedItem(1), existing: entry(hardcover.StatusDidNotFinish)},
		{name: "still listening", item: listening},
		{name: "write failed", item: finishedItem(1), setup: func(f *fakeHardcover) { f.upsertErr = errors.New("down") }},
		{name: "finished 7 days ago", item: finishedItem(7), want: true},
		{name: "finished 8 days ago", item: finishedItem(8)},
		{name: "old finish of an in-progress book", item: finishedItem(8), existing: entry(hardcover.StatusCurrentlyReading), prior: inProgress},
		// No finish time: which read it closes is unknown, so it is held.
		{name: "no date, was in progress", item: undated, existing: entry(hardcover.StatusCurrentlyReading), prior: inProgress},
		{name: "no date, not seen before", item: undated},
		{name: "rated on Hardcover", item: finishedItem(1), existing: rated},
		{name: "Audible rating sent with the insert", item: audibleRated},
		{name: "Audible rating sent with the promotion", item: audibleRated, existing: entry(hardcover.StatusWantToRead)},
		{name: "Audible rating not sent", item: audibleRated, existing: entry(hardcover.StatusCurrentlyReading), want: true},
		{name: "no slug", item: finishedItem(1), existing: noSlug},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fh, store := newFakeHardcover(), newTestStore(t)
			fh.slug = "emma"
			if tt.existing != nil {
				fh.userBooks[777] = *tt.existing
			}
			if tt.setup != nil {
				tt.setup(fh)
			}
			if tt.prior != nil {
				if err := store.Upsert(*tt.prior); err != nil {
					t.Fatal(err)
				}
			}
			if err := runFinished(t, fh, store, &fakeNotifier{}, true, tt.item); err != nil {
				t.Fatal(err)
			}
			if got := queuedSlugs(t, store); (len(got) == 1) != tt.want {
				t.Errorf("queued = %v, want queued %v", got, tt.want)
			}
		})
	}
}

// With the setting off or nowhere to send, nothing is queued and anything
// left from before is dropped.
func TestRun_FinishedQueueClearedWhenOff(t *testing.T) {
	for name, tt := range map[string]struct {
		n  Notifier
		on bool
	}{
		"setting off": {&fakeNotifier{}, false},
		"no service":  {&reviewNotifier{unconfigured: true}, true},
	} {
		t.Run(name, func(t *testing.T) {
			fh, store := newFakeHardcover(), newTestStore(t)
			fh.slug = "emma"
			if err := store.SetFinishedQueue([]state.FinishedBook{{Slug: "old", QueuedAt: finishedNow}}); err != nil {
				t.Fatal(err)
			}
			if err := runFinished(t, fh, store, tt.n, tt.on, finishedItem(1)); err != nil {
				t.Fatal(err)
			}
			if got := queuedSlugs(t, store); len(got) != 0 {
				t.Errorf("queued = %v, want none", got)
			}
		})
	}
}

// A sync cut short by the daily quota keeps what it already queued.
func TestRun_FinishedQueueSurvivesQuotaAbort(t *testing.T) {
	fh, store := newFakeHardcover(), newTestStore(t)
	fh.slug = "emma"
	fh.searchErr = hardcover.ErrDailyQuotaExhausted
	err := runFinished(t, fh, store, &fakeNotifier{}, true, finishedItem(1), audible.LibraryItem{ASIN: "UNKNOWN", Title: "X", PercentComplete: 5})
	if !errors.Is(err, hardcover.ErrDailyQuotaExhausted) {
		t.Fatalf("Run() error = %v, want quota", err)
	}
	if got := queuedSlugs(t, store); fmt.Sprint(got) != "[emma]" {
		t.Errorf("queued = %v, want [emma]", got)
	}
}

func TestQueueFinished_SameBookOnce(t *testing.T) {
	store := newTestStore(t)
	for _, b := range []state.FinishedBook{{ASIN: "A1", Slug: "emma"}, {ASIN: "A2", Slug: "dune"}, {ASIN: "A3", Slug: "emma"}} {
		if err := addFinished(store, b); err != nil {
			t.Fatal(err)
		}
	}
	if got := queuedSlugs(t, store); fmt.Sprint(got) != "[dune emma]" {
		t.Errorf("queued = %v, want [dune emma]", got)
	}
}

func TestNotifyFinished(t *testing.T) {
	fresh := state.FinishedBook{ASIN: "A1", Title: "Emma", Slug: "emma", QueuedAt: finishedNow.Add(-time.Hour)}
	stale := state.FinishedBook{ASIN: "A2", Title: "Dune", Slug: "dune", QueuedAt: finishedNow.AddDate(0, 0, -8)}
	tests := []struct {
		name      string
		queue     []state.FinishedBook
		on        bool
		notWanted bool
		sendErr   error
		wantSent  string
		wantLeft  string
	}{
		{"sends once and drops stale books", []state.FinishedBook{fresh, stale}, true, false, nil, "[emma]", "[]"},
		{"only stale books: no message", []state.FinishedBook{stale}, true, false, nil, "[]", "[]"},
		{"failed send is kept for the next sync", []state.FinishedBook{fresh, stale}, true, false, errors.New("down"), "[]", "[emma]"},
		{"turned off during the sync", []state.FinishedBook{fresh}, false, false, nil, "[]", "[]"},
		{"Not wanted since", []state.FinishedBook{fresh}, true, true, nil, "[]", "[]"},
		{"nothing queued", nil, true, false, nil, "[]", "[]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, n := newTestStore(t), &fakeNotifier{finishedErr: tt.sendErr}
			seedWaiting(t, store, "A1")
			if tt.notWanted {
				if err := store.SetDecision([]string{"A1"}, state.DecisionNotWanted); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.SetFinishedQueue(tt.queue); err != nil {
				t.Fatal(err)
			}
			for range 2 { // the second run must not repeat a sent message
				if err := NotifyFinished(context.Background(), store, n, tt.on, finishedNow); (err != nil) != (tt.sendErr != nil) {
					t.Errorf("NotifyFinished() error = %v", err)
				}
			}
			sent := []string{}
			for _, b := range n.finished {
				sent = append(sent, b.Slug)
			}
			if fmt.Sprint(sent) != tt.wantSent || fmt.Sprint(queuedSlugs(t, store)) != tt.wantLeft {
				t.Errorf("sent %v, left %v; want %s, %s", sent, queuedSlugs(t, store), tt.wantSent, tt.wantLeft)
			}
		})
	}
}

// A service can deliver and still report an error, so a book is dropped
// after three failed sends. Failures before anything was sent don't count.
func TestNotifyFinished_GivesUpAfterThreeSends(t *testing.T) {
	store, n := newTestStore(t), &fakeNotifier{finishedErr: errors.New("down"), notAttempted: true}
	if err := addFinished(store, state.FinishedBook{ASIN: "A1", Slug: "emma", QueuedAt: finishedNow}); err != nil {
		t.Fatal(err)
	}
	fail := func(times int) {
		for range times {
			if err := NotifyFinished(context.Background(), store, n, true, finishedNow); err == nil {
				t.Error("NotifyFinished() error = nil, want the send failure")
			}
		}
	}
	fail(5)
	n.notAttempted = false
	fail(2)
	if got := queuedSlugs(t, store); fmt.Sprint(got) != "[emma]" {
		t.Fatalf("after two sends queued = %v, want [emma]", got)
	}
	if err := addFinished(store, state.FinishedBook{ASIN: "A2", Slug: "dune", QueuedAt: finishedNow}); err != nil {
		t.Fatal(err)
	}
	fail(1)
	if got := queuedSlugs(t, store); fmt.Sprint(got) != "[dune]" {
		t.Errorf("after the third send queued = %v, want only [dune]", got)
	}
}
