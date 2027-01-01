// internal/sync/sync.go
package sync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/kbuechl/audible-hardcover-sync/internal/audible"
	"github.com/kbuechl/audible-hardcover-sync/internal/hardcover"
	"github.com/kbuechl/audible-hardcover-sync/internal/matcher"
	"github.com/kbuechl/audible-hardcover-sync/internal/state"
)

// AudibleClient is the subset of the audible package's client needed to
// run a sync pass, narrowed so this package can be tested against a fake.
type AudibleClient interface {
	FetchLibrary(ctx context.Context) ([]audible.LibraryItem, error)
}

// HardcoverClient is the subset of the hardcover package's client needed to
// run a sync pass, narrowed so this package can be tested against a fake.
type HardcoverClient interface {
	FindBookByISBN(ctx context.Context, isbn, asin string) (hardcover.BookMatch, bool, error)
	FindDefaultEdition(ctx context.Context, bookID int64) (*int64, error)
	FindAudioEdition(ctx context.Context, bookID int64) (*int64, error)
	SearchBooks(ctx context.Context, query string, perPage int) ([]hardcover.SearchResult, error)
	FetchUserBooks(ctx context.Context) (map[int64]hardcover.UserBook, error)
	InsertUserBook(ctx context.Context, bookID int64, statusID int, rating *int, userDate *time.Time, editionID *int64) (hardcover.Entry, error)
	SetReadProgress(ctx context.Context, userBookID int64, percent float64, runtimeSeconds int) (written bool, err error)
	StartRead(ctx context.Context, userBookID int64, startedAt time.Time, p hardcover.Progress) (int64, error)
	UpdateReadProgress(ctx context.Context, readID int64, p hardcover.Progress) error
	FinishRead(ctx context.Context, readID int64, finishedAt time.Time) error
	ClearFinishDate(ctx context.Context, userBookID int64) error
	ClearReadFinishDate(ctx context.Context, readID int64) error
	UpdateUserBookStatus(ctx context.Context, userBookID int64, statusID int, rating *int, userDate *time.Time, editionID *int64) (hardcover.Entry, error)
	ReadIDs(ctx context.Context, userBookID int64) ([]int64, error)
}

// Notifier delivers a notification for library items that could not be
// matched to a Hardcover book via ISBN. internal/notify implements this
// for real; sync.Run only depends on the interface shape.
type Notifier interface {
	NotifyUnmatched(ctx context.Context, items []state.BookState) error
	// Configured reports whether a message could be delivered at all.
	Configured() bool
	// NotifyReview says count books are waiting for the user's review.
	NotifyReview(ctx context.Context, count int) error
	// NotifyFinished asks the user to rate books they finished. It fails
	// only when no service accepted the message; attempted then says
	// whether any service was actually sent it.
	NotifyFinished(ctx context.Context, books []state.FinishedBook) (attempted bool, err error)
}

// Deps bundles Run's dependencies so they can be swapped for fakes in tests.
type Deps struct {
	Audible   AudibleClient
	Hardcover HardcoverClient
	Store     *state.Store
	Notifier  Notifier
	// MatchConfidence is the minimum matcher.BestMatch score (0.0-1.0)
	// required to auto-accept a fuzzy title/author match when ISBN
	// resolution fails, and to write it to the user's Hardcover library
	// unattended. Lower values (e.g. the "loose" preset, 0.55) trade
	// recall for a real, if modest, false-positive risk on unrelated
	// short/common-word titles — see internal/matcher's confidence
	// scoring docs. This is a deliberate per-user choice; the default
	// ("strict", 0.95) is nowhere near that risk zone.
	MatchConfidence float64
	// SyncMode decides which undecided books sync (ModeAll and friends);
	// empty behaves as ModeAll.
	SyncMode string
	// AskKids holds undecided books shared with a kids profile for the
	// user's review, whatever SyncMode says.
	AskKids bool
	// FinishedNotify queues a message for each book the sync marks finished
	// on Hardcover; NotifyFinished sends it.
	FinishedNotify bool
	// StartDate, when set, is the first-sync start date: a book seen for
	// the first time whose activity predates it is recorded as a baseline
	// and not written to Hardcover. Nil syncs everything (installs from
	// before start dates existed).
	StartDate *time.Time
}

// Policy is the review policy the sync gates with.
func (d Deps) Policy() Policy { return Policy{Mode: d.SyncMode, AskKids: d.AskKids} }

// Result summarizes the outcome of a sync pass.
type Result struct {
	Synced    int
	Unchanged int
	Unmatched int
	Errored   int
	Waiting   int // held for the user's review
	Skipped   int // Not wanted, or shared under skip_shared
	Held      int // activity the sync couldn't place, left for a person
	Baseline  int // first seen with activity before the start date
	Deferred  int // changed, but its listening date couldn't be looked up: retried next sync

	// KidsShared counts the waiting books shared with a kids profile
	// (included in Waiting).
	KidsShared int
}

// Run performs one sync pass: for each Audible library item, it computes
// the desired Hardcover status, diffs it against stored state, resolves a
// Hardcover book ID (reuse of a previously resolved cached ID, ISBN-exact
// match, or a confidence-scored fuzzy fallback when ISBN matching produces
// nothing), upserts the Hardcover reading status, and persists the new
// state. Items that cannot be matched are marked unmatched and, if not
// already notified, batched into a single notification at the end of the
// pass. A per-book failure increments Result.Errored and is logged, but
// never fails the run — only a failure to fetch the Audible library at all,
// or Hardcover's daily request quota running out, returns a non-nil error.
func Run(ctx context.Context, d Deps) (Result, error) {
	var result Result

	if !finishedOn(d) {
		if err := clearFinished(d.Store); err != nil {
			slog.Error("clear finished messages", "error", err)
		}
	}

	items, err := d.Audible.FetchLibrary(ctx)
	if err != nil {
		return result, err
	}

	// Fetch all of the user's existing Hardcover library entries in one
	// query so we can check status in memory — avoiding a per-book
	// FindUserBook query for every item, and enabling the "never
	// downgrade" rule (a book already marked Read on Hardcover is never
	// downgraded to Currently Reading just because the Audible audiobook
	// is still in progress).
	userBooks, err := d.Hardcover.FetchUserBooks(ctx)
	if err != nil {
		return result, fmt.Errorf("fetch hardcover user books: %w", err)
	}

	var newlyUnmatched []state.BookState
	runStart := now().Add(-time.Second)

	// Date the books whose state changed (one request per few dozen).
	// Books whose lookup failed wait for the next sync, untouched.
	undatable := dateChanged(ctx, d, items)

	for _, item := range items {
		status, statusID, ok := desiredStatus(item)
		if !ok {
			continue // not started yet — nothing to sync
		}

		if undatable[item.ASIN] {
			result.Deferred++
			continue
		}

		prior, err := d.Store.Get(item.ASIN)
		if err != nil {
			slog.Error("read prior state", "asin", item.ASIN, "error", err)
			result.Errored++
			continue
		}
		// Evidence is kept whatever happens to the book next, so a skip,
		// a review or a restart never loses a completion or a reset.
		if prior != nil {
			var hcCompleted *time.Time
			if prior.HardcoverBookID != nil {
				hcCompleted = userBooks[*prior.HardcoverBookID].LastReadDate
			}
			e := observe(item, status, prior, hcCompleted)
			recordEvidence(d, item.ASIN, e, false)
			apply(prior, e)
		}

		// Every book the sync would act on is listed for review, and held
		// or skipped books get no Hardcover writes at all.
		rb, ok := seeReviewBook(d.Store, item, status)
		if !ok {
			result.Errored++ // decision unknown: no Hardcover writes
			continue
		}
		if !allowed(d.Policy(), item, rb) {
			if d.Policy().holds(item.Shared, item.KidsShared, decisionOf(rb)) {
				result.Waiting++
				if item.KidsShared {
					result.KidsShared++
				}
			} else {
				result.Skipped++
			}
			continue
		}

		importing := false
		if prior == nil || baselineOnly(prior) {
			handled, recorded := startDateBaseline(d, item, status, prior)
			if handled {
				if recorded {
					result.Baseline++
				}
				continue
			}
			// A baseline now on or after the start date syncs once.
			importing = prior != nil
		}

		if !importing && prior != nil && !prior.Unmatched && prior.Status == status && !progressedSince(item, status, prior) {
			if prior.HardcoverBookID != nil {
				markSynced(d, item, rb)
			}
			result.Unchanged++
			continue
		}

		resolved, resolvedErr := resolveBookID(ctx, d, item, prior)
		if resolvedErr != nil {
			slog.Error("resolve hardcover book id", "asin", item.ASIN, "error", resolvedErr)
			result.Errored++
			if errors.Is(resolvedErr, hardcover.ErrDailyQuotaExhausted) {
				return result, resolvedErr
			}
			continue
		}
		if resolved.BookID == 0 {
			bs := state.BookState{
				ASIN:              item.ASIN,
				Title:             item.Title,
				Author:            item.Author,
				Status:            status,
				PercentComplete:   item.PercentComplete,
				Unmatched:         true,
				NotifiedUnmatched: prior != nil && prior.NotifiedUnmatched,
				CoverURL:          item.CoverURL,
			}
			if err := d.Store.Upsert(bs); err != nil {
				slog.Error("persist unmatched state", "asin", item.ASIN, "error", err)
				result.Errored++
				continue
			}
			result.Unmatched++
			if !bs.NotifiedUnmatched {
				newlyUnmatched = append(newlyUnmatched, bs)
			}
			continue
		}

		bookID := resolved.BookID

		// If the book is already in the user's Hardcover library (any
		// status), never change its status, rating or dates. This means a
		// book read in print and marked Read on Hardcover won't be
		// downgraded when the audiobook is in-progress on Audible, a
		// manually-set rating won't be overwritten, and a manually-set
		// finish date won't be clobbered. The exceptions are listening
		// progress on a Currently Reading book, which only moves forward,
		// and re-listens, which add a new read (see syncExisting).
		if existing, hasExisting := userBooks[bookID]; hasExisting {
			markSynced(d, item, rb)
			changed := syncExisting(ctx, d, item, status, existing, prior, bookID)
			if prior == nil {
				// First sight of the book: its evidence starts here.
				recordEvidence(d, item.ASIN, observe(item, status, nil, existing.LastReadDate), false)
			}
			if changed {
				result.Synced++
				// The only write for a book finished on Audible is the
				// finish itself. Only a promotion sends Audible's rating.
				if status == state.StatusFinished {
					ratingSent := existing.StatusID == hardcover.StatusWantToRead && item.Rating != nil
					queueFinished(d, item, prior, existing.Rated || ratingSent, existing.Slug)
				}
			} else {
				result.Unchanged++
			}
			continue
		}

		// userDate is the finished-listening date from Audible, passed to
		// Hardcover as user_date (the "end date" in the reading log).
		// Only set for finished books — in-progress books have no end date.
		var userDate *time.Time
		if status == state.StatusFinished {
			userDate = completionDate(item)
		}

		// New book — insert it with status, edition, date, and rating.
		entry, err := d.Hardcover.InsertUserBook(ctx, bookID, statusID, item.Rating, userDate, resolved.EditionID)
		if err != nil {
			slog.Error("insert hardcover user_book", "asin", item.ASIN, "book_id", bookID, "error", err)
			result.Errored++
			if errors.Is(err, hardcover.ErrDailyQuotaExhausted) {
				return result, err
			}
			continue
		}

		slog.Info("added book to hardcover", "title", item.Title, "book_id", bookID, "status", status)
		markSynced(d, item, rb)
		if status == state.StatusFinished {
			queueFinished(d, item, prior, item.Rating != nil, entry.Slug)
		}

		// Audible can mark a book finished without a date (e.g. "mark as
		// finished" partway through). Hardcover would fill in today, so the
		// date is cleared instead, on the read the insert returned: a lookup
		// can still miss it. A failure here is only logged.
		if status == state.StatusFinished && userDate == nil {
			var err error
			if readID := newestRead(entry.ReadIDs()); readID != 0 {
				err = d.Hardcover.ClearReadFinishDate(ctx, readID)
			} else {
				err = d.Hardcover.ClearFinishDate(ctx, entry.ID)
			}
			if err != nil {
				slog.Error("clear hardcover finish date", "asin", item.ASIN, "book_id", bookID, "error", err)
			}
		}

		// The book itself is on Hardcover now, so a progress failure is
		// only logged. Recording 0% makes the next sync retry the push.
		recordedPercent := item.PercentComplete
		if status == state.StatusInProgress {
			if err := setEntryProgress(ctx, d, item, entry); err != nil {
				slog.Error("set hardcover progress", "asin", item.ASIN, "book_id", bookID, "error", err)
				recordedPercent = 0
			}
		}

		// Every read the insert returned was made by this sync. A read
		// SetReadProgress adds later is not claimed: Remove deletes the
		// whole entry anyway, so at worst its preview over-counts.
		recordAction(d, state.SyncAction{
			ASIN: item.ASIN, Kind: state.ActionInserted, UserBookID: entry.ID,
			Rating: item.Rating, CreatedReadIDs: entry.ReadIDs(),
		})

		if err := d.Store.Upsert(state.BookState{
			ASIN:            item.ASIN,
			Status:          status,
			PercentComplete: recordedPercent,
			HardcoverBookID: &bookID,
		}); err != nil {
			slog.Error("persist synced state", "asin", item.ASIN, "error", err)
			result.Errored++
			continue
		}
		recordEvidence(d, item.ASIN, observe(item, status, nil, nil), false)
		release(d, item.ASIN)
		result.Synced++
	}

	if held, err := d.Store.Held(); err == nil {
		for _, h := range held {
			if !h.HeldAt.Before(runStart.Truncate(time.Second)) {
				result.Held++
			}
		}
	}

	if len(newlyUnmatched) > 0 {
		if err := d.Notifier.NotifyUnmatched(ctx, newlyUnmatched); err != nil {
			slog.Error("send unmatched notification", "error", err)
		} else {
			for _, bs := range newlyUnmatched {
				if err := d.Store.MarkNotified(bs.ASIN); err != nil {
					slog.Error("mark notified", "asin", bs.ASIN, "error", err)
				}
			}
		}
	}

	return result, nil
}

func desiredStatus(item audible.LibraryItem) (status state.Status, statusID int, ok bool) {
	switch {
	case item.IsFinished, isTailReplay(item), nearlyFinished(item):
		return state.StatusFinished, hardcover.StatusRead, true
	case item.PercentComplete > 0:
		return state.StatusInProgress, hardcover.StatusCurrentlyReading, true
	default:
		return state.StatusNotStarted, 0, false
	}
}

// resolveBookID returns a zero hardcover.BookMatch (with no error) when the
// item cannot be matched and should be routed to the unmatched flow —
// never an error in that case.
func resolveBookID(ctx context.Context, d Deps, item audible.LibraryItem, prior *state.BookState) (hardcover.BookMatch, error) {
	if prior != nil && prior.HardcoverBookID != nil {
		return hardcover.BookMatch{BookID: *prior.HardcoverBookID}, nil
	}

	// Look up by ISBN and/or ASIN exactly. Most Audible items have only
	// an ASIN, which Hardcover editions also carry.
	isbn, _ := matcher.BestISBN(matcher.AudibleItem{ASIN: item.ASIN, ISBN13: item.ISBN13, ISBN10: item.ISBN10})
	if isbn != "" || item.ASIN != "" {
		// FindBookByISBN returns book_id AND edition_id (preferred audio)
		// in a single query — no separate FindDefaultEdition call needed.
		match, found, err := d.Hardcover.FindBookByISBN(ctx, isbn, item.ASIN)
		if err != nil {
			return hardcover.BookMatch{}, err
		}
		if found {
			return match, nil
		}
	}

	// Neither identifier is in Hardcover's catalog — try a
	// confidence-scored fuzzy fallback before giving up to the manual-match
	// path.
	return resolveByFuzzyMatch(ctx, d, item)
}

// resolveByFuzzyMatch searches Hardcover by title and, if the best-scoring
// candidate clears d.MatchConfidence, returns its book ID. Returns a zero
// hardcover.BookMatch (with no error) whenever there's no confident match,
// routing the item to the unmatched/manual-match flow exactly like a
// failed ISBN lookup. When a book is matched, it also tries to find the
// audiobook edition by ASIN (falling back to any edition with audio).
func resolveByFuzzyMatch(ctx context.Context, d Deps, item audible.LibraryItem) (hardcover.BookMatch, error) {
	results, err := d.Hardcover.SearchBooks(ctx, item.Title, 10)
	if err != nil {
		return hardcover.BookMatch{}, err
	}
	if len(results) == 0 {
		return hardcover.BookMatch{}, nil
	}

	candidates := make([]matcher.CandidateInfo, len(results))
	for i, r := range results {
		author := ""
		if len(r.AuthorNames) > 0 {
			author = r.AuthorNames[0]
		}
		candidates[i] = matcher.CandidateInfo{Title: r.Title, Author: author}
	}

	idx, score, ok := matcher.BestMatch(item.Title, item.Author, candidates)
	if !ok || score < d.MatchConfidence {
		return hardcover.BookMatch{}, nil
	}

	bookID := results[idx].ID
	// Try to find the audiobook edition for this fuzzy-matched book.
	editionID, _ := d.Hardcover.FindDefaultEdition(ctx, bookID)
	return hardcover.BookMatch{BookID: bookID, EditionID: editionID}, nil
}
