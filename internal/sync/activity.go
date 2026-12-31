package sync

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/kbuechl/audible-hardcover-sync/internal/audible"
	"github.com/kbuechl/audible-hardcover-sync/internal/hardcover"
	"github.com/kbuechl/audible-hardcover-sync/internal/state"
)

// finishedPercent is how far into a book that has an Audible finish time
// counts as listened to the end: people stop before the credits, and mark
// the book finished later (checked on a real library, Dec 31 2026).
const finishedPercent = 95

// LastListener is implemented by an Audible client that can tell when
// books were last listened to. The sync uses it, when present, to date the
// books whose state changed; without it every book is undated. The result
// holds an entry for every ASIN whose lookup was answered, with or without
// a time; a missing ASIN was not answered (see audible.Client.LastPositions).
type LastListener interface {
	LastPositions(ctx context.Context, asins []string) (map[string]audible.LastPosition, error)
}

// nearlyFinished reports whether a book Audible still calls unfinished was
// heard to the end and has a finish time: finished for every purpose here.
func nearlyFinished(item audible.LibraryItem) bool {
	return !item.IsFinished && item.FinishedAt != nil && item.PercentComplete >= finishedPercent
}

// completionDate is the book's effective completion: when listening ended.
// Audible's finish time is when the book was marked finished, which can be
// months after the last listen; for a book heard to the end, the last
// listen is the completion. Nil when Audible has no finish time.
func completionDate(item audible.LibraryItem) *time.Time {
	if item.FinishedAt == nil {
		return nil
	}
	t := *item.FinishedAt
	// Only a book heard to the end is backdated: a book marked finished
	// partway keeps the mark date, whatever Audible's finished flag says.
	if item.LastListened != nil && item.LastListened.Before(t) && item.PercentComplete >= finishedPercent {
		t = *item.LastListened
	}
	return &t
}

// observe works out the evidence an observation adds to prior: a newer
// effective completion, a reset back near the beginning after the last
// completion, and the raw times. hcCompleted is Hardcover's last finish,
// used as the completion when nothing was recorded yet (installs from
// before evidence was kept).
func observe(item audible.LibraryItem, status state.Status, prior *state.BookState, hcCompleted *time.Time) state.Evidence {
	var e state.Evidence
	e.MarkedAt = item.FinishedAt
	e.LastListenedAt = item.LastListened
	var last *time.Time
	if prior != nil {
		last = prior.CompletedAt
	}
	if status == state.StatusFinished {
		// Without a last-listened time a finish time may be a late mark:
		// it starts the record but never moves a known completion later.
		if c := completionDate(item); c != nil && (last == nil || (item.LastListened != nil && c.After(*last))) {
			e.CompletedAt = c
			last = c
		}
	}
	if last == nil {
		last = hcCompleted
	}
	if status == state.StatusInProgress && last != nil && item.PercentComplete <= relistenRestartPercent &&
		(prior == nil || prior.ResetSeenAt == nil) && item.LastListened != nil && item.LastListened.After(*last) {
		e.ResetSeenAt = item.LastListened
	}
	return e
}

// apply copies the non-nil fields of e onto bs, as RecordEvidence stores them.
func apply(bs *state.BookState, e state.Evidence) {
	for _, f := range []struct {
		dst **time.Time
		src *time.Time
	}{
		{&bs.CompletedAt, e.CompletedAt}, {&bs.MarkedAt, e.MarkedAt}, {&bs.ResetSeenAt, e.ResetSeenAt},
		{&bs.LastListenedAt, e.LastListenedAt}, {&bs.BaselineAt, e.BaselineAt},
	} {
		if f.src != nil {
			*f.dst = f.src
		}
	}
}

// recordEvidence stores e for asin; a failure is only logged.
func recordEvidence(d Deps, asin string, e state.Evidence, clearReset bool) {
	if err := d.Store.RecordEvidence(asin, e, clearReset); err != nil {
		slog.Error("record listening evidence", "asin", asin, "error", err)
	}
}

// hold leaves a book's activity for a person: nothing is written to
// Hardcover and its synced state stays as it was, so the next sync looks
// again. A failure to record the reason is only logged.
func hold(d Deps, item audible.LibraryItem, reason string) {
	slog.Info("left for review", "asin", item.ASIN, "title", item.Title, "reason", reason)
	if err := d.Store.Hold(item.ASIN, reason); err != nil {
		slog.Error("record held activity", "asin", item.ASIN, "error", err)
	}
}

// release drops a book from the held list once its state moves on.
func release(d Deps, asin string) {
	if err := d.Store.Release(asin); err != nil {
		slog.Error("release held activity", "asin", asin, "error", err)
	}
}

// changedSince reports whether the book's observed state differs from what
// was last synced, so it needs a date.
func changedSince(item audible.LibraryItem, status state.Status, prior *state.BookState) bool {
	if prior == nil || prior.Status != status || prior.PercentComplete != item.PercentComplete {
		return true
	}
	return item.FinishedAt != nil && (prior.MarkedAt == nil || !item.FinishedAt.Equal(*prior.MarkedAt))
}

// dateChanged fills in LastListened for the books whose state changed, with
// one batched request per few dozen books. It returns the ASINs whose
// lookup failed or wasn't attempted: those books are deferred to the next
// sync, because an undated book and a failed lookup mean different things
// (a book heard to 99% in May and marked in December would otherwise be
// dated December). A book the lookup answered without a time is undated,
// not deferred.
func dateChanged(ctx context.Context, d Deps, items []audible.LibraryItem) (failed map[string]bool) {
	ll, ok := d.Audible.(LastListener)
	if !ok {
		return nil
	}
	var asins []string
	idx := map[string][]int{}
	for i, item := range items {
		status, _, started := desiredStatus(item)
		if !started {
			continue
		}
		prior, err := d.Store.Get(item.ASIN)
		if err != nil || !changedSince(item, status, prior) {
			continue
		}
		if _, seen := idx[item.ASIN]; !seen {
			asins = append(asins, item.ASIN)
		}
		idx[item.ASIN] = append(idx[item.ASIN], i)
	}
	if len(asins) == 0 {
		return nil
	}
	positions, err := ll.LastPositions(ctx, asins)
	if err != nil {
		slog.Error("date changed books", "books", len(asins), "answered", len(positions), "error", err)
	}
	for _, asin := range asins {
		p, answered := positions[asin]
		if !answered {
			if failed == nil {
				failed = map[string]bool{}
			}
			failed[asin] = true
			continue
		}
		if p.LastUpdated != nil {
			for _, i := range idx[asin] {
				t := *p.LastUpdated
				items[i].LastListened = &t
			}
		}
	}
	return failed
}

// baselineOnly reports whether prior was recorded only as a baseline:
// never written to Hardcover because its activity predated the start date.
func baselineOnly(prior *state.BookState) bool {
	return prior != nil && prior.BaselineAt != nil && prior.HardcoverBookID == nil && !prior.Unmatched
}

// activityDate is when the book's latest activity happened: its effective
// completion if finished, else its last listen. It falls back to what an
// earlier sync recorded, since unchanged books aren't dated again.
func activityDate(item audible.LibraryItem, status state.Status, prior *state.BookState) *time.Time {
	if status == state.StatusFinished {
		if c := completionDate(item); c != nil && (item.LastListened != nil || prior == nil || prior.CompletedAt == nil) {
			return c
		}
		if prior != nil {
			return prior.CompletedAt
		}
		return nil
	}
	if item.LastListened != nil || prior == nil {
		return item.LastListened
	}
	return prior.LastListenedAt
}

// startDateBaseline decides a book seen for the first time, or recorded
// before only as a baseline, against the first-sync start date. handled is
// true when the book must not sync now: its activity predates the start
// date (a baseline is recorded the first time), or it can't be dated (held
// the first time; a baseline stays a baseline). A baseline whose activity
// is on or after the start date (the date was moved earlier, or the book
// was listened to again) returns false and syncs once.
func startDateBaseline(d Deps, item audible.LibraryItem, status state.Status, prior *state.BookState) (handled, recorded bool) {
	if d.StartDate == nil {
		return false, false
	}
	activity := activityDate(item, status, prior)
	if activity == nil {
		if prior == nil {
			hold(d, item, "no listening date to compare with the start date")
		}
		return true, false
	}
	if !activity.Before(*d.StartDate) {
		return false, false
	}
	if prior != nil {
		return true, false // still before the start date
	}
	if err := d.Store.Upsert(state.BookState{
		ASIN: item.ASIN, Title: item.Title, Author: item.Author, Status: status,
		PercentComplete: item.PercentComplete, CoverURL: item.CoverURL,
	}); err != nil {
		slog.Error("record baseline", "asin", item.ASIN, "error", err)
		return true, false
	}
	at := now()
	e := observe(item, status, nil, nil)
	e.BaselineAt = &at
	recordEvidence(d, item.ASIN, e, false)
	release(d, item.ASIN)
	slog.Info("baseline: activity before the start date", "asin", item.ASIN, "title", item.Title, "activity", activity.Format(time.DateOnly))
	return true, true
}

// closeOrder decides whether read is the one an Audible completion closes:
// the same check for a Currently Reading entry's open read and for a
// tracked re-listen read. ok is false with a reason to hold the book when
// the order is unknown or the read started after the completion.
func closeOrder(read *hardcover.Read, completed *time.Time) (ok bool, reason string) {
	if completed == nil {
		return false, "finished on Audible with no finish time, so the read it closes is unknown"
	}
	if read == nil {
		return false, "finished on Audible, but Hardcover has no open read to close"
	}
	if read.StartedAt == nil {
		return false, "finished on Audible, but the open read on Hardcover has no start date"
	}
	if read.StartedAt.After(dayOf(*completed)) {
		return false, fmt.Sprintf("finished on Audible on %s, still reading elsewhere since %s",
			completed.Format(time.DateOnly), read.StartedAt.Format(time.DateOnly))
	}
	return true, ""
}

// dayOf is t's calendar day in UTC, to compare with Hardcover's dates.
func dayOf(t time.Time) time.Time {
	y, m, dd := t.UTC().Date()
	return time.Date(y, m, dd, 0, 0, 0, 0, time.UTC)
}

// alreadyRecorded reports whether Hardcover already has a finish on or
// after the day before completed: the completion is on Hardcover already,
// written by this app, another tool or by hand.
func alreadyRecorded(existing hardcover.UserBook, completed *time.Time) bool {
	return completed != nil && existing.LastReadDate != nil && !existing.LastReadDate.Before(dayOf(*completed).AddDate(0, 0, -1))
}
