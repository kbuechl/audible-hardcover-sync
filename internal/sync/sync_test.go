// internal/sync/sync_test.go
package sync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kbuechl/audible-hardcover-sync/internal/audible"
	"github.com/kbuechl/audible-hardcover-sync/internal/hardcover"
	"github.com/kbuechl/audible-hardcover-sync/internal/state"
)

type fakeAudible struct {
	items    []audible.LibraryItem
	fetchErr error
	// lastListened, when set, makes the fake a LastListener: it answers
	// with these times, and records the ASINs asked for. ASINs in
	// unanswered are left out of the answer, as a failed batch would be,
	// and listenErr is returned with it.
	lastListened map[string]time.Time
	unanswered   map[string]bool
	listenErr    error
	asked        [][]string
}

// datedAudible is a fakeAudible that can date books.
type datedAudible struct{ *fakeAudible }

func (f datedAudible) LastPositions(_ context.Context, asins []string) (map[string]audible.LastPosition, error) {
	f.asked = append(f.asked, asins)
	out := map[string]audible.LastPosition{}
	for _, a := range asins {
		if f.unanswered[a] {
			continue
		}
		p := audible.LastPosition{Status: "DoesNotExist"}
		if t, ok := f.lastListened[a]; ok {
			p = audible.LastPosition{Status: "Exists", LastUpdated: &t}
		}
		out[a] = p
	}
	return out, f.listenErr
}

func (f *fakeAudible) FetchLibrary(ctx context.Context) ([]audible.LibraryItem, error) {
	if f.fetchErr != nil {
		return nil, f.fetchErr
	}
	return f.items, nil
}

type upsertCall struct {
	statusID  int
	rating    *int
	userDate  *time.Time
	editionID *int64
}

type fakeHardcover struct {
	byISBN             map[string]int64
	byASIN             map[string]int64
	editionByISBN      map[string]int64 // ISBN → edition_id returned by FindBookByISBN
	searchResults      map[string][]hardcover.SearchResult
	audioEditionByBook map[int64]int64 // bookID → edition_id returned by FindDefaultEdition
	searchErr          error
	userBooks          map[int64]hardcover.UserBook // pre-seeded cache for FetchUserBooks
	inserted           map[int64]upsertCall         // bookID → call
	upsertErr          error
	progress           map[int64]int // user_book id → progress_seconds set
	progressErr        error
	nextUserBookID     int64
	reads              map[int64]*fakeRead // read id → read opened by StartRead
	clearedDates       []int64             // user_book ids passed to ClearFinishDate
	nextReadID         int64
	statusUpdates      map[int64]upsertCall // user_book id → UpdateUserBookStatus call
	existingReads      map[int64][]int64    // user_book id → reads already on Hardcover
	progressReads      map[int64]int64      // user_book id → read created by SetReadProgress
	nextProgressReadID int64
	// insertRead, when set, makes InsertUserBook and UpdateUserBookStatus
	// add a read (see addsRead) the way Hardcover does: the mutation
	// returns it, but ReadIDs right after does not list it yet.
	insertRead bool
	lateReads  map[int64]bool // read ids ReadIDs does not list yet
	readIDsErr error          // returned by ReadIDs when set
	// readProgress and clearedReads record writes by read id to reads
	// StartRead did not open (reads a status change added).
	readProgress map[int64]int
	clearedReads []int64
	// finishInPlace makes a move to Read finish the entry's open read
	// instead of adding one, as Hardcover did live on 2026-11-08.
	finishInPlace  bool
	statusResponse []int64 // reads the in-place move to Read returns

	finishedReads map[int64]bool                    // reads in existingReads that have a finish date
	readLength    map[int64]hardcover.EditionLength // read id → length of its own edition, when not the entry's
	slug          string                            // book slug in mutation responses
	editions      map[int64]hardcover.EditionLength // edition id → length
	entryEdition  map[int64]int64                   // user_book id → edition a write set
	audioEdition  map[int64]int64                   // bookID → edition_id returned by FindAudioEdition
	audioErr      error                             // returned by FindAudioEdition when set
	pages         map[int64]int                     // user_book id → progress_pages set by SetReadProgress
	readPages     map[int64]int                     // read id → progress_pages set by UpdateReadProgress
}

type fakeRead struct {
	userBookID      int64
	startedAt       time.Time
	progressSeconds int
	progressPages   int
	percent         float64
	finishedAt      *time.Time
}

func newFakeHardcover() *fakeHardcover {
	return &fakeHardcover{
		byISBN:             map[string]int64{},
		editionByISBN:      map[string]int64{},
		searchResults:      map[string][]hardcover.SearchResult{},
		audioEditionByBook: map[int64]int64{},
		userBooks:          map[int64]hardcover.UserBook{},
		inserted:           map[int64]upsertCall{},
		progress:           map[int64]int{},
		nextUserBookID:     5000,
		reads:              map[int64]*fakeRead{},
		nextReadID:         9000,
		statusUpdates:      map[int64]upsertCall{},
		existingReads:      map[int64][]int64{},
		progressReads:      map[int64]int64{},
		nextProgressReadID: 7000,
		readProgress:       map[int64]int{},
		editions:           map[int64]hardcover.EditionLength{},
		entryEdition:       map[int64]int64{},
		audioEdition:       map[int64]int64{},
		pages:              map[int64]int{},
		readPages:          map[int64]int{},
		finishedReads:      map[int64]bool{},
	}
}

func (f *fakeHardcover) FindBookByISBN(ctx context.Context, isbn, asin string) (hardcover.BookMatch, bool, error) {
	id, ok := f.byISBN[isbn]
	if !ok || isbn == "" {
		if aid, aok := f.byASIN[asin]; aok && asin != "" {
			return hardcover.BookMatch{BookID: aid}, true, nil
		}
		return hardcover.BookMatch{}, false, nil
	}
	var editionID *int64
	if ed, ok := f.editionByISBN[isbn]; ok {
		editionID = int64Ptr(ed)
	}
	return hardcover.BookMatch{BookID: id, EditionID: editionID}, true, nil
}

func (f *fakeHardcover) SearchBooks(ctx context.Context, query string, perPage int) ([]hardcover.SearchResult, error) {
	if f.searchErr != nil {
		return nil, f.searchErr
	}
	return f.searchResults[query], nil
}

// FetchUserBooks adds the open reads in f.reads to those seeded on the entry.
func (f *fakeHardcover) FetchUserBooks(ctx context.Context) (map[int64]hardcover.UserBook, error) {
	out := make(map[int64]hardcover.UserBook, len(f.userBooks))
	for bookID, ub := range f.userBooks {
		ub.OpenReads = slices.Clone(ub.OpenReads)
		for id, r := range f.reads {
			if r.userBookID == ub.ID && r.finishedAt == nil {
				ub.OpenReads = append(ub.OpenReads, f.read(id, ub.ID))
			}
		}
		out[bookID] = ub
	}
	return out, nil
}

// read is a read of userBookID as Hardcover returns it.
func (f *fakeHardcover) read(id, userBookID int64) hardcover.Read {
	r := hardcover.Read{ID: id, Finished: f.finishedReads[id], Length: f.entryLength(userBookID)}
	if l, ok := f.readLength[id]; ok {
		r.Length = l
	}
	if o, ok := f.reads[id]; ok {
		r.Finished = o.finishedAt != nil
		r.Progress = hardcover.ReadProgress{Seconds: o.progressSeconds, Pages: o.progressPages, Percent: o.percent}
		if !o.startedAt.IsZero() {
			day := dayOf(o.startedAt) // Hardcover keeps a start day, not a time
			r.StartedAt = &day
		}
	}
	return r
}

func (f *fakeHardcover) FindDefaultEdition(ctx context.Context, bookID int64) (*int64, error) {
	if ed, ok := f.audioEditionByBook[bookID]; ok {
		return int64Ptr(ed), nil
	}
	return nil, nil // tests don't need edition resolution
}

func (f *fakeHardcover) FindAudioEdition(ctx context.Context, bookID int64) (*int64, error) {
	if ed, ok := f.audioEdition[bookID]; ok && f.audioErr == nil {
		return int64Ptr(ed), nil
	}
	return nil, f.audioErr
}

func (f *fakeHardcover) InsertUserBook(ctx context.Context, bookID int64, statusID int, rating *int, userDate *time.Time, editionID *int64) (hardcover.Entry, error) {
	if f.upsertErr != nil {
		return hardcover.Entry{}, f.upsertErr
	}
	f.inserted[bookID] = upsertCall{statusID: statusID, rating: rating, userDate: userDate, editionID: editionID}
	f.nextUserBookID++
	if editionID != nil {
		f.entryEdition[f.nextUserBookID] = *editionID
	}
	if f.addsRead(f.nextUserBookID, statusID) {
		f.nextReadID++
		f.existingReads[f.nextUserBookID] = []int64{f.nextReadID}
		f.markLate(f.nextReadID)
	}
	return f.entry(f.nextUserBookID, f.existingReads[f.nextUserBookID]), nil
}

// entryLength is the length of a user_book's current edition.
func (f *fakeHardcover) entryLength(userBookID int64) hardcover.EditionLength {
	if id, ok := f.entryEdition[userBookID]; ok {
		return f.editions[id]
	}
	for _, ub := range f.userBooks {
		if ub.ID == userBookID {
			return ub.Length()
		}
	}
	return hardcover.EditionLength{}
}

// dropped reports whether Hardcover accepts p for the entry but stores
// nothing: seconds on a print edition (live on 2026-12-07).
func (f *fakeHardcover) dropped(userBookID int64, p hardcover.Progress) bool {
	l := f.entryLength(userBookID)
	return !p.InPages && l.AudioSeconds == 0 && l.Pages > 0
}

// SetReadProgress mirrors the real client: it converts the percent itself
// and sends nothing when there is no progress to set.
func (f *fakeHardcover) SetReadProgress(ctx context.Context, userBookID int64, percent float64, runtimeSeconds int) (bool, error) {
	if f.progressErr != nil {
		return false, f.progressErr
	}
	p := f.entryLength(userBookID).ProgressAt(percent, runtimeSeconds)
	// Like the real client, only reads that are all finished get nothing.
	ids, _ := f.ReadIDs(ctx, userBookID)
	if p.Amount == 0 || len(ids) > 0 && !slices.ContainsFunc(ids, func(id int64) bool { return !f.finishedReads[id] }) {
		return false, nil
	}
	if p.InPages {
		f.pages[userBookID] = p.Amount
	} else {
		f.progress[userBookID] = p.Amount
	}
	// Like Hardcover, the first progress on a book without listed reads adds
	// one, even when a just-added read is only missing from the listing.
	if len(ids) == 0 {
		f.nextProgressReadID++
		f.progressReads[userBookID] = f.nextProgressReadID
	}
	return true, nil
}

func (f *fakeHardcover) ReadIDs(ctx context.Context, userBookID int64) ([]int64, error) {
	if f.readIDsErr != nil {
		return nil, f.readIDsErr
	}
	ids := slices.DeleteFunc(slices.Clone(f.existingReads[userBookID]), func(id int64) bool { return f.lateReads[id] })
	if id, ok := f.progressReads[userBookID]; ok {
		ids = append(ids, id)
	}
	for id, r := range f.reads {
		if r.userBookID == userBookID {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// StartRead mirrors the real client's dedupe: an open read on the same
// user_book started on or after startedAt is adopted instead of inserting.
func (f *fakeHardcover) StartRead(ctx context.Context, userBookID int64, startedAt time.Time, p hardcover.Progress) (int64, error) {
	for id, r := range f.reads {
		if r.userBookID == userBookID && r.finishedAt == nil && !r.startedAt.Before(startedAt.Truncate(24*time.Hour)) {
			return id, nil
		}
	}
	f.nextReadID++
	f.reads[f.nextReadID] = &fakeRead{userBookID: userBookID, startedAt: startedAt}
	f.store(f.nextReadID, userBookID, p)
	return f.nextReadID, nil
}

func (f *fakeHardcover) UpdateReadProgress(ctx context.Context, readID int64, p hardcover.Progress) error {
	if f.progressErr != nil {
		return f.progressErr
	}
	if r, ok := f.reads[readID]; ok {
		f.store(readID, r.userBookID, p)
		return nil
	}
	for userBookID, ids := range f.existingReads {
		if slices.Contains(ids, readID) {
			f.store(readID, userBookID, p)
		}
	}
	return nil
}

// store records p on a read of userBookID, the way Hardcover keeps it.
func (f *fakeHardcover) store(readID, userBookID int64, p hardcover.Progress) {
	r, opened := f.reads[readID]
	switch {
	case f.dropped(userBookID, p):
	case opened && p.InPages:
		r.progressPages = p.Amount
	case opened:
		r.progressSeconds = p.Amount
	case p.InPages:
		f.readPages[readID] = p.Amount
	default:
		f.readProgress[readID] = p.Amount
	}
}

// entry is a mutation's response for userBookID holding reads.
func (f *fakeHardcover) entry(userBookID int64, reads []int64) hardcover.Entry {
	e := hardcover.Entry{ID: userBookID, Slug: f.slug}
	for _, id := range reads {
		e.Reads = append(e.Reads, f.read(id, userBookID))
	}
	return e
}

func (f *fakeHardcover) ClearReadFinishDate(ctx context.Context, readID int64) error {
	f.clearedReads = append(f.clearedReads, readID)
	return nil
}

func (f *fakeHardcover) FinishRead(ctx context.Context, readID int64, finishedAt time.Time) error {
	f.reads[readID].finishedAt = &finishedAt
	return nil
}

func (f *fakeHardcover) UpdateUserBookStatus(ctx context.Context, userBookID int64, statusID int, rating *int, userDate *time.Time, editionID *int64) (hardcover.Entry, error) {
	if f.upsertErr != nil {
		return hardcover.Entry{}, f.upsertErr
	}
	f.statusUpdates[userBookID] = upsertCall{statusID: statusID, rating: rating, userDate: userDate, editionID: editionID}
	if editionID != nil {
		f.entryEdition[userBookID] = *editionID
	}
	if f.finishInPlace && statusID == hardcover.StatusRead {
		return f.entry(userBookID, f.statusResponse), nil
	}
	if f.addsRead(userBookID, statusID) {
		f.nextReadID++
		f.existingReads[userBookID] = append(f.existingReads[userBookID], f.nextReadID)
		f.markLate(f.nextReadID)
	}
	return f.entry(userBookID, f.existingReads[userBookID]), nil
}

// addsRead reports whether moving userBookID to statusID adds a read, as
// Hardcover does for Read, and for Currently Reading on an entry without one.
func (f *fakeHardcover) addsRead(userBookID int64, statusID int) bool {
	return f.insertRead && (statusID == hardcover.StatusRead ||
		statusID == hardcover.StatusCurrentlyReading && len(f.existingReads[userBookID]) == 0)
}

// markLate keeps readID out of ReadIDs, as Hardcover does just after
// the mutation that added it.
func (f *fakeHardcover) markLate(readID int64) {
	if f.lateReads == nil {
		f.lateReads = map[int64]bool{}
	}
	f.lateReads[readID] = true
}

func (f *fakeHardcover) ClearFinishDate(ctx context.Context, userBookID int64) error {
	f.clearedDates = append(f.clearedDates, userBookID)
	return nil
}

type fakeNotifier struct {
	notified     []state.BookState
	finished     []state.FinishedBook
	finishedErr  error
	notAttempted bool // finishedErr came before anything was sent
}

func (f *fakeNotifier) NotifyFinished(ctx context.Context, books []state.FinishedBook) (bool, error) {
	if f.finishedErr != nil {
		return !f.notAttempted, f.finishedErr
	}
	f.finished = append(f.finished, books...)
	return true, nil
}

func (f *fakeNotifier) NotifyUnmatched(ctx context.Context, items []state.BookState) error {
	f.notified = append(f.notified, items...)
	return nil
}

func (f *fakeNotifier) Configured() bool { return true }

func (f *fakeNotifier) NotifyReview(ctx context.Context, count int) error { return nil }

func newTestStore(t *testing.T) *state.Store {
	t.Helper()
	s, err := state.Open(":memory:")
	if err != nil {
		t.Fatalf("state.Open() error = %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func int64Ptr(v int64) *int64 { return &v }

func intPtr(v int) *int { return &v }

func ptrTime(s string) *time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(fmt.Sprintf("ptrTime: bad timestamp %q: %v", s, err))
	}
	return &t
}

// TestRun covers Run's orchestration logic end to end against fakes for the
// Audible/Hardcover/Notifier dependencies and a real (in-memory) state
// store. Each case's setup (seeded prior state, ISBN lookup table, forced
// Hardcover error) and assertions (Result counters, persisted BookState,
// notifications sent, upserted Hardcover status) differ enough that they're
// captured via a per-case check closure rather than a fixed set of "want"
// fields — the table still eliminates the boilerplate of building
// Deps/running Run/checking the top-level error in every scenario.
func TestRun(t *testing.T) {
	tests := []struct {
		name               string
		items              []audible.LibraryItem
		byISBN             map[string]int64
		editionByISBN      map[string]int64 // ISBN → edition_id FindBookByISBN should return
		searchResults      map[string][]hardcover.SearchResult
		audioEditionByBook map[int64]int64 // bookID → edition_id FindDefaultEdition should return
		searchErr          error
		userBooks          map[int64]hardcover.UserBook // pre-seeded Hardcover library cache
		matchConfidence    float64
		upsertErr          error
		seed               *state.BookState
		check              func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result)
	}{
		{
			name: "finished book syncs as read",
			items: []audible.LibraryItem{
				{ASIN: "A1", ISBN13: "9780641723445", IsFinished: true, PercentComplete: 100},
			},
			byISBN: map[string]int64{"9780641723445": 777},
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Synced != 1 {
					t.Errorf("Synced = %d, want 1", result.Synced)
				}
				got := fh.inserted[777]
				if got.statusID != 3 {
					t.Errorf("statusID = %d, want 3 (Read)", got.statusID)
				}
				bs, err := store.Get("A1")
				if err != nil {
					t.Fatalf("store.Get() error = %v", err)
				}
				if bs == nil || bs.Status != state.StatusFinished {
					t.Errorf("stored state = %+v, want status finished", bs)
				}
			},
		},
		{
			name: "in-progress book syncs as currently reading",
			items: []audible.LibraryItem{
				{ASIN: "A2", ISBN13: "9780641723445", IsFinished: false, PercentComplete: 40},
			},
			byISBN: map[string]int64{"9780641723445": 777},
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Synced != 1 {
					t.Errorf("Synced = %d, want 1", result.Synced)
				}
				if fh.inserted[777].statusID != 2 {
					t.Errorf("statusID = %d, want 2 (Currently Reading)", fh.inserted[777].statusID)
				}
			},
		},
		{
			name: "not-started book is skipped",
			items: []audible.LibraryItem{
				{ASIN: "A3", ISBN13: "9780641723445", IsFinished: false, PercentComplete: 0},
			},
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Synced != 0 || len(fh.inserted) != 0 {
					t.Errorf("expected no sync for a not-started book, got Synced=%d inserted=%v", result.Synced, fh.inserted)
				}
			},
		},
		{
			name: "unchanged book skips hardcover call",
			items: []audible.LibraryItem{
				{ASIN: "A4", ISBN13: "9780641723445", IsFinished: true, PercentComplete: 100},
			},
			byISBN: map[string]int64{"9780641723445": 777},
			seed:   &state.BookState{ASIN: "A4", Status: state.StatusFinished, HardcoverBookID: int64Ptr(777)},
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Unchanged != 1 {
					t.Errorf("Unchanged = %d, want 1", result.Unchanged)
				}
				if len(fh.inserted) != 0 {
					t.Errorf("expected no Hardcover call for an unchanged book, got %v", fh.inserted)
				}
			},
		},
		{
			name: "no ISBN marks unmatched and notifies",
			items: []audible.LibraryItem{
				{ASIN: "A5", Title: "Some Title", Author: "Some Author", IsFinished: true, PercentComplete: 100}, // no ISBN13/ISBN10
			},
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Unmatched != 1 {
					t.Errorf("Unmatched = %d, want 1", result.Unmatched)
				}
				bs, err := store.Get("A5")
				if err != nil {
					t.Fatalf("store.Get() error = %v", err)
				}
				if bs == nil || !bs.Unmatched {
					t.Errorf("stored state = %+v, want Unmatched=true", bs)
				}
				if bs != nil && (bs.Title != "Some Title" || bs.Author != "Some Author") {
					t.Errorf("stored state Title/Author = %q/%q, want %q/%q (persisted for the manual-match web UI)", bs.Title, bs.Author, "Some Title", "Some Author")
				}
				if len(fn.notified) != 1 || fn.notified[0].ASIN != "A5" {
					t.Errorf("notified = %+v, want one entry for A5", fn.notified)
				}
				after, err := store.Get("A5")
				if err != nil {
					t.Fatalf("store.Get() error = %v", err)
				}
				if after == nil {
					t.Fatalf("store.Get(\"A5\") = nil, want persisted state")
				}
				if !after.NotifiedUnmatched {
					t.Errorf("NotifiedUnmatched = false after successful notify, want true (MarkNotified should have flipped it)")
				}
			},
		},
		{
			name: "already-notified unmatched book is not re-notified",
			items: []audible.LibraryItem{
				{ASIN: "A6", IsFinished: true, PercentComplete: 100},
			},
			seed: &state.BookState{ASIN: "A6", Status: state.StatusFinished, Unmatched: true, NotifiedUnmatched: true},
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if len(fn.notified) != 0 {
					t.Errorf("notified = %+v, want no re-notification", fn.notified)
				}
			},
		},
		{
			name: "prior hardcover book id is reused without re-resolving by isbn",
			items: []audible.LibraryItem{
				{ASIN: "A8", ISBN13: "9780641723445", IsFinished: true, PercentComplete: 100},
			},
			// byISBN intentionally left empty: if resolveBookID incorrectly
			// re-resolved via FindBookByISBN instead of reusing the cached
			// HardcoverBookID, this item would fail to match.
			seed: &state.BookState{ASIN: "A8", Status: state.StatusInProgress, HardcoverBookID: int64Ptr(777)},
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Synced != 1 {
					t.Errorf("Synced = %d, want 1", result.Synced)
				}
				got, ok := fh.inserted[777]
				if !ok {
					t.Fatalf("inserted = %v, want an entry for book id 777", fh.inserted)
				}
				if got.statusID != 3 {
					t.Errorf("statusID = %d, want 3 (Read)", got.statusID)
				}
			},
		},
		{
			// Regression test for the Critical finding: webui.handleResolve
			// writes a state row with a cached HardcoverBookID but Status
			// left at its zero value ("") — see internal/webui/server.go's
			// handleResolve. This case seeds exactly that shape and proves
			// the next sync pass does NOT treat it as unchanged (since ""
			// can never equal a real state.Status constant) and instead
			// reuses the cached HardcoverBookID to make a real
			// InsertUserBook call, so a manually-resolved book actually
			// gets synced to Hardcover.
			name: "webui-resolved state (empty status) is synced, not skipped as unchanged",
			items: []audible.LibraryItem{
				{ASIN: "A9", ISBN13: "9780641723445", IsFinished: true, PercentComplete: 100},
			},
			// byISBN intentionally left empty: if resolveBookID incorrectly
			// re-resolved via FindBookByISBN instead of reusing the cached
			// HardcoverBookID, this item would fail to match and end up
			// unmatched instead of synced.
			seed: &state.BookState{ASIN: "A9", Status: "", HardcoverBookID: int64Ptr(777), Unmatched: false},
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Synced != 1 {
					t.Errorf("Synced = %d, want 1 (must not be skipped as unchanged)", result.Synced)
				}
				got, ok := fh.inserted[777]
				if !ok {
					t.Fatalf("inserted = %v, want an entry for cached book id 777", fh.inserted)
				}
				if got.statusID != 3 {
					t.Errorf("statusID = %d, want 3 (Read)", got.statusID)
				}
				bs, err := store.Get("A9")
				if err != nil {
					t.Fatalf("store.Get() error = %v", err)
				}
				if bs == nil || bs.Status != state.StatusFinished {
					t.Errorf("stored state = %+v, want status finished after sync", bs)
				}
			},
		},
		{
			name: "no isbn but high-confidence fuzzy match auto-syncs",
			items: []audible.LibraryItem{
				{ASIN: "A10", Title: "System Collapse (Dramatized Adaptation)", Author: "Martha Wells", IsFinished: true, PercentComplete: 100},
			},
			// no ISBN13/ISBN10 set — forces the fuzzy fallback path
			searchResults: map[string][]hardcover.SearchResult{
				"System Collapse (Dramatized Adaptation)": {{ID: 888, Title: "System Collapse", AuthorNames: []string{"Martha Wells"}}},
			},
			matchConfidence: 0.75, // medium
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Synced != 1 {
					t.Errorf("Synced = %d, want 1", result.Synced)
				}
				got, ok := fh.inserted[888]
				if !ok {
					t.Fatalf("inserted = %v, want an entry for book id 888", fh.inserted)
				}
				if got.statusID != 3 {
					t.Errorf("statusID = %d, want 3 (Read)", got.statusID)
				}
			},
		},
		{
			name: "no isbn and low-confidence fuzzy match falls through to unmatched",
			items: []audible.LibraryItem{
				{ASIN: "A11", Title: "Dune", Author: "Frank Herbert", IsFinished: true, PercentComplete: 100},
			},
			searchResults: map[string][]hardcover.SearchResult{
				"Dune": {{ID: 999, Title: "The Great Gatsby", AuthorNames: []string{"F. Scott Fitzgerald"}}},
			},
			matchConfidence: 0.95, // strict — this unrelated candidate must not clear it
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Unmatched != 1 {
					t.Errorf("Unmatched = %d, want 1", result.Unmatched)
				}
				if len(fh.inserted) != 0 {
					t.Errorf("expected no Hardcover upsert for a low-confidence match, got %v", fh.inserted)
				}
			},
		},
		{
			name: "book already read on hardcover is not downgraded to in-progress",
			items: []audible.LibraryItem{
				{ASIN: "A13", ISBN13: "9780641723445", IsFinished: false, PercentComplete: 40},
			},
			byISBN: map[string]int64{"9780641723445": 777},
			// Book 777 is already marked Read (3) on Hardcover — maybe
			// the user read it in print. Audible says in-progress (2).
			// The sync must NOT downgrade it to Currently Reading.
			userBooks: map[int64]hardcover.UserBook{
				777: {ID: 500, BookID: 777, StatusID: 3},
			},
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Unchanged != 1 {
					t.Errorf("Unchanged = %d, want 1 (already-read book must not be downgraded)", result.Unchanged)
				}
				if len(fh.inserted) != 0 {
					t.Errorf("expected no insert call for an existing book, got %v", fh.inserted)
				}
			},
		},
		{
			name: "book currently reading on hardcover moves to read when finished",
			items: []audible.LibraryItem{
				{ASIN: "A14", ISBN13: "9780641723445", IsFinished: true, PercentComplete: 100, FinishedAt: ptrTime("2026-10-01T00:00:00Z")},
			},
			byISBN: map[string]int64{"9780641723445": 777},
			// Book 777 is Currently Reading (2) on Hardcover, with a read
			// started before the finish. Audible says finished → the entry
			// moves forward to Read (3).
			userBooks: map[int64]hardcover.UserBook{
				777: {ID: 500, BookID: 777, StatusID: 2, OpenReads: []hardcover.Read{{ID: 1, StartedAt: ptrTime("2026-09-01T00:00:00Z")}}},
			},
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Synced != 1 || fh.statusUpdates[500].statusID != hardcover.StatusRead {
					t.Errorf("result = %+v, status update = %+v, want synced to Read", result, fh.statusUpdates[500])
				}
				if len(fh.inserted) != 0 {
					t.Errorf("expected no insert call for an existing book, got %v", fh.inserted)
				}
			},
		},
		{
			name: "book already read on hardcover stays read, no api call",
			items: []audible.LibraryItem{
				{ASIN: "A15", ISBN13: "9780641723445", IsFinished: true, PercentComplete: 100},
			},
			byISBN: map[string]int64{"9780641723445": 777},
			// Book 777 is already Read (3) on Hardcover. Audible also
			// says finished → Read (3). Status is equal — no API call
			// needed at all.
			userBooks: map[int64]hardcover.UserBook{
				777: {ID: 500, BookID: 777, StatusID: 3},
			},
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Unchanged != 1 {
					t.Errorf("Unchanged = %d, want 1 (already-read, no API call needed)", result.Unchanged)
				}
				if len(fh.inserted) != 0 {
					t.Errorf("expected no API calls for equal status, got %v", fh.inserted)
				}
			},
		},
		{
			name: "finished book passes finished date to hardcover insert",
			items: []audible.LibraryItem{
				{ASIN: "A16", ISBN13: "9780641723445", IsFinished: true, PercentComplete: 100, FinishedAt: ptrTime("2025-10-11T19:34:29.561Z")},
			},
			byISBN: map[string]int64{"9780641723445": 777},
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Synced != 1 {
					t.Fatalf("Synced = %d, want 1", result.Synced)
				}
				got, ok := fh.inserted[777]
				if !ok {
					t.Fatalf("inserted = %v, want an entry for book id 777", fh.inserted)
				}
				if got.userDate == nil {
					t.Error("userDate = nil, want the FinishedAt timestamp passed to the insert")
				}
			},
		},
		{
			name: "in-progress book does not pass a finished date",
			items: []audible.LibraryItem{
				{ASIN: "A17", ISBN13: "9780641723445", IsFinished: false, PercentComplete: 40, FinishedAt: nil},
			},
			byISBN: map[string]int64{"9780641723445": 777},
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Synced != 1 {
					t.Fatalf("Synced = %d, want 1", result.Synced)
				}
				got, ok := fh.inserted[777]
				if !ok {
					t.Fatalf("inserted = %v, want an entry for book id 777", fh.inserted)
				}
				if got.userDate != nil {
					t.Errorf("userDate = %v, want nil for an in-progress book", got.userDate)
				}
			},
		},
		{
			name: "isbn-matched book passes default audio edition to insert",
			items: []audible.LibraryItem{
				{ASIN: "A18", ISBN13: "9780641723445", IsFinished: true, PercentComplete: 100},
			},
			byISBN:        map[string]int64{"9780641723445": 777},
			editionByISBN: map[string]int64{"9780641723445": 999},
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Synced != 1 {
					t.Fatalf("Synced = %d, want 1", result.Synced)
				}
				got, ok := fh.inserted[777]
				if !ok {
					t.Fatalf("inserted = %v, want an entry for book id 777", fh.inserted)
				}
				if got.editionID == nil || *got.editionID != 999 {
					t.Errorf("editionID = %v, want 999 (FindBookByISBN's book.default_audio_edition_id)", got.editionID)
				}
			},
		},
		{
			name: "fuzzy-matched book passes audio edition from FindDefaultEdition to insert",
			items: []audible.LibraryItem{
				{ASIN: "A19", Title: "System Collapse", Author: "Martha Wells", IsFinished: true, PercentComplete: 100},
			},
			// no ISBN — forces the fuzzy fallback path, which resolves the
			// edition via a separate FindDefaultEdition call
			searchResults: map[string][]hardcover.SearchResult{
				"System Collapse": {{ID: 888, Title: "System Collapse", AuthorNames: []string{"Martha Wells"}}},
			},
			audioEditionByBook: map[int64]int64{888: 8889},
			matchConfidence:    0.75,
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Synced != 1 {
					t.Fatalf("Synced = %d, want 1", result.Synced)
				}
				got, ok := fh.inserted[888]
				if !ok {
					t.Fatalf("inserted = %v, want an entry for book id 888", fh.inserted)
				}
				if got.editionID == nil || *got.editionID != 8889 {
					t.Errorf("editionID = %v, want 8889 (from FindDefaultEdition)", got.editionID)
				}
			},
		},
		{
			name: "rated book passes rating to insert",
			items: []audible.LibraryItem{
				{ASIN: "A20", ISBN13: "9780641723445", IsFinished: true, PercentComplete: 100, Rating: intPtr(4)},
			},
			byISBN: map[string]int64{"9780641723445": 777},
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Synced != 1 {
					t.Fatalf("Synced = %d, want 1", result.Synced)
				}
				got, ok := fh.inserted[777]
				if !ok {
					t.Fatalf("inserted = %v, want an entry for book id 777", fh.inserted)
				}
				if got.rating == nil || *got.rating != 4 {
					t.Errorf("rating = %v, want 4", got.rating)
				}
			},
		},
		{
			name: "hardcover error counts as errored, not fatal",
			items: []audible.LibraryItem{
				{ASIN: "A7", ISBN13: "9780641723445", IsFinished: true, PercentComplete: 100},
			},
			byISBN:    map[string]int64{"9780641723445": 777},
			upsertErr: errors.New("hardcover down"),
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Errored != 1 {
					t.Errorf("Errored = %d, want 1", result.Errored)
				}
			},
		},
		{
			name: "fuzzy search api failure is a per-book error not a run abort",
			items: []audible.LibraryItem{
				{ASIN: "A12", Title: "Dune", Author: "Frank Herbert", IsFinished: true, PercentComplete: 100},
			},
			// no ISBN — forces the fuzzy fallback path, where the search
			// itself fails. This must be a per-book error (Errored++), not
			// a fatal run abort, matching how ISBN-search failures are
			// already treated.
			searchErr:       errors.New("search down"),
			matchConfidence: 0.75,
			check: func(t *testing.T, store *state.Store, fh *fakeHardcover, fn *fakeNotifier, result Result) {
				if result.Errored != 1 {
					t.Errorf("Errored = %d, want 1", result.Errored)
				}
				if len(fh.inserted) != 0 {
					t.Errorf("expected no upsert on search failure, got %v", fh.inserted)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fa := &fakeAudible{items: tt.items}
			fh := newFakeHardcover()
			for isbn, id := range tt.byISBN {
				fh.byISBN[isbn] = id
			}
			for isbn, ed := range tt.editionByISBN {
				fh.editionByISBN[isbn] = ed
			}
			for query, results := range tt.searchResults {
				fh.searchResults[query] = results
			}
			for bookID, ed := range tt.audioEditionByBook {
				fh.audioEditionByBook[bookID] = ed
			}
			fh.upsertErr = tt.upsertErr
			fh.searchErr = tt.searchErr
			for bookID, ub := range tt.userBooks {
				fh.userBooks[bookID] = ub
			}
			store := newTestStore(t)
			if tt.seed != nil {
				if err := store.Upsert(*tt.seed); err != nil {
					t.Fatalf("seed store error = %v", err)
				}
			}
			fn := &fakeNotifier{}

			result, err := Run(context.Background(), Deps{Audible: fa, Hardcover: fh, Store: store, Notifier: fn, MatchConfidence: tt.matchConfidence})
			if err != nil {
				t.Fatalf("Run() error = %v, want nil (per-book errors must not fail the run)", err)
			}

			tt.check(t, store, fh, fn, result)
		})
	}
}

// TestRun_FetchLibraryError covers the one case where Run returns a non-nil
// top-level error: a failure to fetch the Audible library at all. Unlike
// per-book failures (Hardcover errors, store errors), this must short-circuit
// the whole pass with nothing synced and no notification sent.
func TestRun_FetchLibraryError(t *testing.T) {
	wantErr := errors.New("audible unavailable")
	fa := &fakeAudible{fetchErr: wantErr}
	fh := newFakeHardcover()
	store := newTestStore(t)
	fn := &fakeNotifier{}

	result, err := Run(context.Background(), Deps{Audible: fa, Hardcover: fh, Store: store, Notifier: fn})
	if !errors.Is(err, wantErr) {
		t.Fatalf("Run() error = %v, want it to wrap %v", err, wantErr)
	}
	if result != (Result{}) {
		t.Errorf("Run() result = %+v, want zero value on fetch failure", result)
	}
	if len(fn.notified) != 0 {
		t.Errorf("notified = %v, want no notifications sent on fetch failure", fn.notified)
	}
}

func TestRun_StopsWhenDailyQuotaExhausted(t *testing.T) {
	fa := &fakeAudible{items: []audible.LibraryItem{
		{ASIN: "A1", ISBN13: "9780641723445", IsFinished: true, PercentComplete: 100},
		{ASIN: "A2", ISBN13: "9780641723452", IsFinished: true, PercentComplete: 100},
	}}
	fh := newFakeHardcover()
	fh.byISBN["9780641723445"] = 777
	fh.byISBN["9780641723452"] = 888
	fh.upsertErr = fmt.Errorf("insert user_book: %w", hardcover.ErrDailyQuotaExhausted)
	store := newTestStore(t)

	result, err := Run(context.Background(), Deps{Audible: fa, Hardcover: fh, Store: store, Notifier: &fakeNotifier{}})
	if !errors.Is(err, hardcover.ErrDailyQuotaExhausted) {
		t.Fatalf("Run() error = %v, want ErrDailyQuotaExhausted", err)
	}
	if result.Errored != 1 {
		t.Errorf("Errored = %d, want 1 (run stops after the first quota failure)", result.Errored)
	}
}

func TestRun_UnmatchedStoresAudibleCover(t *testing.T) {
	fa := &fakeAudible{items: []audible.LibraryItem{
		{ASIN: "A1", Title: "Nowhere", IsFinished: true, PercentComplete: 100, CoverURL: "https://m.media-amazon.com/500.jpg"},
	}}
	store := newTestStore(t)

	if _, err := Run(context.Background(), Deps{Audible: fa, Hardcover: newFakeHardcover(), Store: store, Notifier: &fakeNotifier{}}); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	got, err := store.Get("A1")
	if err != nil || got == nil {
		t.Fatalf("Get(A1) = %v, %v", got, err)
	}
	if !got.Unmatched || got.CoverURL != "https://m.media-amazon.com/500.jpg" {
		t.Errorf("got Unmatched=%v CoverURL=%q, want unmatched with Audible cover", got.Unmatched, got.CoverURL)
	}
}

func TestRun_Progress(t *testing.T) {
	const isbn = "9780641723445"
	const runtime = 10000 // seconds
	inProgress := func(pct float64) audible.LibraryItem {
		return audible.LibraryItem{ASIN: "A1", ISBN13: isbn, PercentComplete: pct, RuntimeSeconds: runtime}
	}

	tests := []struct {
		name         string
		item         audible.LibraryItem
		existing     *hardcover.UserBook // already on Hardcover
		prior        *state.BookState
		wantProgress map[int64]int
		wantResult   Result
	}{
		{
			name:         "new in-progress book gets progress after insert",
			item:         inProgress(56),
			wantProgress: map[int64]int{5001: 5600},
			wantResult:   Result{Synced: 1},
		},
		{
			name:         "new book without runtime gets no progress",
			item:         audible.LibraryItem{ASIN: "A1", ISBN13: isbn, PercentComplete: 56},
			wantProgress: map[int64]int{},
			wantResult:   Result{Synced: 1},
		},
		{
			name:         "existing currently-reading book moves forward",
			item:         inProgress(56),
			existing:     &hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusCurrentlyReading, OpenReads: []hardcover.Read{{ID: 450, Progress: hardcover.ReadProgress{Seconds: 1000}}}},
			wantProgress: map[int64]int{200: 5600},
			wantResult:   Result{Synced: 1},
		},
		{
			name:         "existing progress further along is never lowered",
			item:         inProgress(56),
			existing:     &hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusCurrentlyReading, OpenReads: []hardcover.Read{{ID: 450, Progress: hardcover.ReadProgress{Seconds: 9000}}}},
			wantProgress: map[int64]int{},
			wantResult:   Result{Unchanged: 1},
		},
		{
			name:         "existing Read book is not touched",
			item:         inProgress(56),
			existing:     &hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusRead},
			wantProgress: map[int64]int{},
			wantResult:   Result{Unchanged: 1},
		},
		{
			name:         "existing Want to Read book moves to Currently Reading with progress",
			item:         inProgress(56),
			existing:     &hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusWantToRead},
			wantProgress: map[int64]int{200: 5600},
			wantResult:   Result{Synced: 1},
		},
		{
			name:         "existing Did Not Finish book is not touched",
			item:         inProgress(56),
			existing:     &hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusDidNotFinish},
			wantProgress: map[int64]int{},
			wantResult:   Result{Unchanged: 1},
		},
		{
			name:         "same percent as last sync is skipped",
			item:         inProgress(56),
			existing:     &hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusCurrentlyReading, OpenReads: []hardcover.Read{{ID: 450, Progress: hardcover.ReadProgress{Seconds: 1000}}}},
			prior:        &state.BookState{ASIN: "A1", Status: state.StatusInProgress, PercentComplete: 56, HardcoverBookID: int64Ptr(777)},
			wantProgress: map[int64]int{},
			wantResult:   Result{Unchanged: 1},
		},
		{
			name:         "forward check uses Hardcover edition length",
			item:         inProgress(56),
			existing:     &hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusCurrentlyReading, OpenReads: []hardcover.Read{{ID: 450, Progress: hardcover.ReadProgress{Seconds: 6000}, Length: hardcover.EditionLength{AudioSeconds: 20000}}}, AudioSeconds: 20000},
			wantProgress: map[int64]int{200: 11200}, // 56% of 20000
			wantResult:   Result{Synced: 1},
		},
		{
			name:         "higher percent than last sync is pushed",
			item:         inProgress(70),
			existing:     &hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusCurrentlyReading, OpenReads: []hardcover.Read{{ID: 450, Progress: hardcover.ReadProgress{Seconds: 5600}}}},
			prior:        &state.BookState{ASIN: "A1", Status: state.StatusInProgress, PercentComplete: 56, HardcoverBookID: int64Ptr(777)},
			wantProgress: map[int64]int{200: 7000},
			wantResult:   Result{Synced: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fh := newFakeHardcover()
			fh.byISBN[isbn] = 777
			if tt.existing != nil {
				fh.userBooks[777] = *tt.existing
			}
			store := newTestStore(t)
			if tt.prior != nil {
				if err := store.Upsert(*tt.prior); err != nil {
					t.Fatalf("seed prior: %v", err)
				}
			}

			result, err := Run(context.Background(), Deps{Audible: &fakeAudible{items: []audible.LibraryItem{tt.item}}, Hardcover: fh, Store: store, Notifier: &fakeNotifier{}})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if result != tt.wantResult {
				t.Errorf("result = %+v, want %+v", result, tt.wantResult)
			}
			if fmt.Sprint(fh.progress) != fmt.Sprint(tt.wantProgress) {
				t.Errorf("progress calls = %v, want %v", fh.progress, tt.wantProgress)
			}
		})
	}
}

func TestRun_ProgressFailureStillRecordsInsert(t *testing.T) {
	fh := newFakeHardcover()
	fh.byISBN["9780641723445"] = 777
	fh.progressErr = errors.New("hardcover down")
	store := newTestStore(t)
	item := audible.LibraryItem{ASIN: "A1", ISBN13: "9780641723445", PercentComplete: 56, RuntimeSeconds: 10000}

	result, err := Run(context.Background(), Deps{Audible: &fakeAudible{items: []audible.LibraryItem{item}}, Hardcover: fh, Store: store, Notifier: &fakeNotifier{}})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Synced != 1 {
		t.Errorf("Synced = %d, want 1 (the insert succeeded)", result.Synced)
	}
	got, _ := store.Get("A1")
	if got == nil || got.HardcoverBookID == nil {
		t.Fatalf("state not recorded after insert: %+v", got)
	}
	// Percent is stored as 0 so the next sync retries the progress push.
	if got.PercentComplete != 0 {
		t.Errorf("PercentComplete = %v, want 0 so progress is retried", got.PercentComplete)
	}
}

func TestRun_ASINOnlyItemUsesExactLookup(t *testing.T) {
	fh := newFakeHardcover()
	fh.byASIN = map[string]int64{"B08GB58KD5": 427578}
	fh.searchErr = errors.New("search must not be needed")
	item := audible.LibraryItem{ASIN: "B08GB58KD5", Title: "Project Hail Mary", IsFinished: true, PercentComplete: 100}

	result, err := Run(context.Background(), Deps{Audible: &fakeAudible{items: []audible.LibraryItem{item}}, Hardcover: fh, Store: newTestStore(t), Notifier: &fakeNotifier{}})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Synced != 1 {
		t.Fatalf("result = %+v, want Synced=1 via exact ASIN lookup", result)
	}
	if _, ok := fh.inserted[427578]; !ok {
		t.Errorf("inserted = %v, want book 427578", fh.inserted)
	}
}

func TestRun_SearchUnavailableIsErrorNotUnmatched(t *testing.T) {
	fh := newFakeHardcover()
	fh.searchErr = fmt.Errorf("search books: %w", hardcover.ErrSearchUnavailable)
	store := newTestStore(t)
	item := audible.LibraryItem{ASIN: "B000000001", Title: "Nowhere", IsFinished: true, PercentComplete: 100}

	result, err := Run(context.Background(), Deps{Audible: &fakeAudible{items: []audible.LibraryItem{item}}, Hardcover: fh, Store: store, Notifier: &fakeNotifier{}})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Unmatched != 0 || result.Errored != 1 {
		t.Errorf("result = %+v, want Errored=1 Unmatched=0 so the book retries next sync", result)
	}
	if got, _ := store.Get("B000000001"); got != nil {
		t.Errorf("state = %+v, want nothing recorded", got)
	}
}

// A book shelved as Want to Read on Hardcover moves up once it's started
// on Audible: to Currently Reading while listening, to Read when finished.
// Other statuses are never changed.
func TestRun_PromotesWantToRead(t *testing.T) {
	const isbn = "9780641723445"
	finishedAt := ptrTime("2026-10-01T12:00:00Z")
	tests := []struct {
		name        string
		item        audible.LibraryItem
		statusID    int
		wantUpdate  *upsertCall
		wantCleared []int64
		wantResult  Result
	}{
		{
			name:       "in progress becomes Currently Reading",
			item:       audible.LibraryItem{ASIN: "A1", ISBN13: isbn, PercentComplete: 6, RuntimeSeconds: 10000},
			statusID:   hardcover.StatusWantToRead,
			wantUpdate: &upsertCall{statusID: hardcover.StatusCurrentlyReading},
			wantResult: Result{Synced: 1},
		},
		{
			name:       "finished becomes Read with finish date and rating",
			item:       audible.LibraryItem{ASIN: "A1", ISBN13: isbn, IsFinished: true, PercentComplete: 100, FinishedAt: finishedAt, Rating: intPtr(4)},
			statusID:   hardcover.StatusWantToRead,
			wantUpdate: &upsertCall{statusID: hardcover.StatusRead, rating: intPtr(4), userDate: finishedAt},
			wantResult: Result{Synced: 1},
		},
		{
			name:       "finished without a date and no read identified clears nothing",
			item:       audible.LibraryItem{ASIN: "A1", ISBN13: isbn, IsFinished: true, PercentComplete: 100},
			statusID:   hardcover.StatusWantToRead,
			wantUpdate: &upsertCall{statusID: hardcover.StatusRead},
			wantResult: Result{Synced: 1},
		},
		{
			name:       "Did Not Finish is left alone",
			item:       audible.LibraryItem{ASIN: "A1", ISBN13: isbn, IsFinished: true, PercentComplete: 100, FinishedAt: finishedAt},
			statusID:   hardcover.StatusDidNotFinish,
			wantResult: Result{Unchanged: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fh := newFakeHardcover()
			fh.byISBN[isbn] = 777
			fh.userBooks[777] = hardcover.UserBook{ID: 200, BookID: 777, StatusID: tt.statusID}
			store := newTestStore(t)

			result, err := Run(context.Background(), Deps{Audible: &fakeAudible{items: []audible.LibraryItem{tt.item}}, Hardcover: fh, Store: store, Notifier: &fakeNotifier{}})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if result != tt.wantResult {
				t.Errorf("result = %+v, want %+v", result, tt.wantResult)
			}
			got, updated := fh.statusUpdates[200]
			switch {
			case tt.wantUpdate == nil && updated:
				t.Errorf("status updated to %+v, want untouched", got)
			case tt.wantUpdate != nil && !updated:
				t.Errorf("status not updated, want %+v", *tt.wantUpdate)
			case tt.wantUpdate != nil && describeCall(got) != describeCall(*tt.wantUpdate):
				t.Errorf("status update = %s, want %s", describeCall(got), describeCall(*tt.wantUpdate))
			}
			if fmt.Sprint(fh.clearedDates) != fmt.Sprint(tt.wantCleared) {
				t.Errorf("cleared dates = %v, want %v", fh.clearedDates, tt.wantCleared)
			}
			if len(fh.inserted) != 0 {
				t.Errorf("inserted %v, want no new library entry", fh.inserted)
			}
		})
	}
}

// describeCall prints an upsertCall by value, so pointer fields compare by
// what they point to.
func describeCall(c upsertCall) string {
	out := fmt.Sprintf("status=%d", c.statusID)
	if c.rating != nil {
		out += fmt.Sprintf(" rating=%d", *c.rating)
	}
	if c.userDate != nil {
		out += " date=" + c.userDate.Format(time.RFC3339)
	}
	return out
}

// A book Currently Reading on Hardcover becomes Read once Audible says it
// is finished. Read and Did Not Finish are never changed.
func TestRun_FinishesCurrentlyReading(t *testing.T) {
	const isbn = "9780641723445"
	finishedAt := ptrTime("2026-10-01T12:00:00Z")
	finished := audible.LibraryItem{ASIN: "A1", ISBN13: isbn, IsFinished: true, PercentComplete: 98, FinishedAt: finishedAt, Rating: intPtr(5)}
	undated := audible.LibraryItem{ASIN: "A1", ISBN13: isbn, IsFinished: true, PercentComplete: 98}
	tests := []struct {
		name        string
		item        audible.LibraryItem
		statusID    int
		wantUpdate  *upsertCall
		wantCleared []int64
		wantCreated []int64
		wantResult  Result
	}{
		{"Currently Reading + finished becomes Read with date, no rating", finished, hardcover.StatusCurrentlyReading,
			&upsertCall{statusID: hardcover.StatusRead, userDate: finishedAt}, nil, []int64{9001}, Result{Synced: 1}},
		// No finish time: which read it closes is unknown, so it is held.
		{"Currently Reading + finished without date is held", undated, hardcover.StatusCurrentlyReading,
			nil, nil, nil, Result{Unchanged: 1, Held: 1}},
		{"Read is untouched", finished, hardcover.StatusRead, nil, nil, nil, Result{Unchanged: 1}},
		{"Did Not Finish + finished is untouched", finished, hardcover.StatusDidNotFinish, nil, nil, nil, Result{Unchanged: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fh := newFakeHardcover()
			fh.insertRead = true
			fh.byISBN[isbn] = 777
			fh.existingReads[200] = []int64{500}
			fh.userBooks[777] = hardcover.UserBook{ID: 200, BookID: 777, StatusID: tt.statusID, LastReadDate: ptrTime("2025-01-01T00:00:00Z"),
				OpenReads: []hardcover.Read{{ID: 501, StartedAt: ptrTime("2026-09-01T00:00:00Z")}}}
			store := newTestStore(t)

			result, err := Run(context.Background(), Deps{Audible: &fakeAudible{items: []audible.LibraryItem{tt.item}}, Hardcover: fh, Store: store, Notifier: &fakeNotifier{}})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if result != tt.wantResult {
				t.Errorf("result = %+v, want %+v", result, tt.wantResult)
			}
			got, updated := fh.statusUpdates[200]
			switch {
			case tt.wantUpdate == nil && updated:
				t.Errorf("status updated to %+v, want untouched", got)
			case tt.wantUpdate != nil && !updated:
				t.Errorf("status not updated, want %+v", *tt.wantUpdate)
			case tt.wantUpdate != nil && describeCall(got) != describeCall(*tt.wantUpdate):
				t.Errorf("status update = %s, want %s", describeCall(got), describeCall(*tt.wantUpdate))
			}
			if fmt.Sprint(fh.clearedReads) != fmt.Sprint(tt.wantCleared) || len(fh.clearedDates) != 0 {
				t.Errorf("cleared reads = %v (by entry %v), want %v", fh.clearedReads, fh.clearedDates, tt.wantCleared)
			}
			acts, _ := store.Actions("A1")
			if tt.wantUpdate == nil {
				if len(acts) != 0 {
					t.Errorf("actions = %+v, want none", acts)
				}
				return
			}
			act := onlyAction(t, store, "A1")
			if act.Kind != state.ActionPromoted || act.PrevStatusID != hardcover.StatusCurrentlyReading ||
				!slices.Equal(act.PriorReadIDs, []int64{500}) || !slices.Equal(act.CreatedReadIDs, tt.wantCreated) || act.Rating != nil {
				t.Errorf("action = %+v, want promoted from Currently Reading creating %v", act, tt.wantCreated)
			}
		})
	}
}

// Promoting to Currently Reading writes progress to the read the status
// change returned, not one looked up afterwards (Hardcover lags).
func TestRun_PromoteProgressUsesResponseRead(t *testing.T) {
	const isbn = "9780641723445"
	fh := newFakeHardcover()
	fh.insertRead = true
	fh.byISBN[isbn] = 777
	fh.userBooks[777] = hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusWantToRead, AudioSeconds: 20000}
	item := audible.LibraryItem{ASIN: "A1", ISBN13: isbn, PercentComplete: 6, RuntimeSeconds: 10000}
	runOnce(t, &fakeAudible{items: []audible.LibraryItem{item}}, fh, newTestStore(t))
	if got := fh.readProgress[9001]; got != 1200 {
		t.Errorf("progress on response read 9001 = %d, want 1200 (readProgress %v)", got, fh.readProgress)
	}
	if len(fh.progress) != 0 {
		t.Errorf("SetReadProgress lookups = %v, want none", fh.progress)
	}
}

// Which read a move to Read writes to: a read it created, else the entry's
// open read it finished in place, never a past read the user finished. A
// Currently Reading entry with no open read can't be ordered against the
// finish, so it is held and nothing is written.
func TestRun_FinishTargetsTouchedRead(t *testing.T) {
	const isbn = "9780641723445"
	finished := audible.LibraryItem{ASIN: "A1", ISBN13: isbn, IsFinished: true, PercentComplete: 98, FinishedAt: ptrTime("2026-10-01T00:00:00Z")}
	tests := []struct {
		name         string
		reads        []int64 // reads on the entry before; 400 is a past, dated read
		open         []int64
		readIDsErr   error
		wantFinished int64 // the action's finished-in-place read; -1 for no action
	}{
		{"finished in place: open read recorded", []int64{400, 450}, []int64{450}, nil, 450},
		{"no open read: held", []int64{400, 450}, nil, nil, -1},
		{"prior reads unknown and no open read: held", []int64{400}, nil, errors.New("down"), -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fh := newFakeHardcover()
			fh.finishInPlace = true
			fh.readIDsErr = tt.readIDsErr
			fh.byISBN[isbn] = 777
			var open []hardcover.Read
			for _, id := range tt.open {
				fh.reads[id] = &fakeRead{userBookID: 200}
				open = append(open, hardcover.Read{ID: id, StartedAt: ptrTime("2026-09-01T00:00:00Z")})
			}
			// existingReads already lists open reads; keep ReadIDs from doubling them.
			fh.existingReads[200] = slices.DeleteFunc(slices.Clone(tt.reads), func(id int64) bool { return slices.Contains(tt.open, id) })
			fh.userBooks[777] = hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusCurrentlyReading, OpenReads: open}
			fh.statusResponse = tt.reads
			store := newTestStore(t)
			res := runOnce(t, &fakeAudible{items: []audible.LibraryItem{finished}}, fh, store)
			if len(fh.clearedReads) != 0 || len(fh.clearedDates) != 0 {
				t.Errorf("cleared reads %v, by entry %v; want none for a dated finish", fh.clearedReads, fh.clearedDates)
			}
			if tt.wantFinished < 0 {
				if acts, _ := store.Actions("A1"); len(acts) != 0 || res.Held != 1 {
					t.Errorf("actions = %+v, held %d; want none and held", acts, res.Held)
				}
				return
			}
			if act := onlyAction(t, store, "A1"); act.ReadID != tt.wantFinished || len(act.CreatedReadIDs) != 0 {
				t.Errorf("action = %+v, want finished read %d and nothing created", act, tt.wantFinished)
			}
		})
	}
}

// A Currently Reading entry that also has a tracked re-listen read (the
// user moved it off Read by hand) is finished by the status move, which
// takes precedence over continuing the re-listen.
func TestRun_FinishCurrentlyReadingBeatsTrackedRelisten(t *testing.T) {
	const isbn = "9780641723445"
	fh := newFakeHardcover()
	fh.finishInPlace = true
	fh.byISBN[isbn] = 777
	fh.reads[450] = &fakeRead{userBookID: 200}
	fh.userBooks[777] = hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusCurrentlyReading,
		OpenReads: []hardcover.Read{{ID: 450, StartedAt: ptrTime("2026-10-01T00:00:00Z")}}}
	fh.statusResponse = []int64{450}
	store := newTestStore(t)
	relisten := int64(450)
	book := int64(777)
	if err := store.Upsert(state.BookState{ASIN: "A1", Status: state.StatusInProgress, PercentComplete: 50, HardcoverBookID: &book, RelistenReadID: &relisten}); err != nil {
		t.Fatal(err)
	}
	finishedAt := ptrTime("2026-11-08T00:00:00Z")
	item := audible.LibraryItem{ASIN: "A1", ISBN13: isbn, IsFinished: true, PercentComplete: 100, FinishedAt: finishedAt}
	runOnce(t, &fakeAudible{items: []audible.LibraryItem{item}}, fh, store)
	if got := fh.statusUpdates[200]; got.statusID != hardcover.StatusRead {
		t.Errorf("status update = %+v, want Read", got)
	}
	if got, _ := store.Get("A1"); got.RelistenReadID != nil {
		t.Errorf("RelistenReadID = %v, want cleared", *got.RelistenReadID)
	}
}
