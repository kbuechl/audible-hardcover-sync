package state

import (
	"fmt"
	"time"
)

const keyStartDate = "start_date"

// StartDate is the first-sync start date: activity before it is recorded
// as a baseline and not written to Hardcover. ok is false when none is set,
// which means every book syncs (installs from before start dates existed).
func (s *Store) StartDate() (t time.Time, ok bool, err error) {
	var raw string
	found, err := s.getJSON(keyStartDate, &raw)
	if err != nil || !found {
		return time.Time{}, false, err
	}
	t, err = time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("parse start date: %w", err)
	}
	return t, true, nil
}

// SetStartDate saves the first-sync start date.
func (s *Store) SetStartDate(t time.Time) error {
	return s.setJSON(keyStartDate, t.UTC().Format(time.RFC3339))
}

// heldSchema lists books whose activity the sync couldn't place and left
// for a person: an undated completion, an undated first discovery, weak
// re-listen evidence. Kept apart from sync_state so held books keep their
// synced state unchanged.
const heldSchema = `
CREATE TABLE IF NOT EXISTS held_activity (
    asin TEXT PRIMARY KEY,
    reason TEXT NOT NULL,
    held_at TEXT NOT NULL
);`

// HeldActivity is one book held for a person, and why.
type HeldActivity struct {
	ASIN   string
	Reason string
	HeldAt time.Time
}

// Hold records that asin's activity was left for a person, replacing any
// earlier reason.
func (s *Store) Hold(asin, reason string) error {
	_, err := s.db.Exec(`INSERT INTO held_activity (asin, reason, held_at) VALUES (?, ?, ?)
		ON CONFLICT(asin) DO UPDATE SET reason = excluded.reason, held_at = excluded.held_at`,
		asin, reason, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return fmt.Errorf("hold %q: %w", asin, err)
	}
	return nil
}

// Release drops asin from the held list. A missing row is not an error.
func (s *Store) Release(asin string) error {
	if _, err := s.db.Exec(`DELETE FROM held_activity WHERE asin = ?`, asin); err != nil {
		return fmt.Errorf("release %q: %w", asin, err)
	}
	return nil
}

// Held lists the held books, oldest first.
func (s *Store) Held() ([]HeldActivity, error) {
	rows, err := s.db.Query(`SELECT asin, reason, held_at FROM held_activity ORDER BY held_at, asin`)
	if err != nil {
		return nil, fmt.Errorf("list held: %w", err)
	}
	defer rows.Close()
	var out []HeldActivity
	for rows.Next() {
		var h HeldActivity
		var at string
		if err := rows.Scan(&h.ASIN, &h.Reason, &at); err != nil {
			return nil, err
		}
		h.HeldAt, _ = time.Parse(time.RFC3339, at)
		out = append(out, h)
	}
	return out, rows.Err()
}
