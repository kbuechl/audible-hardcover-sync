package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kbuechl/audible-hardcover-sync/internal/audible"
)

type fakeProbe struct {
	items     []audible.LibraryItem
	positions map[string]audible.LastPosition
	asked     [][]string
}

func (f *fakeProbe) FetchLibrary(context.Context) ([]audible.LibraryItem, error) { return f.items, nil }

func (f *fakeProbe) LastPositions(_ context.Context, asins []string) (map[string]audible.LastPosition, error) {
	f.asked = append(f.asked, asins)
	out := map[string]audible.LastPosition{}
	for _, a := range asins {
		if p, ok := f.positions[a]; ok {
			out[a] = p
		}
	}
	return out, nil
}

func probeLibrary() *fakeProbe {
	recent := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	old := time.Date(2025, 1, 2, 9, 0, 0, 0, time.UTC)
	fin := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	return &fakeProbe{
		items: []audible.LibraryItem{
			{ASIN: "RECENT", Title: "Recent", PercentComplete: 50, RuntimeSeconds: 3600},
			{ASIN: "OLD", Title: "Old", PercentComplete: 10, RuntimeSeconds: 3600},
			{ASIN: "UNDATED", Title: "Undated", PercentComplete: 5},
			{ASIN: "UNANSWERED", Title: "Unanswered", PercentComplete: 7},
			{ASIN: "FIN", Title: "Finished", IsFinished: true, PercentComplete: 100, FinishedAt: &fin},
			{ASIN: "UNSTARTED", Title: "Unstarted"},
		},
		positions: map[string]audible.LastPosition{
			"RECENT":  {Status: "Exists", PositionMs: 1_800_000, LastUpdatedRaw: "2026-12-20 09:00:00", LastUpdated: &recent},
			"OLD":     {Status: "Exists", PositionMs: 360_000, LastUpdatedRaw: "2025-01-02 09:00:00", LastUpdated: &old},
			"UNDATED": {Status: "DoesNotExist"},
			"FIN":     {Status: "Exists", LastUpdatedRaw: "2026-11-01 00:00:00", LastUpdated: &fin},
		},
	}
}

func TestProbeActivity_Report(t *testing.T) {
	src := probeLibrary()
	opt := probeOptions{since: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), limit: 10, finished: 5, now: time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)}
	var out bytes.Buffer
	if err := runProbeActivity(context.Background(), src, opt, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"Library: 6 books, 4 in progress (looked up 4), 1 finished (looked up 1).",
		"In progress with a last-listened time: 2. Unparseable time: 0. Not answered: 1. No time: 1.",
		"On or after 2026-06-01: 1 of 2 dated in-progress books would sync.",
		"Largest gap between position and Audible's percent: 0.0 points.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q\n%s", want, got)
		}
	}
	if len(src.asked) != 1 || strings.Join(src.asked[0], ",") != "RECENT,OLD,UNDATED,UNANSWERED,FIN" {
		t.Errorf("asked %v, want one batch of in-progress then finished, never unstarted", src.asked)
	}
}

// Zero skips a category; with both zero nothing is looked up.
func TestProbeActivity_ZeroSkips(t *testing.T) {
	for _, tt := range []struct {
		limit, finished int
		want            string
	}{
		{0, 5, "FIN"},
		{10, 0, "RECENT,OLD,UNDATED,UNANSWERED"},
		{0, 0, ""},
	} {
		src := probeLibrary()
		opt := probeOptions{since: time.Now(), limit: tt.limit, finished: tt.finished, now: time.Now()}
		if err := runProbeActivity(context.Background(), src, opt, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		got := ""
		if len(src.asked) > 0 {
			got = strings.Join(src.asked[0], ",")
		}
		if got != tt.want {
			t.Errorf("limit %d, finished %d: asked %q, want %q", tt.limit, tt.finished, got, tt.want)
		}
	}
}

func TestParseProbeFlags(t *testing.T) {
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.Local)
	tests := []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{"defaults", nil, false},
		{"zero limit skips in-progress books", []string{"-limit", "0"}, false},
		{"zero finished skips finished books", []string{"-finished", "0"}, false},
		{"negative limit", []string{"-limit", "-1"}, true},
		{"negative finished", []string{"-finished", "-1"}, true},
		{"bad date", []string{"-since", "June"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseProbeFlags(tt.args, now)
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
	opt, err := parseProbeFlags([]string{"-since", "2026-06-01", "-limit", "3"}, now)
	if err != nil || opt.since.Format(time.DateOnly) != "2026-06-01" || opt.limit != 3 || opt.finished != 5 {
		t.Errorf("got %+v, %v", opt, err)
	}
}
