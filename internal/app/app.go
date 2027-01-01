// Package app ties the pieces together for the long-running service: it
// owns the current Hardcover client, the Audible login, notification
// settings and running syncs, so the web UI and the CLI share one
// implementation.
package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	gosync "sync"
	"sync/atomic"
	"time"

	audiblesdk "github.com/mstrhakr/go-audible"

	"github.com/kbuechl/audible-hardcover-sync/internal/audible"
	"github.com/kbuechl/audible-hardcover-sync/internal/config"
	"github.com/kbuechl/audible-hardcover-sync/internal/hardcover"
	"github.com/kbuechl/audible-hardcover-sync/internal/notify"
	"github.com/kbuechl/audible-hardcover-sync/internal/state"
	syncpkg "github.com/kbuechl/audible-hardcover-sync/internal/sync"
)

// ErrSyncRunning is returned when a sync or reset is requested while a sync
// is already running.
var ErrSyncRunning = errors.New("a sync is already running")

// ErrNotConnected is returned when an action needs a service that hasn't
// been connected yet.
var ErrNotConnected = errors.New("not connected")

type App struct {
	cfg   config.Config
	store *state.Store

	mu         gosync.Mutex
	hc         *hardcover.Client // nil until a Hardcover token is set
	hcUsername string            // cached for status; "" until checked
	pending    *audiblesdk.AuthURL

	running gosync.Mutex // held for the length of a sync
	syncing atomic.Bool

	prefsChanged chan struct{}

	removeHC hardcoverRemover // test seam for Remove; nil uses hc
}

// New loads the Hardcover token (from the environment, or the one saved
// from the web UI) and returns an App. A missing token is not an error.
func New(cfg config.Config, store *state.Store) (*App, error) {
	a := &App{cfg: cfg, store: store, prefsChanged: make(chan struct{}, 1)}
	token, err := a.hardcoverToken()
	if err != nil {
		return nil, err
	}
	if token != "" {
		a.hc = hardcover.New(token)
	}
	return a, nil
}

// Hardcover returns the current Hardcover client, or nil when no token is
// set. The client changes when a new token is saved.
func (a *App) Hardcover() *hardcover.Client {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hc
}

// Syncing reports whether a sync is running.
func (a *App) Syncing() bool {
	return a.syncing.Load()
}

// LastSync returns the most recent sync's report, or nil before the first.
func (a *App) LastSync() (*state.SyncReport, error) {
	return a.store.LastSync()
}

// Sync runs one sync pass and records its outcome for the web UI. It
// returns ErrSyncRunning instead of waiting when one is already running.
func (a *App) Sync(ctx context.Context) (state.SyncReport, error) {
	if !a.running.TryLock() {
		return state.SyncReport{}, ErrSyncRunning
	}
	defer a.running.Unlock()
	// Missing setup isn't a failed sync, so it isn't recorded as one.
	deps, err := a.syncDeps()
	if err != nil {
		return state.SyncReport{}, err
	}
	a.syncing.Store(true)
	defer a.syncing.Store(false)

	result, err := syncpkg.Run(ctx, deps)
	report := state.SyncReport{
		FinishedAt: time.Now().UTC(),
		Synced:     result.Synced,
		Unchanged:  result.Unchanged,
		Unmatched:  result.Unmatched,
		Errored:    result.Errored,
	}
	if err != nil {
		report.Error = err.Error()
	}
	if saveErr := a.store.SetLastSync(report); saveErr != nil {
		slog.Error("record sync result", "error", saveErr)
	}
	if err != nil {
		return report, err
	}
	a.notifyWaiting(ctx, deps)
	a.notifyFinished(ctx, deps)
	slog.Info("sync complete", "synced", result.Synced, "unchanged", result.Unchanged,
		"unmatched", result.Unmatched, "errored", result.Errored,
		"waiting", result.Waiting, "skipped", result.Skipped, "kids_profile", result.KidsShared)
	return report, nil
}

// notifyWaiting tells the user about books newly waiting for review. A
// failure is logged, never returned: the sync itself succeeded. It counts
// under deps.Policy(), the policy the sync gated with, not one saved since.
func (a *App) notifyWaiting(ctx context.Context, deps syncpkg.Deps) {
	prefs, err := a.Preferences()
	if err != nil {
		slog.Error("read preferences for review message", "error", err)
		return
	}
	if err := syncpkg.NotifyWaiting(ctx, a.store, deps.Notifier, deps.Policy(), prefs.ReviewNotify, time.Now()); err != nil {
		slog.Error("notify books waiting for review", "error", err)
	}
}

// notifyFinished sends the message about books the sync marked finished. A
// failure is logged, never returned: the sync itself succeeded.
func (a *App) notifyFinished(ctx context.Context, deps syncpkg.Deps) {
	prefs, err := a.Preferences()
	if err != nil {
		slog.Error("read preferences for finished message", "error", err)
		return
	}
	on := prefs.FinishedNotify == finishedNotifyOn
	if err := syncpkg.NotifyFinished(ctx, a.store, deps.Notifier, on, time.Now()); err != nil {
		slog.Error("notify finished books", "error", err)
	}
}

// syncDeps builds a sync's dependencies, failing with ErrNotConnected when
// Hardcover or Audible isn't set up yet.
func (a *App) syncDeps() (syncpkg.Deps, error) {
	hc := a.Hardcover()
	if hc == nil {
		return syncpkg.Deps{}, fmt.Errorf("Hardcover isn't connected: add your API token in the web UI or set HARDCOVER_API_TOKEN: %w", ErrNotConnected)
	}
	audibleClient, err := a.loadAudible()
	if err != nil {
		return syncpkg.Deps{}, err
	}
	urls, err := a.store.NotifyURLs()
	if err != nil {
		return syncpkg.Deps{}, err
	}
	prefs, err := a.Preferences()
	if err != nil {
		return syncpkg.Deps{}, err
	}
	start, err := a.startDate()
	if err != nil {
		return syncpkg.Deps{}, err
	}
	return syncpkg.Deps{
		StartDate:       start,
		Audible:         audibleClient,
		Hardcover:       hc,
		Store:           a.store,
		Notifier:        notify.New(urls, prefs.PublicURL),
		MatchConfidence: matchConfidences[prefs.MatchConfidence],
		SyncMode:        prefs.SyncMode,
		AskKids:         prefs.AskKids == askKidsOn,
		FinishedNotify:  prefs.FinishedNotify == finishedNotifyOn,
	}, nil
}

// ResetSync forgets every book's sync history so the next sync re-checks
// the whole library. Settings, logins and the Hardcover library are kept.
func (a *App) ResetSync() error {
	if !a.running.TryLock() {
		return ErrSyncRunning
	}
	defer a.running.Unlock()
	return a.store.ResetSync()
}

func (a *App) newAudibleClient() *audible.Client {
	c := audible.New(audiblesdk.MarketplaceUS)
	c.SetCredentialsKey(a.cfg.CredentialsKey)
	return c
}

func (a *App) loadAudible() (*audible.Client, error) {
	c := a.newAudibleClient()
	if err := c.LoadCredentialsFile(a.cfg.CredentialsPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("Audible isn't connected: connect it in the web UI or run 'sync-tool auth': %w", ErrNotConnected)
		}
		return nil, fmt.Errorf("load audible credentials: %w", err)
	}
	return c, nil
}

// startDate is the first-sync start date. SYNC_START_DATE sets it; else
// the saved one is used; else an install that has never synced saves today,
// so its first sync writes only new activity. Installs that synced before
// start dates existed keep syncing everything (nil).
func (a *App) startDate() (*time.Time, error) {
	if raw := a.cfg.StartDate; raw != "" {
		t, err := time.ParseInLocation(time.DateOnly, raw, time.Local)
		if err != nil {
			return nil, fmt.Errorf("SYNC_START_DATE %q: want YYYY-MM-DD: %w", raw, err)
		}
		if err := a.store.SetStartDate(t); err != nil {
			return nil, err
		}
		return &t, nil
	}
	t, ok, err := a.store.StartDate()
	if err != nil {
		return nil, err
	}
	if ok {
		return &t, nil
	}
	last, err := a.store.LastSync()
	if err != nil || last != nil {
		return nil, err
	}
	y, m, d := time.Now().Date()
	t = time.Date(y, m, d, 0, 0, 0, 0, time.Local)
	if err := a.store.SetStartDate(t); err != nil {
		return nil, err
	}
	return &t, nil
}
