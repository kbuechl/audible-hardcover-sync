package sync

import (
	"context"
	"log/slog"

	"github.com/kbuechl/audible-hardcover-sync/internal/audible"
	"github.com/kbuechl/audible-hardcover-sync/internal/hardcover"
	"github.com/kbuechl/audible-hardcover-sync/internal/state"
)

// progressOn converts Audible's percent into progress on an edition of the
// given length, falling back to Audible's runtime.
func progressOn(item audible.LibraryItem, length hardcover.EditionLength) hardcover.Progress {
	return length.ProgressAt(item.PercentComplete, item.RuntimeSeconds)
}

// progressedSince reports whether an in-progress book has moved forward on
// Audible since the last recorded sync, so its progress should be pushed.
func progressedSince(item audible.LibraryItem, status state.Status, prior *state.BookState) bool {
	return status == state.StatusInProgress && item.PercentComplete > prior.PercentComplete
}

// setInsertedProgress sets progress on a book just added to Hardcover: on
// the read the insert returned, since a lookup can still miss that read and
// would add a second one. The lookup is only for an insert without reads.
func setInsertedProgress(ctx context.Context, d Deps, item audible.LibraryItem, entry hardcover.Entry) error {
	if readID := newestRead(entry.ReadIDs); readID != 0 {
		return raiseReadProgress(ctx, d, readID, progressOn(item, entry.Length), hardcover.ReadProgress{})
	}
	_, err := d.Hardcover.SetReadProgress(ctx, entry.ID, item.PercentComplete, item.RuntimeSeconds)
	return err
}

// raiseReadProgress sets a read's progress to p unless current, the
// progress already on it, is as far along.
func raiseReadProgress(ctx context.Context, d Deps, readID int64, p hardcover.Progress, current hardcover.ReadProgress) error {
	if !p.Ahead(current) {
		return nil
	}
	return d.Hardcover.UpdateReadProgress(ctx, readID, p)
}

// pushExistingProgress moves progress forward on a book that is already
// Currently Reading on Hardcover. It never lowers progress and never
// touches a book in any other status. It reports whether Hardcover was
// updated, and whether the update failed (so the caller can retry it).
func pushExistingProgress(ctx context.Context, d Deps, item audible.LibraryItem, status state.Status, existing hardcover.UserBook, bookID int64) (synced, failed bool) {
	if status != state.StatusInProgress || existing.StatusID != hardcover.StatusCurrentlyReading {
		return false, false
	}
	if !progressOn(item, existing.Length()).Ahead(existing.Progress()) {
		return false, false
	}
	written, err := d.Hardcover.SetReadProgress(ctx, existing.ID, item.PercentComplete, item.RuntimeSeconds)
	if err != nil {
		slog.Error("set hardcover progress", "asin", item.ASIN, "book_id", bookID, "error", err)
		return false, true
	}
	return written, false
}

// audioEditionFor returns the audiobook edition to switch a Want to Read
// entry to as it moves up, or nil to keep its edition: the entry already
// has an audiobook, has reads (or they are unknown: readsKnown false), or
// the book has no audiobook edition. A lookup error only skips the switch.
func audioEditionFor(ctx context.Context, d Deps, item audible.LibraryItem, existing hardcover.UserBook, bookID int64, reads []int64, readsKnown bool) *int64 {
	if existing.StatusID != hardcover.StatusWantToRead || existing.Audiobook || !readsKnown || len(reads) > 0 {
		return nil
	}
	editionID, err := d.Hardcover.FindAudioEdition(ctx, bookID)
	if err != nil {
		slog.Error("find hardcover audio edition", "asin", item.ASIN, "book_id", bookID, "error", err)
		return nil
	}
	if editionID != nil && existing.EditionID != nil && *editionID == *existing.EditionID {
		return nil
	}
	return editionID
}
