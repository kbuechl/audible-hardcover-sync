package state

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Status string

const (
	StatusNotStarted Status = "not_started"
	StatusInProgress Status = "in_progress"
	StatusFinished   Status = "finished"
)

type BookState struct {
	ASIN              string
	Title             string
	Author            string
	Status            Status
	PercentComplete   float64
	HardcoverBookID   *int64
	Unmatched         bool
	NotifiedUnmatched bool
	CoverURL          string // Audible cover art, shown on the manual-match page
	// RelistenReadID is the Hardcover read this tool opened for a re-listen
	// that hasn't finished yet. nil when no re-listen is in progress.
	RelistenReadID *int64
	UpdatedAt      time.Time
}

type Store struct {
	db *sql.DB
}

// schema creates the sync_state table. NOTE: the rating column was removed
// from this schema (2026-08-02) as dead code. Pre-existing databases still
// carry the column; columns added since are migrated by addColumn in Open.
const schema = `
CREATE TABLE IF NOT EXISTS sync_state (
    asin TEXT PRIMARY KEY,
    title TEXT NOT NULL DEFAULT '',
    author TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL,
    percent_complete REAL NOT NULL DEFAULT 0,
    hardcover_book_id INTEGER,
    unmatched INTEGER NOT NULL DEFAULT 0,
    notified_unmatched INTEGER NOT NULL DEFAULT 0,
    updated_at TEXT NOT NULL,
    cover_url TEXT NOT NULL DEFAULT '',
    relisten_read_id INTEGER
);`

// addColumn upgrades databases created before a column existed. CREATE
// TABLE IF NOT EXISTS leaves an existing table untouched, so new columns
// have to be added separately when missing.
func addColumn(db *sql.DB, table, name, ddl string) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, name).Scan(&n); err != nil {
		return fmt.Errorf("inspect %s columns: %w", table, err)
	}
	if n > 0 {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + name + ` ` + ddl); err != nil {
		return fmt.Errorf("add %s.%s column: %w", table, name, err)
	}
	return nil
}

// busyTimeout is how long a write waits for another connection's write,
// such as a sync saving a book while the user marks one Not wanted,
// instead of failing at once with "database is locked" (SQLITE_BUSY).
const busyTimeout = "_pragma=busy_timeout(10000)"

func Open(path string) (*Store, error) {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	db, err := sql.Open("sqlite", path+sep+busyTimeout)
	if err != nil {
		return nil, fmt.Errorf("open sqlite db: %w", err)
	}
	if strings.HasPrefix(path, ":memory:") {
		// Each connection to :memory: is its own empty database, so an
		// in-memory store (tests) must keep to one connection.
		db.SetMaxOpenConns(1)
	}
	// The backfill must only run on the Open that creates review_books, so
	// detect its absence before initReviewBooks creates it.
	reviewExisted, err := tableExists(db, "review_books")
	if err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(schema + settingsSchema + actionsSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	for _, c := range []struct{ table, name, ddl string }{
		{"sync_state", "cover_url", `TEXT NOT NULL DEFAULT ''`},
		{"sync_state", "relisten_read_id", `INTEGER`},
		{"sync_actions", "prev_edition_id", `INTEGER NOT NULL DEFAULT 0`},
		{"sync_actions", "set_edition_id", `INTEGER NOT NULL DEFAULT 0`},
	} {
		if err := addColumn(db, c.table, c.name, c.ddl); err != nil {
			db.Close()
			return nil, err
		}
	}
	if !reviewExisted {
		if err := initReviewBooks(db, backfillReviewBooks); err != nil {
			db.Close()
			return nil, err
		}
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

// scanBookState scans a single sync_state row (in the fixed column order
// shared by Get and ListUnmatched) into a BookState, converting NULL
// INTEGER columns to nil pointers and 0/1 INTEGER columns to bools.
// The scanner is row.Scan or rows.Scan, which accept the same variadic
// destination arguments.
func scanBookState(scanner func(dest ...any) error) (BookState, error) {
	var bs BookState
	var updatedAt string
	var hardcoverBookID, relistenReadID sql.NullInt64
	var unmatched, notified int

	if err := scanner(&bs.ASIN, &bs.Title, &bs.Author, &bs.Status, &bs.PercentComplete, &hardcoverBookID,
		&unmatched, &notified, &updatedAt, &bs.CoverURL, &relistenReadID); err != nil {
		return bs, err
	}
	if hardcoverBookID.Valid {
		bs.HardcoverBookID = &hardcoverBookID.Int64
	}
	if relistenReadID.Valid {
		bs.RelistenReadID = &relistenReadID.Int64
	}
	bs.Unmatched = unmatched != 0
	bs.NotifiedUnmatched = notified != 0
	var err error
	bs.UpdatedAt, err = time.Parse(time.RFC3339, updatedAt)
	if err != nil {
		return bs, fmt.Errorf("parse updated_at for %q: %w", bs.ASIN, err)
	}
	return bs, nil
}

func (s *Store) Get(asin string) (*BookState, error) {
	row := s.db.QueryRow(`
		SELECT asin, title, author, status, percent_complete, hardcover_book_id,
		       unmatched, notified_unmatched, updated_at, cover_url, relisten_read_id
		FROM sync_state WHERE asin = ?`, asin)

	bs, err := scanBookState(row.Scan)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get %q: %w", asin, err)
	}
	return &bs, nil
}

// Forget deletes asin's sync state, so the next sync treats the book as
// new. A missing row is not an error.
func (s *Store) Forget(asin string) error {
	if _, err := s.db.Exec(`DELETE FROM sync_state WHERE asin = ?`, asin); err != nil {
		return fmt.Errorf("forget %q: %w", asin, err)
	}
	return nil
}

func (s *Store) Upsert(bs BookState) error {
	_, err := s.db.Exec(`
		INSERT INTO sync_state
			(asin, title, author, status, percent_complete, hardcover_book_id, unmatched, notified_unmatched, updated_at, cover_url, relisten_read_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(asin) DO UPDATE SET
			title = excluded.title,
			author = excluded.author,
			status = excluded.status,
			percent_complete = excluded.percent_complete,
			hardcover_book_id = excluded.hardcover_book_id,
			unmatched = excluded.unmatched,
			notified_unmatched = excluded.notified_unmatched,
			updated_at = excluded.updated_at,
			cover_url = excluded.cover_url,
			relisten_read_id = excluded.relisten_read_id`,
		bs.ASIN, bs.Title, bs.Author, bs.Status, bs.PercentComplete, bs.HardcoverBookID,
		boolToInt(bs.Unmatched), boolToInt(bs.NotifiedUnmatched), time.Now().Format(time.RFC3339), bs.CoverURL, bs.RelistenReadID)
	if err != nil {
		return fmt.Errorf("upsert %q: %w", bs.ASIN, err)
	}
	return nil
}

func (s *Store) ListUnmatched() ([]BookState, error) {
	rows, err := s.db.Query(`
		SELECT asin, title, author, status, percent_complete, hardcover_book_id,
		       unmatched, notified_unmatched, updated_at, cover_url, relisten_read_id
		FROM sync_state WHERE unmatched = 1`)
	if err != nil {
		return nil, fmt.Errorf("list unmatched: %w", err)
	}
	defer rows.Close()

	var out []BookState
	for rows.Next() {
		bs, err := scanBookState(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("scan unmatched row: %w", err)
		}
		out = append(out, bs)
	}
	return out, rows.Err()
}

func (s *Store) MarkNotified(asin string) error {
	_, err := s.db.Exec(`UPDATE sync_state SET notified_unmatched = 1 WHERE asin = ?`, asin)
	if err != nil {
		return fmt.Errorf("mark notified %q: %w", asin, err)
	}
	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
