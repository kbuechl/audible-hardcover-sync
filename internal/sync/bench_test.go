package sync

// The matching benchmark: resolveBookID over labelled cases, against the
// fake Hardcover in bench_catalog_test.go. It reports, per case, what the
// resolver chose and how many requests it spent, and sums wrong automatic
// matches, ambiguous books accepted, missed matches and edition accuracy.
//
//	BENCH=1 go test ./internal/sync -run TestMatchingBenchmark -v
//
// BENCH_FIXTURES picks another case file (a recorded capture); BENCH_OUT
// writes the per-case results as JSON. Skipped unless BENCH is set. It fails
// when the harness breaks or a lookup fails that the case didn't expect to.
//
// TestMatchingBenchmarkCI always runs the cases marked "ci" (ordinary
// matches, identifier conflicts, abstentions and an injected failure) and
// fails when a verdict changes from testdata/bench_ci_verdicts.json, so a
// change in matching behavior is a visible diff. After an intended change:
//
//	BENCH_UPDATE=1 go test ./internal/sync -run TestMatchingBenchmarkCI
//
// The 12 synthetic cases are targeted at known failure modes; they say
// nothing about accuracy across a real library.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/kbuechl/audible-hardcover-sync/internal/audible"
	"github.com/kbuechl/audible-hardcover-sync/internal/hardcover"
)

type benchCase struct {
	Name    string `json:"name"`
	Notes   string `json:"notes"`
	CI      bool   `json:"ci"` // also run in CI by TestMatchingBenchmarkCI
	Audible struct {
		ASIN   string `json:"asin"`
		Title  string `json:"title"`
		Author string `json:"author"`
		ISBN13 string `json:"isbn13"`
		ISBN10 string `json:"isbn10"`
	} `json:"audible"`
	Catalog benchCatalog `json:"catalog"`
	Expect  struct {
		Book      int64  `json:"book"`
		Edition   *int64 `json:"edition"`
		NoMatch   bool   `json:"no_match"`  // a person should match it
		Ambiguous bool   `json:"ambiguous"` // identifiers disagree: a person should choose
		Error     bool   `json:"error"`     // the case injects a failure: the lookup must report it
	} `json:"expect"`
}

type benchResult struct {
	Case     string `json:"case"`
	Verdict  string `json:"verdict"`
	Book     int64  `json:"book"`
	Edition  *int64 `json:"edition"`
	Requests int    `json:"requests"`
	Fields   int    `json:"fields"`
	Error    string `json:"error,omitempty"`
}

// Verdicts, worst first.
const (
	verdictWrongBook      = "wrong book"         // matched automatically, to the wrong book
	verdictAmbiguousTaken = "ambiguous accepted" // identifiers disagreed and it picked one
	verdictWrongEdition   = "right book, wrong edition"
	verdictMissed         = "missed" // left for a person when a match was knowable
	verdictCorrect        = "correct"
	verdictCorrectNoMatch = "correctly left for review"
	// verdictLookupFailed is a lookup that returned an error. It is never
	// counted as correct, even where the case expects no match: an empty
	// match from a failure is not a decision to leave the book for review.
	verdictLookupFailed = "lookup failed"
)

func judge(c benchCase, m hardcover.BookMatch, err error) string {
	switch {
	case err != nil:
		return verdictLookupFailed
	case c.Expect.Ambiguous:
		if m.BookID != 0 {
			return verdictAmbiguousTaken
		}
		return verdictCorrectNoMatch
	case c.Expect.NoMatch:
		if m.BookID != 0 {
			return verdictWrongBook
		}
		return verdictCorrectNoMatch
	case m.BookID == 0:
		return verdictMissed
	case m.BookID != c.Expect.Book:
		return verdictWrongBook
	case c.Expect.Edition != nil && (m.EditionID == nil || *m.EditionID != *c.Expect.Edition):
		return verdictWrongEdition
	}
	return verdictCorrect
}

func loadBenchCases(t *testing.T, path string) []benchCase {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []benchCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return file.Cases
}

// runBench resolves each case against its own fake Hardcover. It fails t
// when the fake couldn't answer a query, when a lookup errors that the case
// didn't expect to, and when an expected failure went unreported.
func runBench(t *testing.T, cases []benchCase) []benchResult {
	t.Helper()
	var results []benchResult
	for _, c := range cases {
		srv, ts := newBenchServer(t, &c.Catalog)
		d := Deps{
			Hardcover:       hardcover.New("bench").WithEndpoint(ts.URL),
			Store:           newTestStore(t),
			MatchConfidence: 0.95, // Strict, the default preset
		}
		item := audible.LibraryItem{ASIN: c.Audible.ASIN, Title: c.Audible.Title, Author: c.Audible.Author, ISBN13: c.Audible.ISBN13, ISBN10: c.Audible.ISBN10}
		m, err := resolveBookID(context.Background(), d, item, nil)
		r := benchResult{Case: c.Name, Book: m.BookID, Edition: m.EditionID, Requests: srv.requests, Fields: srv.fields, Verdict: judge(c, m, err)}
		if err != nil {
			r.Error = err.Error()
		}
		switch {
		case len(srv.unknown) > 0:
			t.Errorf("%s: the fake Hardcover couldn't answer: %s", c.Name, strings.Join(srv.unknown, "; "))
		case err != nil && !c.Expect.Error:
			t.Errorf("%s: unexpected lookup error: %v", c.Name, err)
		case err == nil && c.Expect.Error:
			t.Errorf("%s: the injected failure was not reported (verdict %q)", c.Name, r.Verdict)
		}
		results = append(results, r)
	}
	return results
}

func TestMatchingBenchmark(t *testing.T) {
	if os.Getenv("BENCH") == "" {
		t.Skip("set BENCH=1 to run the matching benchmark")
	}
	path := os.Getenv("BENCH_FIXTURES")
	if path == "" {
		path = "testdata/bench_cases.json"
	}
	results := runBench(t, loadBenchCases(t, path))
	tally := map[string]int{}
	requests, fields := 0, 0
	for _, r := range results {
		tally[r.Verdict]++
		requests += r.Requests
		fields += r.Fields
	}

	t.Logf("%-42s %-28s %8s %6s", "case", "verdict", "requests", "fields")
	for _, r := range results {
		t.Logf("%-42s %-28s %8d %6d %s", r.Case, r.Verdict, r.Requests, r.Fields, r.Error)
	}
	n := len(results)
	t.Logf("cases %d: correct %d, correctly left for review %d, wrong book %d, ambiguous accepted %d, wrong edition %d, missed %d, lookup failed %d",
		n, tally[verdictCorrect], tally[verdictCorrectNoMatch], tally[verdictWrongBook], tally[verdictAmbiguousTaken], tally[verdictWrongEdition], tally[verdictMissed], tally[verdictLookupFailed])
	if n > 0 {
		t.Logf("requests %d (%.2f per book), top-level fields %d (%.2f per book)", requests, float64(requests)/float64(n), fields, float64(fields)/float64(n))
	}
	if out := os.Getenv("BENCH_OUT"); out != "" {
		b, _ := json.MarshalIndent(results, "", " ")
		if err := os.WriteFile(out, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

const benchCIVerdicts = "testdata/bench_ci_verdicts.json"

func TestMatchingBenchmarkCI(t *testing.T) {
	var cases []benchCase
	for _, c := range loadBenchCases(t, "testdata/bench_cases.json") {
		if c.CI {
			cases = append(cases, c)
		}
	}
	if len(cases) == 0 {
		t.Fatal("no cases are marked ci")
	}
	got := map[string]string{}
	for _, r := range runBench(t, cases) {
		got[r.Case] = r.Verdict
	}
	if os.Getenv("BENCH_UPDATE") != "" {
		b, _ := json.MarshalIndent(got, "", " ")
		if err := os.WriteFile(benchCIVerdicts, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	raw, err := os.ReadFile(benchCIVerdicts)
	if err != nil {
		t.Fatalf("%v (run with BENCH_UPDATE=1 to create it)", err)
	}
	var want map[string]string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	for name, v := range got {
		if want[name] != v {
			t.Errorf("%s: verdict %q, recorded %q (if intended, run with BENCH_UPDATE=1)", name, v, want[name])
		}
	}
	for name := range want {
		if _, ok := got[name]; !ok {
			t.Errorf("%s: recorded but no longer marked ci", name)
		}
	}
}

func TestJudge_LookupErrorIsNeverCorrect(t *testing.T) {
	var c benchCase
	c.Expect.NoMatch = true
	if v := judge(c, hardcover.BookMatch{}, errors.New("down")); v != verdictLookupFailed {
		t.Errorf("judge() = %q, want %q", v, verdictLookupFailed)
	}
	c.Expect.NoMatch, c.Expect.Ambiguous = false, true
	if v := judge(c, hardcover.BookMatch{}, errors.New("down")); v != verdictLookupFailed {
		t.Errorf("ambiguous: judge() = %q, want %q", v, verdictLookupFailed)
	}
}
