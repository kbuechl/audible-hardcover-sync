package hardcover

import (
	"context"
	"fmt"
)

// EditionLength is how long an edition is on Hardcover; 0 means unknown.
type EditionLength struct {
	AudioSeconds int
	Pages        int
}

// ReadProgress is the progress stored on a read; 0 when unset.
type ReadProgress struct {
	Seconds int
	Pages   int
}

// Progress is how far into a book to set a read, in the unit its edition
// stores: Hardcover silently drops seconds sent to a print edition's read.
type Progress struct {
	Amount  int
	InPages bool // Amount is pages, not seconds
}

// ProgressAt converts a percent complete into progress on an edition l
// long. The percent is taken of Hardcover's own length, because that is
// what Hardcover divides by to show a percent. runtimeSeconds (Audible's
// runtime) is used when the edition has no length at all.
func (l EditionLength) ProgressAt(percent float64, runtimeSeconds int) Progress {
	switch {
	case l.AudioSeconds > 0:
		return Progress{Amount: portion(percent, l.AudioSeconds)}
	case l.Pages > 0:
		return Progress{Amount: portion(percent, l.Pages), InPages: true}
	}
	return Progress{Amount: portion(percent, runtimeSeconds)}
}

// portion is percent of length, rounded down.
func portion(percent float64, length int) int {
	return int(percent / 100 * float64(length))
}

// Ahead reports whether p is further along than r, in p's unit.
func (p Progress) Ahead(r ReadProgress) bool {
	if p.InPages {
		return p.Amount > r.Pages
	}
	return p.Amount > r.Seconds
}

// field is the read field that holds p.
func (p Progress) field() string {
	if p.InPages {
		return "progress_pages"
	}
	return "progress_seconds"
}

// SetReadProgress records listening progress on a user_book's most recent
// read record, creating one if the book has none. It looks both the read
// and the edition's length up, so callers that have a read id from a
// mutation response use UpdateReadProgress instead: the lookup can miss a
// read Hardcover just added, and a second one would be created.
//
// Progress is never lowered and a finished read is never changed. written
// reports whether anything was sent to Hardcover.
func (c *Client) SetReadProgress(ctx context.Context, userBookID int64, percent float64, runtimeSeconds int) (written bool, err error) {
	latest, err := c.latestRead(ctx, userBookID)
	if err != nil {
		return false, err
	}
	p := latest.length.ProgressAt(percent, runtimeSeconds)
	if latest.finished || !p.Ahead(latest.progress) {
		return false, nil
	}
	if latest.id != 0 {
		if err := c.UpdateReadProgress(ctx, latest.id, p); err != nil {
			return false, err
		}
		return true, nil
	}
	if _, err := c.insertRead(ctx, userBookID, map[string]any{p.field(): p.Amount}); err != nil {
		return false, err
	}
	return true, nil
}

// latestRead is a user_book's newest read, with the entry's edition length.
type latestRead struct {
	id       int64 // 0 when the entry has no reads
	finished bool
	progress ReadProgress
	length   EditionLength
}

func (c *Client) latestRead(ctx context.Context, userBookID int64) (latestRead, error) {
	var out struct {
		Reads []struct {
			ID         int64   `json:"id"`
			FinishedAt *string `json:"finished_at"`
			readProgressJSON
		} `json:"user_book_reads"`
		UserBooks []struct {
			Edition *editionJSON `json:"edition"`
		} `json:"user_books"`
	}
	q := `query LatestRead($userBookID: Int!) {
		user_book_reads(where: {user_book_id: {_eq: $userBookID}}, order_by: {id: desc}, limit: 1) { id finished_at progress_seconds progress_pages }
		user_books(where: {id: {_eq: $userBookID}}) { edition { audio_seconds pages } }
	}`
	if err := c.do(ctx, q, map[string]any{"userBookID": userBookID}, &out); err != nil {
		return latestRead{}, fmt.Errorf("find latest user_book_read: %w", err)
	}
	var l latestRead
	if len(out.Reads) > 0 {
		r := out.Reads[0]
		l.id, l.finished, l.progress = r.ID, r.FinishedAt != nil, r.progress()
	}
	if len(out.UserBooks) > 0 {
		l.length = out.UserBooks[0].Edition.length()
	}
	return l, nil
}

// readProgressJSON is a read's stored progress as Hardcover returns it.
type readProgressJSON struct {
	ProgressSeconds *int `json:"progress_seconds"`
	ProgressPages   *int `json:"progress_pages"`
}

func (r readProgressJSON) progress() ReadProgress {
	return ReadProgress{Seconds: orZero(r.ProgressSeconds), Pages: orZero(r.ProgressPages)}
}

// editionJSON is an edition as Hardcover returns it.
type editionJSON struct {
	ReadingFormatID *int `json:"reading_format_id"`
	AudioSeconds    *int `json:"audio_seconds"`
	Pages           *int `json:"pages"`
}

// length is the edition's length; zero for a nil (missing) edition.
func (e *editionJSON) length() EditionLength {
	if e == nil {
		return EditionLength{}
	}
	return EditionLength{AudioSeconds: orZero(e.AudioSeconds), Pages: orZero(e.Pages)}
}

// audiobook reports whether the edition is an audiobook, by its format or
// by having a running time.
func (e *editionJSON) audiobook() bool {
	return e != nil && (orZero(e.ReadingFormatID) == readingFormatAudio || orZero(e.AudioSeconds) > 0)
}

func orZero(n *int) int {
	if n == nil {
		return 0
	}
	return *n
}

type mutationResult struct {
	ID    int64   `json:"id"`
	Error *string `json:"error"`
}

func (r mutationResult) err(op string) error {
	if r.Error != nil && *r.Error != "" {
		return fmt.Errorf("%s: %s", op, *r.Error)
	}
	return nil
}
