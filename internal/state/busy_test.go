package state

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// A write that meets another connection's open write waits for it instead
// of failing with "database is locked": the sync and the web UI write to
// the same database.
func TestStore_WaitsForAnotherWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	other, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open second connection: %v", err)
	}
	t.Cleanup(func() { other.Close() })
	tx, err := other.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO sync_state (asin, status, updated_at) VALUES ('HELD', 'finished', 'now')`); err != nil {
		t.Fatalf("hold write lock: %v", err)
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		released <- tx.Commit()
	}()

	if err := store.Upsert(BookState{ASIN: "B1", Status: StatusInProgress}); err != nil {
		t.Fatalf("Upsert while another connection writes: %v", err)
	}
	if err := <-released; err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func TestOpen_MemoryStoreKeepsOneDatabase(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Upsert(BookState{ASIN: "B1", Status: StatusInProgress}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if got, err := store.Get("B1"); err != nil || got == nil {
		t.Fatalf("Get = %v, %v; want the row back", got, err)
	}
}
