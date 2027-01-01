package hardcover

import (
	"context"
	"fmt"
	"time"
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
	// Percent is Hardcover's own figure. After an edition switch it stays
	// right while Seconds or Pages still belong to the old edition.
	Percent float64
}

// Read is one read of a library entry.
type Read struct {
	ID       int64
	Finished bool // has a finish date
	// StartedAt is the read's start day, nil when Hardcover has none.
	StartedAt *time.Time
	Progress  ReadProgress
	// Length is that of the read's own edition, or of the entry's edition
	// when the read has none.
	Length EditionLength
}

// NewestOpen returns the unfinished read with the highest id, nil when
// there is none.
func NewestOpen(reads []Read) *Read {
	var newest *Read
	for i, r := range reads {
		if !r.Finished && (newest == nil || r.ID > newest.ID) {
			newest = &reads[i]
		}
	}
	return newest
}

// Progress is how far into a book to set a read, in the unit its edition
// stores: Hardcover silently drops seconds sent to a print edition's read.
type Progress struct {
	Amount  int
	InPages bool // Amount is pages, not seconds
	Length  int  // the edition's length in the same unit; 0 when unknown
}

// ProgressAt converts a percent complete into progress on an edition l
// long. The percent is taken of Hardcover's own length, because that is
// what Hardcover divides by to show a percent. runtimeSeconds (Audible's
// runtime) is used when the edition has no length at all.
func (l EditionLength) ProgressAt(percent float64, runtimeSeconds int) Progress {
	switch {
	case l.AudioSeconds > 0:
		return Progress{Amount: portion(percent, l.AudioSeconds), Length: l.AudioSeconds}
	case l.Pages > 0:
		return Progress{Amount: portion(percent, l.Pages), InPages: true, Length: l.Pages}
	}
	return Progress{Amount: portion(percent, runtimeSeconds)}
}

// portion is percent of length, rounded down.
func portion(percent float64, length int) int {
	return int(percent / 100 * float64(length))
}

// percentEpsilon absorbs Hardcover's rounding of a read's percent, so the
// amount it already stores is not sent again.
const percentEpsilon = 0.01

// Ahead reports whether p is further along than r. Percents are compared
// when known, since r's amount may be of another edition. Otherwise the
// amounts are, and progress known only in some other form counts as ahead
// of p: it can't be compared, and progress must never be lowered.
func (p Progress) Ahead(r ReadProgress) bool {
	if p.Amount <= 0 {
		return false
	}
	if p.Length > 0 && r.Percent > 0 {
		return float64(p.Amount)/float64(p.Length)*100 > r.Percent+percentEpsilon
	}
	same := r.Seconds
	if p.InPages {
		same = r.Pages
	}
	if same == 0 {
		return r == ReadProgress{}
	}
	return p.Amount > same
}

// field is the read field that holds p.
func (p Progress) field() string {
	if p.InPages {
		return "progress_pages"
	}
	return "progress_seconds"
}

// SetReadProgress records listening progress on a user_book's newest open
// read, creating a read if the book has none. It looks the reads up, so
// callers that have them from a mutation response use UpdateReadProgress
// instead: the lookup can miss a read Hardcover just added, and a second
// one would be created.
//
// Progress is never lowered, and a book with only finished reads is left
// alone. written reports whether anything was sent to Hardcover.
func (c *Client) SetReadProgress(ctx context.Context, userBookID int64, percent float64, runtimeSeconds int) (written bool, err error) {
	reads, length, err := c.listReads(ctx, userBookID)
	if err != nil {
		return false, err
	}
	if len(reads) == 0 {
		p := length.ProgressAt(percent, runtimeSeconds)
		if p.Amount <= 0 {
			return false, nil
		}
		_, err := c.insertRead(ctx, userBookID, map[string]any{p.field(): p.Amount})
		return err == nil, err
	}
	open := NewestOpen(reads)
	if open == nil {
		return false, nil
	}
	p := open.Length.ProgressAt(percent, runtimeSeconds)
	if !p.Ahead(open.Progress) {
		return false, nil
	}
	err = c.UpdateReadProgress(ctx, open.ID, p)
	return err == nil, err
}

// listReads returns a user_book's reads, newest first, and the length of
// the entry's edition.
func (c *Client) listReads(ctx context.Context, userBookID int64) ([]Read, EditionLength, error) {
	var out struct {
		Reads     []readJSON `json:"user_book_reads"`
		UserBooks []struct {
			Edition *editionJSON `json:"edition"`
		} `json:"user_books"`
	}
	q := `query ListReads($userBookID: Int!) {
		user_book_reads(where: {user_book_id: {_eq: $userBookID}}, order_by: {id: desc}) { ` + readFields + ` }
		user_books(where: {id: {_eq: $userBookID}}) { edition { audio_seconds pages } }
	}`
	if err := c.do(ctx, q, map[string]any{"userBookID": userBookID}, &out); err != nil {
		return nil, EditionLength{}, fmt.Errorf("list user_book_reads: %w", err)
	}
	var length EditionLength
	if len(out.UserBooks) > 0 {
		length = out.UserBooks[0].Edition.length()
	}
	return toReads(out.Reads, length), length, nil
}

// readFields selects what readJSON decodes.
const readFields = `id started_at finished_at progress progress_seconds progress_pages edition { audio_seconds pages }`

// readJSON is a read as Hardcover returns it.
type readJSON struct {
	ID              int64        `json:"id"`
	StartedAt       *string      `json:"started_at"`
	FinishedAt      *string      `json:"finished_at"`
	Progress        *float64     `json:"progress"`
	ProgressSeconds *int         `json:"progress_seconds"`
	ProgressPages   *int         `json:"progress_pages"`
	Edition         *editionJSON `json:"edition"`
}

// toReads converts the reads of an entry whose edition is entryLength long.
func toReads(in []readJSON, entryLength EditionLength) []Read {
	out := make([]Read, len(in))
	for i, r := range in {
		out[i] = Read{
			ID:       r.ID,
			Finished: r.FinishedAt != nil,
			Progress: ReadProgress{Seconds: orZero(r.ProgressSeconds), Pages: orZero(r.ProgressPages)},
			Length:   entryLength,
		}
		if r.Progress != nil {
			out[i].Progress.Percent = *r.Progress
		}
		if r.StartedAt != nil {
			if t, err := time.Parse(dateLayout, *r.StartedAt); err == nil {
				out[i].StartedAt = &t
			}
		}
		if r.Edition != nil {
			out[i].Length = r.Edition.length()
		}
	}
	return out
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
