package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// getter is all the probe needs from Audible: a read-only GET of an API
// path, returning the raw body.
type getter interface {
	GetRaw(ctx context.Context, path string) ([]byte, error)
}

// documentedGroups are the response groups Audible's GET /1.0/library is
// documented to accept (audible.readthedocs.io, external API).
var documentedGroups = []string{
	"contributors", "customer_rights", "media", "price", "product_attrs", "product_desc",
	"product_details", "product_extended_attrs", "product_plan_details", "product_plans",
	"rating", "sample", "sku", "series", "reviews", "ws4v", "origin", "relationships",
	"review_attrs", "categories", "badge_types", "category_ladders", "claim_code_url",
	"in_wishlist", "is_archived", "is_downloaded", "is_finished", "is_playable",
	"is_removable", "is_returnable", "is_visible", "listening_status", "order_details",
	"origin_asin", "pdf_url", "percent_complete", "periodicals", "provided_review",
}

// guessedGroups are undocumented names tried one at a time, in case one of
// them carries kids-profile sharing. A rejected name costs one request.
var guessedGroups = []string{
	"sharing", "sharing_details", "sharing_status", "shared_with", "share_details",
	"profile_sharing", "profiles", "kids_profile", "kid_profile", "child_profile",
	"household", "family_sharing", "content_sharing", "ownership", "access_details",
}

type options struct {
	asins  []string // books the user shared with a kids profile
	titles []string // or title words that pick them, lower case
}

// normTitle lower-cases s and folds curly apostrophes, so "Ender's" on
// the command line matches "Ender’s" from Audible.
func normTitle(s string) string {
	return strings.ToLower(strings.NewReplacer("\u2019", "'", "\u2018", "'").Replace(s))
}

func parseFlags(args []string) (options, error) {
	fs := flag.NewFlagSet("probe-sharing", flag.ContinueOnError)
	asins := fs.String("asins", "", "comma-separated ASINs you shared with a kids profile (from each book's audible.com address)")
	titles := fs.String("titles", "", "comma-separated title words that pick books you shared with a kids profile (matched case-insensitively, never printed)")
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	var opt options
	for _, t := range strings.Split(*titles, ",") {
		if t = strings.TrimSpace(t); t != "" {
			opt.titles = append(opt.titles, normTitle(t))
		}
	}
	for _, a := range strings.Split(*asins, ",") {
		if a = strings.TrimSpace(a); a != "" {
			if !regexp.MustCompile(`^[A-Za-z0-9]{1,32}$`).MatchString(a) {
				return options{}, fmt.Errorf("-asins: %q is not an ASIN", a)
			}
			opt.asins = append(opt.asins, strings.ToUpper(a))
		}
	}
	return opt, nil
}

type prober struct {
	src   getter
	out   io.Writer
	pause time.Duration // between requests, to stay gentle
}

func (p *prober) get(ctx context.Context, path string) ([]byte, error) {
	if p.pause > 0 {
		time.Sleep(p.pause)
	}
	return p.src.GetRaw(ctx, path)
}

func libraryPath(groups []string, page, size int) string {
	v := url.Values{
		"response_groups": {strings.Join(groups, ",")},
		"num_results":     {strconv.Itoa(size)},
		"page":            {strconv.Itoa(page)},
		"sort_by":         {"-PurchaseDate"},
	}
	return "/1.0/library?" + v.Encode()
}

func (p *prober) run(ctx context.Context, opt options) error {
	fmt.Fprintln(p.out, "== Response groups (one small request each)")
	accepted, useful, extraKeys := p.checkGroups(ctx)
	if len(accepted) == 0 {
		return errors.New("Audible accepted none of the documented response groups")
	}
	// A guessed group Audible accepts joins the full read, so the
	// comparison below covers its fields too.
	accepted = append(accepted, useful...)

	items, err := p.library(ctx, accepted)
	if err != nil {
		return err
	}
	fmt.Fprintf(p.out, "\n== Library: %d books, %d response groups\n", len(items), len(accepted))
	flat := make(map[string]map[string][]string, len(items)) // asin → path → values
	for _, it := range items {
		asin, _ := it["asin"].(string)
		f := map[string][]string{}
		flatten("", it, f)
		flat[strings.ToUpper(asin)] = f
	}
	if len(extraKeys) > 0 {
		fmt.Fprintln(p.out, "Fields only a guessed group added:", strings.Join(extraKeys, ", "))
	}
	writeFieldSummary(p.out, flat)

	asins := append([]string(nil), opt.asins...)
	if len(opt.titles) > 0 {
		fmt.Fprintln(p.out, "\n== Books picked by title words")
		for _, t := range opt.titles {
			n := 0
			for _, it := range items {
				title, _ := it["title"].(string)
				asin, _ := it["asin"].(string)
				if asin != "" && strings.Contains(normTitle(title), t) {
					asins = append(asins, strings.ToUpper(asin))
					n++
				}
			}
			fmt.Fprintf(p.out, "%q: %d books\n", t, n)
		}
	}
	if len(asins) > 0 {
		writeDiff(p.out, flat, dedupe(asins))
	} else {
		fmt.Fprintln(p.out, "\nNo -asins or -titles given: run again with a few books you shared with a kids profile to see what sets them apart.")
	}

	picked := map[string]bool{}
	for _, a := range dedupe(asins) {
		picked[a] = true
	}
	p.collections(ctx, picked, len(items))
	p.otherEndpoints(ctx)
	return nil
}

// collections lists the account's collections without names or IDs: for
// each, its low-cardinality fields and how many of its books are among
// the picked ones, so a collection that holds the kids-profile share
// stands out.
func (p *prober) collections(ctx context.Context, picked map[string]bool, libSize int) {
	fmt.Fprintln(p.out, "\n== Collections")
	for _, list := range []string{"/1.0/collections", "/1.0/library/collections"} {
		body, err := p.get(ctx, list)
		if err != nil {
			fmt.Fprintf(p.out, "%s: %s\n", list, shortErr(err))
			continue
		}
		var resp map[string]any
		if err := json.Unmarshal(body, &resp); err != nil {
			fmt.Fprintf(p.out, "%s: not JSON\n", list)
			continue
		}
		var cols []map[string]any
		for _, v := range resp {
			if arr, ok := v.([]any); ok {
				for _, c := range arr {
					if m, ok := c.(map[string]any); ok {
						cols = append(cols, m)
					}
				}
			}
		}
		fmt.Fprintf(p.out, "%s: %d collections\n", list, len(cols))
		for i, c := range cols {
			f := map[string][]string{}
			flatten("", c, f)
			var fields []string
			for _, k := range sortedKeys(f) {
				switch {
				case !showValues(k):
					fields = append(fields, fmt.Sprintf("%s (%d)", k, len(f[k])))
				default:
					fields = append(fields, fmt.Sprintf("%s=%s", k, maskValue(bookValue(f, k))))
				}
			}
			fmt.Fprintf(p.out, "  collection %d: %s\n", i+1, strings.Join(fields, "; "))
			id := collectionID(c)
			if id == "" {
				fmt.Fprintln(p.out, "    no collection id field, members not read")
				continue
			}
			p.members(ctx, list, id, picked, libSize)
		}
	}
}

// members reads one collection's books and counts how many are picked.
func (p *prober) members(ctx context.Context, list, id string, picked map[string]bool, libSize int) {
	esc := url.PathEscape(id)
	paths := []string{list + "/" + esc + "/items", list + "/" + esc + "/products"}
	for _, path := range paths {
		body, err := p.get(ctx, path)
		if err != nil {
			fmt.Fprintf(p.out, "    %s: %s\n", strings.Replace(path, esc, "{id}", 1), shortErr(err))
			continue
		}
		var v any
		if json.Unmarshal(body, &v) != nil {
			fmt.Fprintf(p.out, "    %s: not JSON\n", strings.Replace(path, esc, "{id}", 1))
			continue
		}
		found := map[string]bool{}
		collectASINs(v, found)
		in := 0
		for a := range found {
			if picked[a] {
				in++
			}
		}
		fmt.Fprintf(p.out, "    %s: %d books, %d of the %d picked (library %d)\n",
			strings.Replace(path, esc, "{id}", 1), len(found), in, len(picked), libSize)
		return
	}
}

func collectionID(c map[string]any) string {
	for _, k := range []string{"collection_id", "id"} {
		if s, ok := c[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// collectASINs finds every "asin" string anywhere in v.
func collectASINs(v any, out map[string]bool) {
	switch t := v.(type) {
	case map[string]any:
		for k, c := range t {
			if s, ok := c.(string); ok && strings.EqualFold(k, "asin") {
				out[strings.ToUpper(s)] = true
				continue
			}
			collectASINs(c, out)
		}
	case []any:
		for _, c := range t {
			collectASINs(c, out)
		}
	}
}

func sortedKeys(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// checkGroups asks for one book with each documented group, then each
// guessed group on top of origin. It returns the documented groups Audible
// accepted, the guessed groups that added item fields, and those fields.
func (p *prober) checkGroups(ctx context.Context) (accepted, useful, extraKeys []string) {
	var rejected []string
	for _, g := range documentedGroups {
		if _, err := p.get(ctx, libraryPath([]string{g}, 1, 1)); err != nil {
			rejected = append(rejected, g)
			continue
		}
		accepted = append(accepted, g)
	}
	fmt.Fprintf(p.out, "Documented: %d accepted", len(accepted))
	if len(rejected) > 0 {
		fmt.Fprintf(p.out, ", rejected: %s", strings.Join(rejected, ", "))
	}
	fmt.Fprintln(p.out)

	base := itemKeys(p.mustGet(ctx, libraryPath([]string{"origin"}, 1, 5)))
	seen := map[string]bool{}
	for _, g := range guessedGroups {
		body, err := p.get(ctx, libraryPath([]string{"origin", g}, 1, 5))
		if err != nil {
			fmt.Fprintf(p.out, "Guessed %-16s rejected (%s)\n", g, shortErr(err))
			continue
		}
		var added []string
		for k := range itemKeys(body) {
			if !base[k] {
				added = append(added, k)
				if !seen[k] {
					seen[k] = true
					extraKeys = append(extraKeys, g+":"+k)
				}
			}
		}
		sort.Strings(added)
		// Accepted at all: it joins the full read, since five books may
		// simply hold none of what it adds.
		useful = append(useful, g)
		if len(added) == 0 {
			fmt.Fprintf(p.out, "Guessed %-16s accepted, adds nothing\n", g)
		} else {
			fmt.Fprintf(p.out, "Guessed %-16s accepted, adds: %s\n", g, strings.Join(added, ", "))
		}
	}
	sort.Strings(extraKeys)
	return accepted, useful, extraKeys
}

func (p *prober) mustGet(ctx context.Context, path string) []byte {
	b, err := p.get(ctx, path)
	if err != nil {
		return nil
	}
	return b
}

// library reads the whole library with the given groups, 50 at a time.
func (p *prober) library(ctx context.Context, groups []string) ([]map[string]any, error) {
	const size = 50
	var all []map[string]any
	for page := 1; ; page++ {
		body, err := p.get(ctx, libraryPath(groups, page, size))
		if err != nil {
			return nil, fmt.Errorf("library page %d: %w", page, err)
		}
		var resp struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, fmt.Errorf("decode library page %d: %w", page, err)
		}
		all = append(all, resp.Items...)
		if len(resp.Items) < size || page >= 100 {
			return all, nil
		}
	}
}

// otherEndpoints reports the shape of a few read-only account endpoints
// that could name a kids profile: field paths and counts only, no values.
func (p *prober) otherEndpoints(ctx context.Context) {
	fmt.Fprintln(p.out, "\n== Other endpoints (field paths only)")
	for _, path := range []string{
		"/1.0/account/information?response_groups=" + url.QueryEscape("customer_segments,directed_ids,subscription_details"),
		"/1.0/customer/information?response_groups=" + url.QueryEscape("customer_segment,migration_details"),
	} {
		body, err := p.get(ctx, path)
		name := strings.SplitN(path, "?", 2)[0]
		if err != nil {
			fmt.Fprintf(p.out, "%s: %s\n", name, shortErr(err))
			continue
		}
		var v any
		if err := json.Unmarshal(body, &v); err != nil {
			fmt.Fprintf(p.out, "%s: not JSON\n", name)
			continue
		}
		f := map[string][]string{}
		flatten("", v, f)
		paths := make([]string, 0, len(f))
		for k := range f {
			paths = append(paths, k)
		}
		sort.Strings(paths)
		fmt.Fprintf(p.out, "%s:\n", name)
		for _, k := range paths {
			fmt.Fprintf(p.out, "  %s (%d)\n", k, len(f[k]))
		}
	}
}

func itemKeys(body []byte) map[string]bool {
	var resp struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	out := map[string]bool{}
	if json.Unmarshal(body, &resp) != nil {
		return out
	}
	for _, it := range resp.Items {
		for k := range it {
			out[k] = true
		}
	}
	return out
}

// flatten turns v into path → scalar values. Array indexes become [] so
// every book's paths line up.
func flatten(prefix string, v any, out map[string][]string) {
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 0 {
			out[prefix] = append(out[prefix], "{}")
		}
		for k, c := range t {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			flatten(p, c, out)
		}
	case []any:
		if len(t) == 0 {
			out[prefix] = append(out[prefix], "[]")
		}
		for _, c := range t {
			flatten(prefix+"[]", c, out)
		}
	case nil:
		out[prefix] = append(out[prefix], "null")
	case string:
		out[prefix] = append(out[prefix], t)
	default:
		b, _ := json.Marshal(t)
		out[prefix] = append(out[prefix], string(b))
	}
}

// private matches paths whose values are titles, text, links, IDs or
// dates: the report counts them but never prints their values.
var private = regexp.MustCompile(`(?i)(title|name|summary|desc|url|link|image|asin|_id|\bid\b|sku|date|time|isbn|code|text|review|body|headline|copyright|^series|^relationships|ladders)`)

func showValues(path string) bool { return !private.MatchString(path) }

// linkLike matches values that look like links; idLike, together with a
// digit, values that look like identifiers.
var (
	linkLike = regexp.MustCompile(`(?i)(://|www\.|\.com|\.net|amzn)`)
	idLike   = regexp.MustCompile(`^[A-Za-z0-9_\-+/=.]{12,}$`)
	digit    = regexp.MustCompile(`[0-9]`)
)

// maskValue hides a value that looks like a link or an identifier, even
// on a path showValues lets through.
func maskValue(v string) string {
	for _, part := range strings.Split(v, "|") {
		if linkLike.MatchString(part) || idLike.MatchString(part) && digit.MatchString(part) {
			return "(hidden)"
		}
	}
	return v
}

// bookValue is one book's value at a path, joined when an array holds
// several, or "(absent)".
func bookValue(f map[string][]string, path string) string {
	vs, ok := f[path]
	if !ok {
		return "(absent)"
	}
	vs = append([]string(nil), vs...)
	sort.Strings(vs)
	return strings.Join(vs, "|")
}

func allPaths(flat map[string]map[string][]string) []string {
	set := map[string]bool{}
	for _, f := range flat {
		for k := range f {
			set[k] = true
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// writeFieldSummary prints, for each path with few distinct values, how
// many books have each value: a field that marks kids-profile sharing
// would show up here as a rare value.
func writeFieldSummary(w io.Writer, flat map[string]map[string][]string) {
	fmt.Fprintln(w, "\n== Fields with few distinct values (value: books)")
	for _, path := range allPaths(flat) {
		if !showValues(path) {
			continue
		}
		counts := map[string]int{}
		for _, f := range flat {
			counts[bookValue(f, path)]++
		}
		if len(counts) < 2 || len(counts) > 8 {
			continue
		}
		fmt.Fprintf(w, "%s: %s\n", path, formatCounts(counts))
	}
}

func formatCounts(counts map[string]int) string {
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if counts[keys[i]] != counts[keys[j]] {
			return counts[keys[i]] > counts[keys[j]]
		}
		return keys[i] < keys[j]
	})
	parts := make([]string, len(keys))
	for i, k := range keys {
		v := maskValue(k)
		if len(v) > 40 {
			v = v[:40] + "…"
		}
		parts[i] = fmt.Sprintf("%s: %d", v, counts[k])
	}
	return strings.Join(parts, ", ")
}

// candidate is a path where the books shared with a kids profile have a
// value that few other books have.
type candidate struct {
	path, value       string
	inShared, inOther int // books with value among shared / other books
	shared, other     int // totals
}

// writeDiff ranks the paths that best separate the given ASINs from the
// rest of the library.
func writeDiff(w io.Writer, flat map[string]map[string][]string, asins []string) {
	fmt.Fprintln(w, "\n== What sets the given books apart")
	var shared []map[string][]string
	isShared := map[string]bool{}
	for _, a := range asins {
		f, ok := flat[a]
		if !ok {
			fmt.Fprintf(w, "%s is not in this library\n", a)
			continue
		}
		isShared[a] = true
		shared = append(shared, f)
	}
	var other []map[string][]string
	for a, f := range flat {
		if !isShared[a] {
			other = append(other, f)
		}
	}
	if len(shared) == 0 || len(other) == 0 {
		fmt.Fprintln(w, "Nothing to compare.")
		return
	}
	cands := rank(shared, other, allPaths(flat))
	if len(cands) == 0 {
		fmt.Fprintln(w, "No field separates them: the marker is not in these response groups.")
		return
	}
	for i, c := range cands {
		if i == 20 {
			break
		}
		v := maskValue(c.value)
		if !showValues(c.path) {
			v = "(hidden)"
		}
		fmt.Fprintf(w, "%s = %s: %d of %d given books, %d of %d others\n", c.path, v, c.inShared, c.shared, c.inOther, c.other)
	}
}

// rank returns, per path, the value most common among shared books, kept
// when it covers at least half of them and fewer than a quarter of the
// others, best separated first.
func rank(shared, other []map[string][]string, paths []string) []candidate {
	var out []candidate
	for _, path := range paths {
		counts := map[string]int{}
		for _, f := range shared {
			counts[bookValue(f, path)]++
		}
		best, n := "", 0
		for v, c := range counts {
			if c > n || (c == n && v < best) {
				best, n = v, c
			}
		}
		inOther := 0
		for _, f := range other {
			if bookValue(f, path) == best {
				inOther++
			}
		}
		if 2*n < len(shared) || 4*inOther >= len(other) {
			continue
		}
		out = append(out, candidate{path: path, value: best, inShared: n, inOther: inOther, shared: len(shared), other: len(other)})
	}
	score := func(c candidate) float64 {
		return float64(c.inShared)/float64(c.shared) - float64(c.inOther)/float64(c.other)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if si, sj := score(out[i]), score(out[j]); si != sj {
			return si > sj
		}
		return out[i].path < out[j].path
	})
	return out
}

func dedupe(xs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

func shortErr(err error) string {
	s := err.Error()
	if len(s) > 120 {
		s = s[:120] + "…"
	}
	return s
}
