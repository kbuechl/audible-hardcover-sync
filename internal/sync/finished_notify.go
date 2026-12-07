package sync

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/kbuechl/audible-hardcover-sync/internal/audible"
	"github.com/kbuechl/audible-hardcover-sync/internal/state"
)

// finishedMaxAge is how long ago a book may have been finished, and how
// long an unsent message about it is retried.
const finishedMaxAge = 7 * 24 * time.Hour

// finishedMaxAttempts is how many failed sends a book gets. A service can
// deliver a message and still report an error, which must not repeat it
// every sync.
const finishedMaxAttempts = 3

// finishedOn reports whether finished books are messaged about at all.
func finishedOn(d Deps) bool {
	return d.FinishedNotify && d.Notifier.Configured()
}

// queueFinished queues the "You finished ..." message for a book this sync
// just marked finished on Hardcover. Books finished long ago, already
// rated ones and those without a Hardcover link are left out. A failure is
// only logged.
func queueFinished(d Deps, item audible.LibraryItem, prior *state.BookState, rated bool, slug string) {
	if !finishedOn(d) || rated || !recentlyFinished(item, prior) {
		return
	}
	if slug == "" {
		slog.Info("no finished message: book has no Hardcover link", "asin", item.ASIN, "title", item.Title)
		return
	}
	if err := addFinished(d.Store, state.FinishedBook{ASIN: item.ASIN, Title: item.Title, Slug: slug, QueuedAt: now()}); err != nil {
		slog.Error("queue finished message", "asin", item.ASIN, "error", err)
	}
}

// recentlyFinished reports whether the book was finished in the last
// finishedMaxAge. Without a date from Audible, it counts only when the sync
// last saw the book in progress.
func recentlyFinished(item audible.LibraryItem, prior *state.BookState) bool {
	if item.FinishedAt != nil {
		return now().Sub(*item.FinishedAt) <= finishedMaxAge
	}
	return prior != nil && prior.Status == state.StatusInProgress
}

// addFinished appends b to the queue, replacing an entry for the same book.
func addFinished(store *state.Store, b state.FinishedBook) error {
	queue, err := store.FinishedQueue()
	if err != nil {
		return err
	}
	queue = slices.DeleteFunc(queue, func(q state.FinishedBook) bool { return q.Slug == b.Slug })
	return store.SetFinishedQueue(append(queue, b))
}

// clearFinished forgets every queued book.
func clearFinished(store *state.Store) error {
	queue, err := store.FinishedQueue()
	if err != nil || len(queue) == 0 {
		return err
	}
	return store.SetFinishedQueue(nil)
}

// NotifyFinished sends one message for the queued finished books and
// empties the queue. A send error keeps them for the next sync, until they
// are finishedMaxAge old or have failed finishedMaxAttempts times. With the message off (on false) or nowhere to
// send, the queue is emptied without a message.
func NotifyFinished(ctx context.Context, store *state.Store, n Notifier, on bool, now time.Time) error {
	if !on || !n.Configured() {
		return clearFinished(store)
	}
	queue, err := store.FinishedQueue()
	if err != nil || len(queue) == 0 {
		return err
	}
	var books []state.FinishedBook
	for _, b := range queue {
		if now.Sub(b.QueuedAt) > finishedMaxAge {
			continue
		}
		// Not wanted books are kept out of every message.
		rb, err := store.ReviewBook(b.ASIN)
		if err != nil {
			return err
		}
		if decisionOf(rb) != state.DecisionNotWanted {
			books = append(books, b)
		}
	}
	if len(books) > 0 {
		if attempted, sendErr := n.NotifyFinished(ctx, books); sendErr != nil {
			if attempted {
				books = afterFailedSend(books)
			}
			if err := store.SetFinishedQueue(books); err != nil {
				slog.Error("keep finished messages for retry", "error", err)
			}
			return fmt.Errorf("send finished message: %w", sendErr)
		}
	}
	return store.SetFinishedQueue(nil)
}

// afterFailedSend counts a failed send on each book and returns those that
// get another try.
func afterFailedSend(books []state.FinishedBook) []state.FinishedBook {
	var out []state.FinishedBook
	for _, b := range books {
		b.Attempts++
		if b.Attempts < finishedMaxAttempts {
			out = append(out, b)
		}
	}
	return out
}
