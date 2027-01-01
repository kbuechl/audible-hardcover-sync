package sync

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kbuechl/audible-hardcover-sync/internal/audible"
	"github.com/kbuechl/audible-hardcover-sync/internal/hardcover"
	"github.com/kbuechl/audible-hardcover-sync/internal/state"
)

func TestCompletionDate(t *testing.T) {
	may, dec := ptrTime("2026-05-20T21:00:00Z"), ptrTime("2026-12-01T05:37:44Z")
	tests := []struct {
		name string
		item audible.LibraryItem
		want *time.Time
	}{
		{"heard to 99% in May, marked in December", audible.LibraryItem{PercentComplete: 99, FinishedAt: dec, LastListened: may}, may},
		{"marked finished at 40%", audible.LibraryItem{PercentComplete: 40, FinishedAt: dec, LastListened: may}, dec},
		{"flagged finished at 40%", audible.LibraryItem{IsFinished: true, PercentComplete: 40, FinishedAt: dec, LastListened: may}, dec},
		{"played to the end: last listen just after the finish", audible.LibraryItem{IsFinished: true, PercentComplete: 100, FinishedAt: may, LastListened: ptrTime("2026-05-20T21:00:09Z")}, may},
		{"finished, marked later", audible.LibraryItem{IsFinished: true, PercentComplete: 100, FinishedAt: dec, LastListened: may}, may},
		{"no last listen", audible.LibraryItem{PercentComplete: 99, FinishedAt: dec}, dec},
		{"no finish time", audible.LibraryItem{PercentComplete: 99, LastListened: may}, nil},
	}
	for _, tt := range tests {
		got := completionDate(tt.item)
		if (got == nil) != (tt.want == nil) || got != nil && !got.Equal(*tt.want) {
			t.Errorf("%s: completionDate = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestDesiredStatus_NearlyFinishedCountsAsFinished(t *testing.T) {
	item := audible.LibraryItem{PercentComplete: 98, FinishedAt: ptrTime("2026-10-23T04:13:26Z")}
	if status, _, _ := desiredStatus(item); status != state.StatusFinished {
		t.Errorf("98%% with a finish time = %s, want finished", status)
	}
	item.FinishedAt = nil
	if status, _, _ := desiredStatus(item); status != state.StatusInProgress {
		t.Errorf("98%% without a finish time = %s, want in progress", status)
	}
}

// Heard to 99% in May, a May finish on Hardcover, marked finished on
// Audible in December: no new read and no status change.
func TestRun_LateMarkCreatesNoRead(t *testing.T) {
	fh, store := newRelistenFixture(t, readBook("2026-05-20"), &state.BookState{
		ASIN: "A1", Status: state.StatusInProgress, PercentComplete: 99, HardcoverBookID: int64Ptr(777)})
	item := relistenItem(99, false, ptrTime("2026-12-01T05:37:44Z"))
	fa := &fakeAudible{items: []audible.LibraryItem{item}, lastListened: map[string]time.Time{"A1": *ptrTime("2026-05-20T21:00:00Z")}}
	for range 2 {
		runDated(t, fa, fh, store)
	}
	if len(fh.reads) != 0 || len(fh.statusUpdates) != 0 {
		t.Errorf("reads %v, status updates %v; want none", fh.reads, fh.statusUpdates)
	}
	bs, _ := store.Get("A1")
	if bs.CompletedAt == nil || !bs.CompletedAt.Equal(*ptrTime("2026-05-20T21:00:00Z")) || bs.MarkedAt == nil {
		t.Errorf("evidence = completed %v marked %v; want completed May 20 and the mark kept", bs.CompletedAt, bs.MarkedAt)
	}
}

// Finished -> 5% -> (restart) -> 12%: the reset recorded at 5% survives
// the process restarting and opens the re-listen read at 12%.
func TestRun_ResetSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	open := func() *state.Store {
		s, err := state.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	fh := newFakeHardcover()
	fh.byISBN[relistenISBN] = 777
	fh.userBooks[777] = readBook("2026-05-02")
	at := func(s string) map[string]time.Time { return map[string]time.Time{"A1": *ptrTime(s)} }

	store := open()
	runDated(t, &fakeAudible{items: []audible.LibraryItem{relistenItem(100, true, ptrTime("2026-05-02T20:00:00Z"))}, lastListened: at("2026-05-02T20:00:05Z")}, fh, store)
	if bs, _ := store.Get("A1"); bs == nil || bs.CompletedAt == nil {
		t.Fatalf("after the finish: %+v, want a completion recorded", bs)
	}
	runDated(t, &fakeAudible{items: []audible.LibraryItem{relistenItem(5, false, ptrTime("2026-06-10T19:00:00Z"))}, lastListened: at("2026-06-10T19:00:00Z")}, fh, store)
	bs, _ := store.Get("A1")
	if bs.ResetSeenAt == nil || bs.CompletedAt == nil || bs.PercentComplete != 5 || len(fh.reads) != 0 {
		t.Fatalf("after 5%%: %+v, reads %d; want the reset and completion kept, no read", bs, len(fh.reads))
	}
	store.Close()

	store = open() // the process restarted
	defer store.Close()
	runDated(t, &fakeAudible{items: []audible.LibraryItem{relistenItem(12, false, ptrTime("2026-06-10T19:00:00Z"))}, lastListened: at("2026-06-14T19:00:00Z")}, fh, store)
	if len(fh.reads) != 1 {
		t.Fatalf("reads after 12%% = %d, want 1", len(fh.reads))
	}
	for _, r := range fh.reads {
		if !r.startedAt.Equal(*ptrTime("2026-06-10T19:00:00Z")) {
			t.Errorf("read started %v, want the reset on Jun 10", r.startedAt)
		}
	}
	if bs, _ := store.Get("A1"); bs.ResetSeenAt != nil || bs.RelistenReadID == nil || bs.CompletedAt == nil {
		t.Errorf("after the read opened: %+v, want the reset used up, the read tracked, the completion kept", bs)
	}
}

// Negative controls: an unfinished book seeking back (80 -> 65 -> 66) and
// a finished book that drops to 65% then moves on never open a read.
func TestRun_DropsAreNotRereads(t *testing.T) {
	t.Run("unfinished 80 -> 65 -> 66", func(t *testing.T) {
		fh, store := newRelistenFixture(t, hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusCurrentlyReading, AudioSeconds: 36000,
			OpenReads: []hardcover.Read{{ID: 450, Progress: hardcover.ReadProgress{Seconds: 28800}, Length: hardcover.EditionLength{AudioSeconds: 36000}}}}, nil)
		fh.reads[450] = &fakeRead{userBookID: 200, progressSeconds: 28800}
		for _, pct := range []float64{80, 65, 66} {
			runDated(t, &fakeAudible{items: []audible.LibraryItem{relistenItem(pct, false, nil)}, lastListened: map[string]time.Time{"A1": time.Now()}}, fh, store)
		}
		if len(fh.reads) != 1 || fh.reads[450].progressSeconds != 28800 || len(fh.progress) != 0 {
			t.Errorf("reads %d, progress %d, lookups %v; want the one read left at 80%%", len(fh.reads), fh.reads[450].progressSeconds, fh.progress)
		}
	})
	t.Run("finished -> 65 -> 70 is held", func(t *testing.T) {
		fh, store := newRelistenFixture(t, readBook("2026-05-02"), nil)
		stamp := ptrTime("2026-06-10T19:00:00Z")
		runDated(t, &fakeAudible{items: []audible.LibraryItem{relistenItem(100, true, ptrTime("2026-05-02T20:00:00Z"))}, lastListened: map[string]time.Time{"A1": *ptrTime("2026-05-02T20:00:05Z")}}, fh, store)
		runDated(t, &fakeAudible{items: []audible.LibraryItem{relistenItem(65, false, stamp)}, lastListened: map[string]time.Time{"A1": *stamp}}, fh, store)
		res := runDated(t, &fakeAudible{items: []audible.LibraryItem{relistenItem(70, false, stamp)}, lastListened: map[string]time.Time{"A1": stamp.Add(time.Hour)}}, fh, store)
		if len(fh.reads) != 0 || res.Held != 1 {
			t.Errorf("reads %d, result %+v; want none and held", len(fh.reads), res)
		}
		held, _ := store.Held()
		if len(held) != 1 || !strings.Contains(held[0].Reason, "no start from the beginning") {
			t.Errorf("held = %+v, want the missing restart named", held)
		}
	})
}

// A completion closes an open read only when the read is known to have
// started before it. Who opened the read doesn't decide it.
func TestRun_CompletionOrder(t *testing.T) {
	finished := relistenItem(100, true, ptrTime("2026-10-01T12:00:00Z"))
	cr := func(started *time.Time, lastRead *time.Time) hardcover.UserBook {
		return hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusCurrentlyReading, LastReadDate: lastRead,
			OpenReads: []hardcover.Read{{ID: 450, StartedAt: started}}}
	}
	tests := []struct {
		name      string
		existing  hardcover.UserBook
		appOpened bool
		wantMove  bool
		wantHeld  string
	}{
		{"read started before: closed", cr(ptrTime("2026-09-01T00:00:00Z"), nil), false, true, ""},
		{"read started after: still reading elsewhere", cr(ptrTime("2026-11-01T00:00:00Z"), nil), false, false, "still reading elsewhere"},
		{"read with no start date", cr(nil, nil), false, false, "no start date"},
		{"read with no start date, opened by this app", cr(nil, nil), true, false, "no start date"},
		{"already recorded on Hardcover", cr(nil, ptrTime("2026-10-01T00:00:00Z")), false, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fh, store := newRelistenFixture(t, tt.existing, nil)
			fh.reads[450] = &fakeRead{userBookID: 200}
			if tt.appOpened {
				if err := store.RecordAction(state.SyncAction{ASIN: "A1", Kind: state.ActionReadStarted, UserBookID: 200, ReadID: 450}); err != nil {
					t.Fatal(err)
				}
			}
			runOnce(t, &fakeAudible{items: []audible.LibraryItem{finished}}, fh, store)
			if _, moved := fh.statusUpdates[200]; moved != tt.wantMove {
				t.Errorf("moved = %v, want %v", moved, tt.wantMove)
			}
			held, _ := store.Held()
			switch {
			case tt.wantHeld == "" && len(held) != 0:
				t.Errorf("held = %+v, want none", held)
			case tt.wantHeld != "" && (len(held) != 1 || !strings.Contains(held[0].Reason, tt.wantHeld)):
				t.Errorf("held = %+v, want a reason with %q", held, tt.wantHeld)
			}
		})
	}
}

// With a start date, a book seen for the first time syncs only if its
// activity is on or after it; undated books are held, and a baseline book
// syncs once it moves on.
func TestRun_StartDate(t *testing.T) {
	start := ptrTime("2026-10-01T00:00:00Z")
	items := []audible.LibraryItem{
		{ASIN: "OLD", PercentComplete: 99, FinishedAt: ptrTime("2026-12-01T05:37:44Z"), RuntimeSeconds: 3600}, // heard in May, marked in Dec
		{ASIN: "NEW", PercentComplete: 27, RuntimeSeconds: 3600},
		{ASIN: "UNDATED", PercentComplete: 59, RuntimeSeconds: 3600},
		{ASIN: "STALE", PercentComplete: 20, RuntimeSeconds: 3600},
	}
	fa := &fakeAudible{items: items, lastListened: map[string]time.Time{
		"OLD": *ptrTime("2026-05-20T00:00:00Z"), "NEW": *ptrTime("2026-12-23T05:23:01Z"), "STALE": *ptrTime("2025-01-07T04:07:36Z")}}
	fh := newFakeHardcover()
	fh.byASIN = map[string]int64{"OLD": 1, "NEW": 2, "UNDATED": 3, "STALE": 4}
	store := newTestStore(t)
	run := func() Result {
		res, err := Run(context.Background(), Deps{Audible: datedAudible{fa}, Hardcover: fh, Store: store, Notifier: &fakeNotifier{}, StartDate: start})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := run()
	if _, ok := fh.inserted[2]; !ok || len(fh.inserted) != 1 {
		t.Errorf("inserted %v, want only the book listened to after the start date", fh.inserted)
	}
	if res.Baseline != 2 || res.Held != 1 || res.Synced != 1 {
		t.Errorf("result = %+v, want 2 baseline, 1 held, 1 synced", res)
	}
	for _, asin := range []string{"OLD", "STALE"} {
		if bs, _ := store.Get(asin); bs == nil || bs.BaselineAt == nil || bs.HardcoverBookID != nil {
			t.Errorf("%s state = %+v, want a baseline with no Hardcover book", asin, bs)
		}
	}

	// A second run with nothing new writes nothing; the stale book then moves on.
	run()
	if len(fh.inserted) != 1 {
		t.Errorf("inserted after an unchanged run = %v", fh.inserted)
	}
	fa.items[3].PercentComplete = 25
	fa.lastListened["STALE"] = *ptrTime("2026-12-30T00:00:00Z")
	run()
	if _, ok := fh.inserted[4]; !ok {
		t.Errorf("baseline book listened to again was not added: %v", fh.inserted)
	}
}

// Only books whose state changed are dated, and a dating failure leaves
// them undated without failing the sync.
func TestRun_DatesOnlyChangedBooks(t *testing.T) {
	fh := newFakeHardcover()
	fh.byASIN = map[string]int64{"A": 1, "B": 2}
	store := newTestStore(t)
	fa := &fakeAudible{items: []audible.LibraryItem{
		{ASIN: "A", PercentComplete: 10, RuntimeSeconds: 3600},
		{ASIN: "B", PercentComplete: 10, RuntimeSeconds: 3600},
	}, lastListened: map[string]time.Time{}}
	runDated(t, fa, fh, store)
	fa.asked = nil
	fa.items[1].PercentComplete = 20
	fa.listenErr = errors.New("down")
	res := runDated(t, fa, fh, store)
	if len(fa.asked) != 1 || len(fa.asked[0]) != 1 || fa.asked[0][0] != "B" {
		t.Errorf("asked = %v, want only B", fa.asked)
	}
	if res.Errored != 0 {
		t.Errorf("result = %+v, want no errors from a dating failure", res)
	}
}

// A failed date lookup defers the book instead of treating it as undated:
// a book heard to 99% in May and marked in December would otherwise be
// dated December and close a read opened in October. On recovery the May
// date holds the book (the October read is a later reading).
func TestRun_FailedLookupDefers(t *testing.T) {
	fh, store := newRelistenFixture(t, hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusCurrentlyReading,
		OpenReads: []hardcover.Read{{ID: 450, StartedAt: ptrTime("2026-10-05T00:00:00Z")}}}, &state.BookState{
		ASIN: "A1", Status: state.StatusInProgress, PercentComplete: 90, HardcoverBookID: int64Ptr(777)})
	fh.reads[450] = &fakeRead{userBookID: 200}
	fa := &fakeAudible{items: []audible.LibraryItem{relistenItem(99, false, ptrTime("2026-12-01T05:37:44Z"))},
		lastListened: map[string]time.Time{"A1": *ptrTime("2026-05-20T21:00:00Z")},
		unanswered:   map[string]bool{"A1": true}, listenErr: errors.New("second batch failed")}
	res := runDated(t, fa, fh, store)
	if res.Deferred != 1 || len(fh.statusUpdates) != 0 {
		t.Fatalf("failed lookup: result %+v, updates %v; want deferred and nothing written", res, fh.statusUpdates)
	}
	if bs, _ := store.Get("A1"); bs.Status != state.StatusInProgress || bs.MarkedAt != nil {
		t.Errorf("state after a deferral = %+v, want it untouched", bs)
	}
	fa.unanswered, fa.listenErr = nil, nil
	res = runDated(t, fa, fh, store)
	if len(fh.statusUpdates) != 0 || res.Held != 1 {
		t.Errorf("after recovery: result %+v, updates %v; want the October read left open and the book held", res, fh.statusUpdates)
	}
}

// Books answered in a partly failed lookup sync; only the unanswered wait.
func TestRun_PartlyFailedLookup(t *testing.T) {
	fh := newFakeHardcover()
	fh.byASIN = map[string]int64{"A": 1, "B": 2}
	fa := &fakeAudible{items: []audible.LibraryItem{
		{ASIN: "A", PercentComplete: 10, RuntimeSeconds: 3600},
		{ASIN: "B", PercentComplete: 10, RuntimeSeconds: 3600},
	}, unanswered: map[string]bool{"B": true}, listenErr: errors.New("down")}
	res := runDated(t, fa, fh, newTestStore(t))
	if _, ok := fh.inserted[1]; !ok || len(fh.inserted) != 1 || res.Deferred != 1 {
		t.Errorf("inserted %v, result %+v; want A synced and B deferred", fh.inserted, res)
	}
}

// A tracked re-listen read gets the same order check as any open read.
func TestRun_RelistenFinishOrder(t *testing.T) {
	restart := ptrTime("2026-10-18T05:29:00Z")
	tests := []struct {
		name     string
		item     audible.LibraryItem
		listened *time.Time
		wantDone bool
	}{
		{"finished after the read started", relistenItem(100, true, ptrTime("2026-11-02T20:00:00Z")), ptrTime("2026-11-02T20:00:03Z"), true},
		{"no finish time", relistenItem(100, true, nil), nil, false},
		{"finished before the read started (late mark of an older listen)", relistenItem(99, false, ptrTime("2026-12-01T00:00:00Z")), ptrTime("2026-09-01T00:00:00Z"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fh, store := newRelistenFixture(t, readBook("2026-06-27"), nil)
			readID := restarted(t, fh, store, restart)
			fa := &fakeAudible{items: []audible.LibraryItem{tt.item}, lastListened: map[string]time.Time{}}
			if tt.listened != nil {
				fa.lastListened["A1"] = *tt.listened
			}
			res := runDated(t, fa, fh, store)
			done := fh.reads[readID].finishedAt != nil
			if done != tt.wantDone {
				t.Errorf("read finished = %v, want %v (result %+v)", done, tt.wantDone, res)
			}
			bs, _ := store.Get("A1")
			if !tt.wantDone && (res.Held != 1 || bs.RelistenReadID == nil) {
				t.Errorf("held %d, tracked read %v; want held and still tracked", res.Held, bs.RelistenReadID)
			}
		})
	}
}

// Progress on a book that is Read on Hardcover never opens a read without
// a recorded start from the beginning, whether or not Audible finished it.
func TestRun_ProgressWithoutResetIsHeld(t *testing.T) {
	fh, store := newRelistenFixture(t, readBook("2026-06-27"), &state.BookState{
		ASIN: "A1", Status: state.StatusInProgress, PercentComplete: 65, HardcoverBookID: int64Ptr(777)})
	res := runDated(t, &fakeAudible{items: []audible.LibraryItem{relistenItem(66, false, nil)},
		lastListened: map[string]time.Time{"A1": *ptrTime("2026-12-20T00:00:00Z")}}, fh, store)
	if len(fh.reads) != 0 || res.Held != 1 {
		t.Errorf("reads %d, result %+v; want none and held", len(fh.reads), res)
	}
}

// Moving the start date earlier imports a baselined book once, from the
// activity recorded when it was baselined, and leaves synced books alone.
func TestRun_EarlierStartDateImportsBaselineOnce(t *testing.T) {
	fh := newFakeHardcover()
	fh.byASIN = map[string]int64{"JUL": 1, "SYNCED": 2}
	store := newTestStore(t)
	fa := &fakeAudible{items: []audible.LibraryItem{
		{ASIN: "JUL", PercentComplete: 40, RuntimeSeconds: 3600},
		{ASIN: "SYNCED", PercentComplete: 50, RuntimeSeconds: 3600},
	}, lastListened: map[string]time.Time{"JUL": *ptrTime("2026-07-15T00:00:00Z"), "SYNCED": *ptrTime("2026-11-01T00:00:00Z")}}
	run := func(start string) Result {
		res, err := Run(context.Background(), Deps{Audible: datedAudible{fa}, Hardcover: fh, Store: store, Notifier: &fakeNotifier{}, StartDate: ptrTime(start)})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := run("2026-10-01T00:00:00Z"); res.Baseline != 1 || len(fh.inserted) != 1 {
		t.Fatalf("October cutoff: result %+v, inserted %v; want July baselined and November synced", res, fh.inserted)
	}
	fa.asked = nil
	run("2026-06-01T00:00:00Z")
	if _, ok := fh.inserted[1]; !ok || len(fh.inserted) != 2 {
		t.Fatalf("June cutoff: inserted %v, want the July book imported", fh.inserted)
	}
	if len(fa.asked) != 0 {
		t.Errorf("asked %v: the July book is unchanged, so its recorded date is used", fa.asked)
	}
	delete(fh.inserted, 1)
	run("2026-06-01T00:00:00Z")
	if len(fh.inserted) != 1 {
		t.Errorf("third run inserted %v, want nothing new", fh.inserted)
	}
}
