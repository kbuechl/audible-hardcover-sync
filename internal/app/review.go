package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kbuechl/audible-hardcover-sync/internal/hardcover"

	"github.com/kbuechl/audible-hardcover-sync/internal/state"
	syncpkg "github.com/kbuechl/audible-hardcover-sync/internal/sync"
)

// Review list filters.
const (
	ReviewWaiting   = "waiting"
	ReviewSynced    = "synced"
	ReviewNotWanted = "not_wanted"
)

// ReviewItem is one book on the Review page.
type ReviewItem struct {
	ASIN            string
	Title, Author   string
	CoverURL        string
	Shared          bool
	Status          state.Status
	PercentComplete float64
	Decision        state.Decision
	CanRemove       bool // the sync has written this book to Hardcover
}

// ReviewBooks lists books for the Review page. filter is waiting, synced
// or not_wanted; q is a case-insensitive title substring.
func (a *App) ReviewBooks(filter, q string) ([]ReviewItem, error) {
	var books []state.ReviewBook
	var err error
	switch filter {
	case ReviewSynced:
		books, err = a.store.ListReview(state.DecisionSync)
	case ReviewNotWanted:
		books, err = a.store.ListReview(state.DecisionNotWanted)
	case ReviewWaiting:
		books, err = a.waitingBooks()
	default:
		return nil, fmt.Errorf("unknown review filter %q", filter)
	}
	if err != nil {
		return nil, err
	}
	q = strings.ToLower(strings.TrimSpace(q))
	items := make([]ReviewItem, 0, len(books))
	for _, b := range books {
		if q != "" && !strings.Contains(strings.ToLower(b.Title), q) {
			continue
		}
		can, err := a.store.HasActions(b.ASIN)
		if err != nil {
			return nil, err
		}
		items = append(items, ReviewItem{
			ASIN: b.ASIN, Title: b.Title, Author: b.Author, CoverURL: b.CoverURL,
			Shared: b.Shared, Status: b.Status, PercentComplete: b.PercentComplete,
			Decision: b.Decision, CanRemove: can,
		})
	}
	return items, nil
}

// waitingBooks returns the undecided books the current mode holds.
func (a *App) waitingBooks() ([]state.ReviewBook, error) {
	p, err := a.Preferences()
	if err != nil {
		return nil, err
	}
	undecided, err := a.store.ListReview(state.DecisionNone)
	if err != nil {
		return nil, err
	}
	var out []state.ReviewBook
	for _, b := range undecided {
		if syncpkg.Held(p.SyncMode, b.Shared, b.Decision) {
			out = append(out, b)
		}
	}
	return out, nil
}

// WaitingCount is the number of books waiting for the user's review.
func (a *App) WaitingCount() (int, error) {
	books, err := a.waitingBooks()
	return len(books), err
}

// SetReviewDecision records d for every ASIN. An unknown ASIN wraps
// state.ErrUnknownASIN and changes nothing.
func (a *App) SetReviewDecision(asins []string, d state.Decision) error {
	return a.store.SetDecision(asins, d)
}

// HiddenFromMatches returns the ASINs among asins that the Matches list
// should not show: Not wanted books, and books held under the current mode.
func (a *App) HiddenFromMatches(asins []string) (map[string]bool, error) {
	p, err := a.Preferences()
	if err != nil {
		return nil, err
	}
	hidden := map[string]bool{}
	for _, asin := range asins {
		rb, err := a.store.ReviewBook(asin)
		if err != nil {
			return nil, err
		}
		// A book with no row is undecided and not shared.
		shared, d := false, state.DecisionNone
		if rb != nil {
			shared, d = rb.Shared, rb.Decision
		}
		if d == state.DecisionNotWanted || syncpkg.Held(p.SyncMode, shared, d) {
			hidden[asin] = true
		}
	}
	return hidden, nil
}

// ErrNothingToRemove means the sync has logged no Hardcover write for the
// book, so there is nothing for Remove to undo.
var ErrNothingToRemove = errors.New("the sync has not added this book to Hardcover")

// hardcoverRemover is the part of the Hardcover client Remove uses.
type hardcoverRemover interface {
	UserBookDetails(ctx context.Context, userBookID int64) (*hardcover.UserBookDetails, error)
	DeleteUserBook(ctx context.Context, userBookID int64) error
	DeleteRead(ctx context.Context, readID int64) error
	UpdateUserBookStatus(ctx context.Context, userBookID int64, statusID int, rating *int, userDate *time.Time, editionID *int64) (hardcover.Entry, error)
	ClearReadFinishDate(ctx context.Context, readID int64) error
}

func (a *App) remover() (hardcoverRemover, error) {
	if a.removeHC != nil {
		return a.removeHC, nil
	}
	hc := a.Hardcover()
	if hc == nil {
		return nil, errors.New("connect Hardcover first")
	}
	return hc, nil
}

// RemovePreview tells the user what Remove will take off Hardcover:
// Deletes is what the sync wrote, AlsoDeletes is data the user added
// themselves that goes with it.
type RemovePreview struct {
	Deletes     []string
	AlsoDeletes []string
	// Plan identifies exactly what this preview would delete. Remove takes
	// it back and refuses when the plan has changed since.
	Plan string
}

// actionsFor returns the logged writes for asin, or ErrNothingToRemove.
func (a *App) actionsFor(asin string) ([]state.SyncAction, error) {
	acts, err := a.store.Actions(asin)
	if err != nil {
		return nil, err
	}
	if len(acts) == 0 {
		return nil, ErrNothingToRemove
	}
	return acts, nil
}

// ErrPlanChanged means what Remove would delete is not the plan the caller
// was shown, or no plan was given: the plan must be previewed again.
var ErrPlanChanged = errors.New("what Remove would delete has changed since it was shown: open Remove again to check it")

// PreviewRemove describes what Remove(asin) would delete. Its Plan is what
// Remove must be given to delete it.
func (a *App) PreviewRemove(ctx context.Context, asin string) (RemovePreview, error) {
	acts, err := a.actionsFor(asin)
	if err != nil {
		return RemovePreview{}, err
	}
	hc, err := a.remover()
	if err != nil {
		return RemovePreview{}, err
	}
	p, _, err := previewRemove(ctx, hc, acts)
	return p, err
}

// planFingerprint identifies a Remove plan: the logged writes it undoes
// (with their entry and read ids), the Hardcover entry as it stands (rating,
// review, notes, edition, read ids) and what the user is told it deletes.
// A replacement read with the same summary changes it.
func planFingerprint(acts []state.SyncAction, d *hardcover.UserBookDetails, p RemovePreview) string {
	b, _ := json.Marshal(struct {
		Acts        []state.SyncAction
		Entry       *hardcover.UserBookDetails
		Deletes     []string
		AlsoDeletes []string
	}{acts, d, p.Deletes, p.AlsoDeletes})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// previewRemove builds the preview of undoing acts, with the entry it read
// (nil when nothing deletes the entry or it is already gone).
func previewRemove(ctx context.Context, hc hardcoverRemover, acts []state.SyncAction) (RemovePreview, *hardcover.UserBookDetails, error) {
	p, d, err := describeRemove(ctx, hc, acts)
	if err != nil {
		return RemovePreview{}, nil, err
	}
	p.Plan = planFingerprint(acts, d, p)
	return p, d, nil
}

func describeRemove(ctx context.Context, hc hardcoverRemover, acts []state.SyncAction) (RemovePreview, *hardcover.UserBookDetails, error) {
	p := RemovePreview{Deletes: []string{}, AlsoDeletes: []string{}}
	var insert *state.SyncAction
	for i := len(acts) - 1; i >= 0; i-- {
		switch acts[i].Kind {
		case state.ActionReadStarted:
			p.Deletes = append(p.Deletes, "the re-listen read the sync started")
		case state.ActionPromoted:
			p.Deletes = append(p.Deletes, "the reads the sync added, and moves the book back to "+statusName(acts[i].PrevStatusID))
		case state.ActionInserted:
			insert = &acts[i]
		}
	}
	// Only deleting the whole entry takes the user's own data with it.
	if insert == nil {
		return p, nil, nil
	}
	d, err := hc.UserBookDetails(ctx, insert.UserBookID)
	if err != nil || d == nil {
		return p, nil, err // nil, nil: the entry is already gone
	}
	// The insert is the oldest action, so it is listed last.
	p.Deletes = append(p.Deletes, "the book from your Hardcover library")
	p.AlsoDeletes = userData(acts, d)
	return p, d, nil
}

// userData lists what on the entry d the logged actions did not write.
func userData(acts []state.SyncAction, d *hardcover.UserBookDetails) []string {
	out := []string{}
	var sent *int
	ours := map[int64]bool{}
	for _, act := range acts {
		if act.Rating != nil {
			sent = act.Rating
		}
		if act.ReadID != 0 {
			ours[act.ReadID] = true
		}
		for _, id := range act.CreatedReadIDs {
			ours[id] = true
		}
	}
	if d.Rating != nil && (sent == nil || float64(*sent) != *d.Rating) {
		out = append(out, fmt.Sprintf("your %s-star rating", strconv.FormatFloat(*d.Rating, 'f', -1, 64)))
	}
	if d.HasReview {
		out = append(out, "your review")
	}
	if d.HasNotes {
		out = append(out, "your private notes")
	}
	n := 0
	for _, id := range d.ReadIDs {
		if !ours[id] {
			n++
		}
	}
	switch {
	case n == 1:
		out = append(out, "1 read you added")
	case n > 1:
		out = append(out, fmt.Sprintf("%d reads you added", n))
	}
	return out
}

// Remove undoes the sync's logged Hardcover writes for asin, newest first,
// then forgets them and the book's sync state and marks it Not wanted so
// the next sync leaves it alone. It deletes nothing unless plan is the Plan
// of a preview that still describes what would be deleted (ErrPlanChanged
// otherwise, including for an empty plan). Rows already
// gone on Hardcover count as removed. A Hardcover error stops the walk and
// keeps the log and decision, so Remove can be retried.
func (a *App) Remove(ctx context.Context, asin, plan string) error {
	if !a.running.TryLock() {
		return ErrSyncRunning
	}
	defer a.running.Unlock()

	acts, err := a.actionsFor(asin)
	if err != nil {
		return err
	}
	hc, err := a.remover()
	if err != nil {
		return err
	}
	// The user may have added a review, or a sync logged another write,
	// since the preview: check the plan again before deleting anything.
	p, _, err := previewRemove(ctx, hc, acts)
	if err != nil {
		return err
	}
	if plan == "" || plan != p.Plan {
		return ErrPlanChanged
	}
	for i := len(acts) - 1; i >= 0; i-- {
		if err := undo(ctx, hc, acts[i]); err != nil {
			return fmt.Errorf("remove %q from Hardcover: %w", asin, err)
		}
	}
	if err := a.store.ClearActions(asin); err != nil {
		return err
	}
	// Without its sync state the book counts as new, so turning it back
	// to Sync adds it again instead of looking unchanged.
	if err := a.store.Forget(asin); err != nil {
		return err
	}
	return a.store.SetDecision([]string{asin}, state.DecisionNotWanted)
}

// statusName is the shelf name Remove moves a promoted book back to.
func statusName(statusID int) string {
	if statusID == hardcover.StatusCurrentlyReading {
		return "Currently Reading"
	}
	return "Want to Read"
}

// editionToRestore is the edition the entry had before the promotion act
// switched it to the audiobook. It is nil, leaving the edition as it is,
// when nothing was switched, there was none before, or the user has picked
// another edition since.
func editionToRestore(act state.SyncAction, d *hardcover.UserBookDetails) *int64 {
	if act.SetEditionID == 0 || act.PrevEditionID == 0 || d.EditionID == nil || *d.EditionID != act.SetEditionID {
		return nil
	}
	return &act.PrevEditionID
}

// undo reverses one logged write.
func undo(ctx context.Context, hc hardcoverRemover, act state.SyncAction) error {
	switch act.Kind {
	case state.ActionReadStarted:
		return hc.DeleteRead(ctx, act.ReadID)
	case state.ActionInserted:
		return hc.DeleteUserBook(ctx, act.UserBookID)
	case state.ActionPromoted:
		// Only reads the promotion created; the user's own reads stay.
		for _, id := range act.CreatedReadIDs {
			if err := hc.DeleteRead(ctx, id); err != nil {
				return err
			}
		}
		d, err := hc.UserBookDetails(ctx, act.UserBookID)
		if err != nil || d == nil {
			return err // nil, nil: the entry is gone, nothing to move back
		}
		if _, err := hc.UpdateUserBookStatus(ctx, act.UserBookID, act.PrevStatusID, nil, nil, editionToRestore(act, d)); err != nil {
			return err
		}
		// The move finished the user's open read in place: reopen it.
		if act.ReadID != 0 && slices.Contains(d.ReadIDs, act.ReadID) {
			return hc.ClearReadFinishDate(ctx, act.ReadID)
		}
		return nil
	}
	return fmt.Errorf("unknown action kind %q", act.Kind)
}
