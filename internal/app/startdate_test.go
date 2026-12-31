package app

import (
	"testing"
	"time"

	"github.com/kbuechl/audible-hardcover-sync/internal/config"
	"github.com/kbuechl/audible-hardcover-sync/internal/state"
)

func TestStartDate(t *testing.T) {
	t.Run("new install saves today", func(t *testing.T) {
		a := newTestApp(t, nil)
		got, err := a.startDate()
		if err != nil || got == nil {
			t.Fatalf("startDate() = %v, %v; want today", got, err)
		}
		if y, m, d := got.Date(); time.Date(y, m, d, 0, 0, 0, 0, time.Local) != *got || got.Format(time.DateOnly) != time.Now().Format(time.DateOnly) {
			t.Errorf("start date = %v, want midnight today", got)
		}
		if saved, ok, _ := a.store.StartDate(); !ok || !saved.Equal(*got) {
			t.Errorf("saved = %v %v, want it kept", saved, ok)
		}
	})
	t.Run("install that synced before keeps syncing everything", func(t *testing.T) {
		a := newTestApp(t, nil)
		if err := a.store.SetLastSync(state.SyncReport{FinishedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if got, err := a.startDate(); got != nil || err != nil {
			t.Errorf("startDate() = %v, %v; want nil", got, err)
		}
	})
	t.Run("SYNC_START_DATE wins and is saved", func(t *testing.T) {
		a := newTestApp(t, func(c *config.Config) { c.StartDate = "2026-10-01" })
		got, err := a.startDate()
		if err != nil || got == nil || got.Format(time.DateOnly) != "2026-10-01" {
			t.Fatalf("startDate() = %v, %v; want 2026-10-01", got, err)
		}
		if _, ok, _ := a.store.StartDate(); !ok {
			t.Error("not saved")
		}
	})
	t.Run("bad SYNC_START_DATE", func(t *testing.T) {
		a := newTestApp(t, func(c *config.Config) { c.StartDate = "October" })
		if _, err := a.startDate(); err == nil {
			t.Error("bad date accepted")
		}
	})
}
