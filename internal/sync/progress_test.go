package sync

import (
	"errors"
	"fmt"
	"testing"

	"github.com/kbuechl/audible-hardcover-sync/internal/audible"
	"github.com/kbuechl/audible-hardcover-sync/internal/hardcover"
	"github.com/kbuechl/audible-hardcover-sync/internal/state"
)

// Hardcover adds a read to a book inserted as Currently Reading, but lists
// it only a moment later. Progress must go to that read, not a second one.
func TestRun_InsertProgressAddsNoDuplicateRead(t *testing.T) {
	fh := newFakeHardcover()
	fh.insertRead = true
	fh.byASIN = map[string]int64{"A1": 777}
	runOnce(t, &fakeAudible{items: []audible.LibraryItem{{ASIN: "A1", PercentComplete: 56, RuntimeSeconds: 10000}}}, fh, newTestStore(t))
	if len(fh.progressReads) != 0 {
		t.Errorf("duplicate reads added = %v, want none", fh.progressReads)
	}
	if got := fh.readProgress[9001]; got != 5600 {
		t.Errorf("progress on the inserted read = %v, want 5600", got)
	}
}

// itemA1 is a 10000-second book on Audible.
func itemA1(pct float64) audible.LibraryItem {
	return audible.LibraryItem{ASIN: "A1", PercentComplete: pct, RuntimeSeconds: 10000}
}

func runA1(t *testing.T, fh *fakeHardcover, store *state.Store, item audible.LibraryItem) Result {
	t.Helper()
	fh.byASIN = map[string]int64{"A1": 777}
	return runOnce(t, &fakeAudible{items: []audible.LibraryItem{item}}, fh, store)
}

func TestRun_InsertProgressUsesResponseLength(t *testing.T) {
	const isbn = "9780641723445"
	tests := []struct {
		name        string
		length      hardcover.EditionLength
		runtime     int
		wantSeconds int
		wantPages   int
	}{
		{"audiobook", hardcover.EditionLength{AudioSeconds: 20000}, 10000, 10000, 0},
		{"audiobook with pages", hardcover.EditionLength{AudioSeconds: 20000, Pages: 435}, 10000, 10000, 0},
		{"print", hardcover.EditionLength{Pages: 435}, 10000, 0, 217},
		{"print, Audible runtime unknown", hardcover.EditionLength{Pages: 435}, 0, 0, 217},
		{"no length", hardcover.EditionLength{}, 10000, 5000, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fh := newFakeHardcover()
			fh.insertRead = true
			fh.byISBN[isbn], fh.editionByISBN[isbn] = 777, 42
			fh.editions[42] = tt.length
			item := itemA1(50)
			item.ISBN13, item.RuntimeSeconds = isbn, tt.runtime
			runA1(t, fh, newTestStore(t), item)
			if fh.readProgress[9001] != tt.wantSeconds || fh.readPages[9001] != tt.wantPages {
				t.Errorf("read 9001 = %d s, %d pages; want %d, %d", fh.readProgress[9001], fh.readPages[9001], tt.wantSeconds, tt.wantPages)
			}
		})
	}
}

func TestRun_CurrentlyReadingPrintProgress(t *testing.T) {
	tests := []struct {
		name      string
		pages     int // on Hardcover
		seconds   int
		runtime   int
		wantPages map[int64]int
	}{
		{"moves forward in pages", 100, 0, 10000, map[int64]int{200: 217}},
		{"works without a runtime", 100, 0, 0, map[int64]int{200: 217}},
		{"never lowered", 300, 0, 10000, map[int64]int{}},
		{"same page is not resent", 217, 0, 10000, map[int64]int{}},
		{"stored seconds are not compared with pages", 100, 9000, 10000, map[int64]int{200: 217}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fh := newFakeHardcover()
			fh.audioEdition[777] = 42
			fh.userBooks[777] = hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusCurrentlyReading,
				Pages: 435, EditionID: int64Ptr(7), ProgressPages: tt.pages, ProgressSeconds: tt.seconds}
			item := itemA1(50)
			item.RuntimeSeconds = tt.runtime
			runA1(t, fh, newTestStore(t), item)
			if fmt.Sprint(fh.pages) != fmt.Sprint(tt.wantPages) || len(fh.progress) != 0 {
				t.Errorf("pages = %v, seconds = %v; want pages %v", fh.pages, fh.progress, tt.wantPages)
			}
			if len(fh.entryEdition) != 0 {
				t.Errorf("edition changed: %v", fh.entryEdition)
			}
		})
	}
}

func TestRelisten_PrintEditionProgress(t *testing.T) {
	restart := ptrTime("2026-10-18T05:29:00Z")
	existing := readBook("2026-06-27")
	existing.AudioSeconds, existing.Pages = 0, 400
	fh, store := newRelistenFixture(t, existing, nil)
	fh.audioEdition[777] = 42
	sync := func(pct float64) *fakeRead {
		runOnce(t, &fakeAudible{items: []audible.LibraryItem{relistenItem(pct, false, restart)}}, fh, store)
		return fh.reads[9001]
	}
	if r := sync(2); r == nil || r.progressPages != 8 || r.progressSeconds != 0 {
		t.Fatalf("started read = %+v, want 8 pages", r)
	}
	if r := sync(50); r.progressPages != 200 {
		t.Errorf("continued read = %+v, want 200 pages", r)
	}
	fh.reads[9001].progressPages = 300 // moved on by another app
	if r := sync(60); r.progressPages != 300 {
		t.Errorf("read = %+v, want 300 pages kept", r)
	}
	if bs, _ := store.Get("A1"); bs.RelistenReadID == nil || bs.PercentComplete != 60 {
		t.Errorf("state = %+v, want the read still tracked at 60%%", bs)
	}
	if len(fh.entryEdition) != 0 {
		t.Errorf("edition changed on a Read entry: %v", fh.entryEdition)
	}
}

func TestRun_PromoteSwitchesToAudioEdition(t *testing.T) {
	const audio = int64(42)
	printBook := hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusWantToRead, Pages: 400, EditionID: int64Ptr(7)}
	noEdition := hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusWantToRead}
	audiobook := hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusWantToRead, EditionID: int64Ptr(8), Audiobook: true}
	finished := audible.LibraryItem{ASIN: "A1", IsFinished: true, PercentComplete: 100, FinishedAt: ptrTime("2026-10-01T00:00:00Z")}
	finishedCR := printBook
	finishedCR.StatusID = hardcover.StatusCurrentlyReading

	tests := []struct {
		name        string
		item        audible.LibraryItem
		existing    hardcover.UserBook
		setup       func(*fakeHardcover)
		wantSwitch  bool
		wantPrev    int64
		wantSeconds int // on read 9001
		wantPages   int
	}{
		{"print, started", itemA1(50), printBook, nil, true, 7, 10000, 0},
		{"print, finished", finished, printBook, nil, true, 7, 0, 0},
		{"no edition", itemA1(50), noEdition, nil, true, 0, 10000, 0},
		{"already an audiobook", itemA1(50), audiobook, nil, false, 0, 5000, 0},
		{"no audio edition", itemA1(50), printBook, func(f *fakeHardcover) { f.audioEdition = nil; f.audioEditionByBook[777] = 99 }, false, 0, 0, 200},
		{"lookup error", itemA1(50), printBook, func(f *fakeHardcover) { f.audioErr = errors.New("down") }, false, 0, 0, 200},
		{"has a read", itemA1(50), printBook, func(f *fakeHardcover) { f.existingReads[200] = []int64{600} }, false, 0, 0, 0},
		{"reads unknown", itemA1(50), printBook, func(f *fakeHardcover) { f.readIDsErr = errors.New("down") }, false, 0, 0, 0},
		{"Currently Reading finished", finished, finishedCR, nil, false, 0, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fh, store := newFakeHardcover(), newTestStore(t)
			fh.insertRead = true
			fh.userBooks[777] = tt.existing
			fh.audioEdition[777] = audio
			fh.editions[audio] = hardcover.EditionLength{AudioSeconds: 20000}
			if tt.setup != nil {
				tt.setup(fh)
			}
			runA1(t, fh, store, tt.item)

			call, moved := fh.statusUpdates[200]
			if !moved || (call.editionID != nil) != tt.wantSwitch || tt.wantSwitch && *call.editionID != audio {
				t.Errorf("status update = %+v (moved %v), want switch %v", call, moved, tt.wantSwitch)
			}
			if fh.readProgress[9001] != tt.wantSeconds || fh.readPages[9001] != tt.wantPages {
				t.Errorf("read 9001 = %d s, %d pages; want %d, %d", fh.readProgress[9001], fh.readPages[9001], tt.wantSeconds, tt.wantPages)
			}
			wantSet := int64(0)
			if tt.wantSwitch {
				wantSet = audio
			}
			if act := onlyAction(t, store, "A1"); act.SetEditionID != wantSet || act.PrevEditionID != tt.wantPrev {
				t.Errorf("action editions = set %d prev %d, want %d, %d", act.SetEditionID, act.PrevEditionID, wantSet, tt.wantPrev)
			}
		})
	}
}

// Moving a Want to Read entry up must not lower progress the user already
// has on its open read.
func TestRun_PromoteNeverLowersOpenRead(t *testing.T) {
	fh := newFakeHardcover()
	fh.reads[450] = &fakeRead{userBookID: 200, progressPages: 300}
	fh.existingReads[200] = []int64{450}
	fh.userBooks[777] = hardcover.UserBook{ID: 200, BookID: 777, StatusID: hardcover.StatusWantToRead, Pages: 400}
	runA1(t, fh, newTestStore(t), itemA1(10))
	if got := fh.reads[450].progressPages; got != 300 {
		t.Errorf("open read = %d pages, want 300 kept", got)
	}
	if fh.statusUpdates[200].statusID != hardcover.StatusCurrentlyReading {
		t.Errorf("status = %+v, want Currently Reading", fh.statusUpdates[200])
	}
}
