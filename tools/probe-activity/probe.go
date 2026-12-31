package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/kbuechl/audible-hardcover-sync/internal/audible"
)

// probeSource is what runProbeActivity needs from Audible. Every call is a
// read-only GET. LastPositions is the same batch lookup the sync uses.
type probeSource interface {
	FetchLibrary(ctx context.Context) ([]audible.LibraryItem, error)
	LastPositions(ctx context.Context, asins []string) (map[string]audible.LastPosition, error)
}

type probeOptions struct {
	since    time.Time
	limit    int // most in-progress books to look up; 0 skips them
	finished int // finished books to look up; 0 skips them
	now      time.Time
}

func parseProbeFlags(args []string, now time.Time) (probeOptions, error) {
	fs := flag.NewFlagSet("probe-activity", flag.ContinueOnError)
	since := fs.String("since", now.AddDate(0, -3, 0).Format(time.DateOnly), "sample start date (YYYY-MM-DD) to count books against")
	limit := fs.Int("limit", 60, "most in-progress books to look up (0 skips them)")
	finished := fs.Int("finished", 5, "finished books to look up, to compare with their finish time (0 skips them)")
	if err := fs.Parse(args); err != nil {
		return probeOptions{}, err
	}
	if *limit < 0 {
		return probeOptions{}, errors.New("-limit must be 0 or more")
	}
	if *finished < 0 {
		return probeOptions{}, errors.New("-finished must be 0 or more")
	}
	t, err := time.ParseInLocation(time.DateOnly, *since, time.Local)
	if err != nil {
		return probeOptions{}, fmt.Errorf("-since: %w", err)
	}
	return probeOptions{since: t, limit: *limit, finished: *finished, now: now}, nil
}

// runProbeActivity reads the library and the last positions of in-progress
// books and a few finished ones, in one batched lookup, and writes its
// report to out.
func runProbeActivity(ctx context.Context, src probeSource, opt probeOptions, out io.Writer) error {
	items, err := src.FetchLibrary(ctx)
	if err != nil {
		return err
	}
	var inProgress, finished []audible.LibraryItem
	for _, it := range items {
		switch {
		case it.IsFinished:
			finished = append(finished, it)
		case it.PercentComplete > 0:
			inProgress = append(inProgress, it)
		}
	}
	nProgress, nFinished := len(inProgress), len(finished)
	sort.Slice(finished, func(i, j int) bool {
		a, b := finished[i].FinishedAt, finished[j].FinishedAt
		return a != nil && (b == nil || a.After(*b))
	})
	inProgress = inProgress[:min(opt.limit, len(inProgress))]
	finished = finished[:min(opt.finished, len(finished))]

	var asins []string
	for _, it := range append(slicesClone(inProgress), finished...) {
		asins = append(asins, it.ASIN)
	}
	positions := map[string]audible.LastPosition{}
	var lookupErr error
	if len(asins) > 0 {
		positions, lookupErr = src.LastPositions(ctx, asins)
	}

	dated, after, unanswered, unparsed := 0, 0, 0, 0
	var oldest, newest *time.Time
	maxDrift := 0.0
	for _, it := range inProgress {
		p, answered := positions[it.ASIN]
		switch {
		case !answered:
			unanswered++
		case p.LastUpdated != nil:
			dated++
			t := *p.LastUpdated
			if !t.Before(opt.since) {
				after++
			}
			if oldest == nil || t.Before(*oldest) {
				oldest = &t
			}
			if newest == nil || t.After(*newest) {
				newest = &t
			}
		case p.LastUpdatedRaw != "":
			unparsed++
		}
		if answered && it.RuntimeSeconds > 0 && p.PositionMs > 0 {
			pct := float64(p.PositionMs) / 10 / float64(it.RuntimeSeconds)
			maxDrift = math.Max(maxDrift, math.Abs(pct-it.PercentComplete))
		}
	}
	fmt.Fprintf(out, "Library: %d books, %d in progress (looked up %d), %d finished (looked up %d).\n",
		len(items), nProgress, len(inProgress), nFinished, len(finished))
	fmt.Fprintf(out, "In progress with a last-listened time: %d. Unparseable time: %d. Not answered: %d. No time: %d.\n",
		dated, unparsed, unanswered, len(inProgress)-dated-unparsed-unanswered)
	if lookupErr != nil {
		fmt.Fprintf(out, "Lookup error: %v\n", lookupErr)
	}
	if oldest != nil {
		fmt.Fprintf(out, "Last-listened times range from %s to %s.\n", oldest.Format(time.RFC3339), newest.Format(time.RFC3339))
	}
	fmt.Fprintf(out, "On or after %s: %d of %d dated in-progress books would sync.\n", opt.since.Format(time.DateOnly), after, dated)
	fmt.Fprintf(out, "Largest gap between position and Audible's percent: %.1f points.\n", maxDrift)
	if newest != nil && newest.After(opt.now.Add(5*time.Minute)) {
		fmt.Fprintln(out, "Note: the newest time is in the future, so the times are probably not UTC.")
	}

	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "\nASIN\tPCT\tFINISHED AT\tSTATUS\tPOSITION\tLAST UPDATED (raw)\tTITLE")
	for _, it := range append(inProgress, finished...) {
		fin := ""
		if it.FinishedAt != nil {
			fin = it.FinishedAt.Format(time.RFC3339)
		}
		p, answered := positions[it.ASIN]
		status, position := p.Status, ""
		if !answered {
			status = "not answered"
		} else if p.PositionMs > 0 {
			position = (time.Duration(p.PositionMs) * time.Millisecond).Truncate(time.Second).String()
		}
		fmt.Fprintf(tw, "%s\t%.1f\t%s\t%s\t%s\t%s\t%s\n", it.ASIN, it.PercentComplete, fin, status, position, p.LastUpdatedRaw, it.Title)
	}
	return tw.Flush()
}

func slicesClone(s []audible.LibraryItem) []audible.LibraryItem {
	return append([]audible.LibraryItem(nil), s...)
}
