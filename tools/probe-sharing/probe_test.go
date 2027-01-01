package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// fakeAudible answers library GETs from a fixed set of books. A book's
// "kids" field appears only when the "sharing" group is asked for, and
// the "ws4v" group and unknown guesses are rejected.
type fakeAudible struct{ paths []string }

func (f *fakeAudible) GetRaw(_ context.Context, path string) ([]byte, error) {
	f.paths = append(f.paths, path)
	u, err := url.Parse(path)
	if err != nil {
		return nil, err
	}
	switch u.Path {
	case "/1.0/library":
	case "/1.0/collections":
		return []byte(`{"collections":[{"collection_id":"c1","name":"Kids stuff","child_safe":true,"shared_with":[{"profile_id":"amzn1.account.ABCDEF123456"}]},{"collection_id":"c2","child_safe":false}]}`), nil
	case "/1.0/collections/c1/items":
		return []byte(`{"items":[{"asin":"KID1"},{"asin":"KID2"}]}`), nil
	case "/1.0/collections/c2/items":
		return []byte(`{"items":[{"asin":"OWN1"}]}`), nil
	case "/1.0/library/collections":
		return nil, errors.New("API error (status 404)")
	default:
		return []byte(`{"customer":{"sample":"https://m.media-amazon.com/x.jpg","plan":"Premium"}}`), nil
	}
	groups := strings.Split(u.Query().Get("response_groups"), ",")
	has := map[string]bool{}
	for _, g := range groups {
		has[g] = true
	}
	known := map[string]bool{"sharing": true}
	for _, g := range documentedGroups {
		known[g] = true
	}
	for _, g := range groups {
		if g == "ws4v" || !known[g] {
			return nil, errors.New("API error (status 400): invalid response group")
		}
	}
	if u.Query().Get("page") != "1" {
		return []byte(`{"items":[]}`), nil
	}
	var items []string
	for i, asin := range []string{"KID1", "KID2", "OWN1", "OWN2", "OWN3", "OWN4"} {
		kids := ""
		if has["sharing"] && strings.HasPrefix(asin, "KID") {
			kids = `,"kids":{"is_shared":true}`
		}
		items = append(items, fmt.Sprintf(`{"asin":%q,"title":"Secret Title %d","origin":{"origin_type":"Purchase"},"is_visible":%v%s}`,
			asin, i, i != 3, kids))
	}
	return []byte(`{"items":[` + strings.Join(items, ",") + `]}`), nil
}

func TestParseFlags(t *testing.T) {
	opt, err := parseFlags([]string{"-asins", " b0abc , B0DEF,"})
	if err != nil || len(opt.asins) != 2 || opt.asins[0] != "B0ABC" {
		t.Fatalf("parseFlags = %+v, %v", opt, err)
	}
	if _, err := parseFlags([]string{"-asins", "B0/../x"}); err == nil {
		t.Error("parseFlags accepted a path as an ASIN")
	}
}

func TestRun_FindsSeparatingField(t *testing.T) {
	var out strings.Builder
	fa := &fakeAudible{}
	p := &prober{src: fa, out: &out}
	if err := p.run(context.Background(), options{asins: []string{"KID1", "KID2"}}); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"rejected: ws4v",
		"Guessed sharing          accepted, adds: kids",
		"Guessed kids_profile     rejected",
		"== Library: 6 books",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Secret Title") {
		t.Errorf("report printed a title:\n%s", got)
	}
	for _, want := range []string{
		"Fields only a guessed group added: sharing:kids",
		"kids.is_shared = true: 2 of 2 given books, 0 of 4 others",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}
	for _, want := range []string{
		"collection 1: child_safe=true; collection_id (1); name (1); shared_with[].profile_id (1)",
		"/1.0/collections/{id}/items: 2 books, 2 of the 2 picked (library 6)",
		"/1.0/collections/{id}/items: 1 books, 0 of the 2 picked (library 6)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}
	for _, leak := range []string{"Kids stuff", "amzn1", "media-amazon", "c1/"} {
		if strings.Contains(got, leak) {
			t.Errorf("report leaks %q:\n%s", leak, got)
		}
	}
	readWithSharing := false
	for _, path := range fa.paths {
		if strings.Contains(path, "ws4v,") {
			t.Errorf("library read used a rejected group: %s", path)
		}
		if strings.Contains(path, "num_results=50") && strings.Contains(path, "sharing") {
			readWithSharing = true
		}
	}
	if !readWithSharing {
		t.Error("the full library read left out the accepted guessed group")
	}
}

func TestRun_PicksBooksByTitle(t *testing.T) {
	var out strings.Builder
	p := &prober{src: &fakeAudible{}, out: &out}
	opt, err := parseFlags([]string{"-titles", "SECRET TITLE 0, title 1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.run(context.Background(), opt); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{`"secret title 0": 1 books`, "kids.is_shared = true: 2 of 2 given books, 0 of 4 others"} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}
}

func TestMaskValue(t *testing.T) {
	for _, v := range []string{"https://a.b/c", "amzn1.thing", "B0ABCDEFGHIJ", "x|www.example"} {
		if maskValue(v) != "(hidden)" {
			t.Errorf("maskValue(%q) = %q", v, maskValue(v))
		}
	}
	for _, v := range []string{"true", "Purchase", "AudioPart|Sharing", "Premium Plus", "AudibleComplimentaryOriginal"} {
		if maskValue(v) != v {
			t.Errorf("maskValue(%q) = %q", v, maskValue(v))
		}
	}
}

func TestNormTitle_FoldsCurlyApostrophe(t *testing.T) {
	if !strings.Contains(normTitle("Ender\u2019s Game"), "ender's") {
		t.Error("curly apostrophe not folded")
	}
}

func TestRank(t *testing.T) {
	shared := []map[string][]string{
		{"kids.is_shared": {"true"}, "origin.origin_type": {"Purchase"}},
		{"kids.is_shared": {"true"}, "origin.origin_type": {"Purchase"}},
	}
	other := []map[string][]string{
		{"origin.origin_type": {"Purchase"}},
		{"origin.origin_type": {"Purchase"}},
		{"origin.origin_type": {"Sharing"}},
		{"origin.origin_type": {"Purchase"}},
	}
	c := rank(shared, other, []string{"kids.is_shared", "origin.origin_type"})
	if len(c) != 1 || c[0].path != "kids.is_shared" || c[0].value != "true" || c[0].inShared != 2 || c[0].inOther != 0 {
		t.Fatalf("rank = %+v, want only kids.is_shared=true", c)
	}
}

func TestShowValues_HidesPrivateFields(t *testing.T) {
	for _, p := range []string{"title", "authors[].name", "product_images.500", "origin.origin_id", "listening_status.finished_at_timestamp", "pdf_url"} {
		if showValues(p) {
			t.Errorf("showValues(%q) = true", p)
		}
	}
	for _, p := range []string{"origin.origin_type", "customer_rights.is_consumable", "is_visible"} {
		if !showValues(p) {
			t.Errorf("showValues(%q) = false", p)
		}
	}
}
