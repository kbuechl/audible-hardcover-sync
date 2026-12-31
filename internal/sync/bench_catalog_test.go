package sync

// The matching benchmark's fake Hardcover. It answers the catalog queries
// any version of the resolver makes (this one, a fork's, a
// redesign's) from a small in-memory catalog, filling every field those
// versions read, so one fixture scores them all on the same books.
// Hardcover's search ranking can't be emulated, so each case lists the
// search results per query string, as a recording would.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	gosync "sync"
	"testing"
)

type benchBook struct {
	ID              int64    `json:"id"`
	Title           string   `json:"title"`
	Authors         []string `json:"authors"`
	Slug            string   `json:"slug"`
	DefaultAudio    *int64   `json:"default_audio,omitempty"`
	DefaultEbook    *int64   `json:"default_ebook,omitempty"`
	DefaultPhysical *int64   `json:"default_physical,omitempty"`
}

type benchEdition struct {
	ID           int64  `json:"id"`
	BookID       int64  `json:"book_id"`
	ASIN         string `json:"asin,omitempty"`
	ISBN13       string `json:"isbn_13,omitempty"`
	ISBN10       string `json:"isbn_10,omitempty"`
	Format       string `json:"format"` // audio, ebook, physical
	AudioSeconds int    `json:"audio_seconds,omitempty"`
	Pages        int    `json:"pages,omitempty"`
}

// benchMapping is an Audible link (book_mappings, platform 32).
type benchMapping struct {
	BookID     int64  `json:"book_id"`
	EditionID  *int64 `json:"edition_id,omitempty"`
	ExternalID string `json:"external_id"` // e.g. "B00ASIN:us"
}

type benchCatalog struct {
	Books    []benchBook    `json:"books"`
	Editions []benchEdition `json:"editions"`
	Mappings []benchMapping `json:"mappings"`
	// Search maps an exact query string to the book ids Hardcover returned,
	// in order. A query with no entry returns no hits.
	Search map[string][]int64 `json:"search"`
	// FailOn makes the fake answer these lookups with an error, to check
	// that a failed lookup is never scored as a deliberate abstention:
	// "search", "identifiers" (editions and Audible links) or "books".
	FailOn []string `json:"fail_on,omitempty"`
}

func formatID(f string) int {
	switch f {
	case "audio":
		return 2
	case "ebook":
		return 4
	}
	return 1
}

func (c *benchCatalog) book(id int64) *benchBook {
	for i := range c.Books {
		if c.Books[i].ID == id {
			return &c.Books[i]
		}
	}
	return nil
}

func (c *benchCatalog) edition(id int64) *benchEdition {
	for i := range c.Editions {
		if c.Editions[i].ID == id {
			return &c.Editions[i]
		}
	}
	return nil
}

func (c *benchCatalog) bookJSON(b *benchBook) map[string]any {
	if b == nil {
		return nil
	}
	return map[string]any{
		"id": b.ID, "title": b.Title, "slug": b.Slug,
		"default_audio_edition_id":    b.DefaultAudio,
		"default_ebook_edition_id":    b.DefaultEbook,
		"default_physical_edition_id": b.DefaultPhysical,
		"image":                       nil,
	}
}

func (c *benchCatalog) editionJSON(e *benchEdition) map[string]any {
	if e == nil {
		return nil
	}
	return map[string]any{
		"id": e.ID, "book_id": e.BookID, "asin": e.ASIN, "isbn_13": e.ISBN13, "isbn_10": e.ISBN10,
		"reading_format_id": formatID(e.Format), "audio_seconds": e.AudioSeconds, "pages": e.Pages,
		"edition_format": e.Format, "book": c.bookJSON(c.book(e.BookID)),
	}
}

// benchServer serves c and counts requests and top-level fields.
type benchServer struct {
	t       *testing.T
	catalog *benchCatalog

	mu       gosync.Mutex
	requests int
	fields   int
	unknown  []string
}

func newBenchServer(t *testing.T, c *benchCatalog) (*benchServer, *httptest.Server) {
	s := &benchServer{t: t, catalog: c}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	return s, srv
}

func str(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func (s *benchServer) serve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.requests++
	s.fields += topLevelFields(req.Query)
	s.mu.Unlock()
	// Plenty of budget, so the client never waits.
	w.Header().Set("RateLimit", `"bench";r=1000;t=0`)
	w.Header().Set("RateLimit-Policy", `"bench";q=1000;w=60`)

	c, v, q := s.catalog, req.Variables, req.Query
	data := map[string]any{}
	if kind := lookupKind(q); kind != "" && slices.Contains(c.FailOn, kind) {
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []any{map[string]any{"message": "bench: injected " + kind + " failure"}}})
		return
	}
	switch {
	case strings.HasPrefix(strings.TrimSpace(q), "mutation"):
		s.fail(w, "the benchmark refuses mutations")
		return
	case strings.Contains(q, "search("):
		hits := []any{}
		for _, id := range c.Search[str(v["query"])] {
			b := c.book(id)
			if b == nil {
				continue
			}
			var isbns []string
			for _, e := range c.Editions {
				if e.BookID == id && e.ISBN13 != "" {
					isbns = append(isbns, e.ISBN13)
				}
			}
			hits = append(hits, map[string]any{"document": map[string]any{
				"id": strconv.FormatInt(b.ID, 10), "title": b.Title, "author_names": b.Authors,
				"isbns": isbns, "slug": b.Slug, "release_year": 0,
			}})
		}
		data["search"] = map[string]any{"results": map[string]any{"hits": hits}}
	case strings.Contains(q, "editions(") || strings.Contains(q, "book_mappings("):
		asin, isbn := str(v["asin"]), str(v["isbn"])
		var asinIDs []string
		if ids, ok := v["asinIDs"].([]any); ok {
			for _, id := range ids {
				asinIDs = append(asinIDs, str(id))
			}
		}
		if ext := str(v["externalID"]); ext != "" {
			asinIDs = append(asinIDs, ext)
		}
		all, byASIN, byISBN := []any{}, []any{}, []any{}
		for i := range c.Editions {
			e := &c.Editions[i]
			a := asin != "" && e.ASIN == asin
			b := isbn != "" && (e.ISBN13 == isbn || e.ISBN10 == isbn)
			if a {
				byASIN = append(byASIN, c.editionJSON(e))
			}
			if b {
				byISBN = append(byISBN, c.editionJSON(e))
			}
			if a || b {
				all = append(all, c.editionJSON(e))
			}
		}
		maps := []any{}
		for _, m := range c.Mappings {
			if !slices.Contains(asinIDs, m.ExternalID) {
				continue
			}
			var ed map[string]any
			if m.EditionID != nil {
				ed = c.editionJSON(c.edition(*m.EditionID))
			}
			maps = append(maps, map[string]any{"book_id": m.BookID, "edition_id": m.EditionID, "book": c.bookJSON(c.book(m.BookID)), "edition": ed})
		}
		data["editions"], data["by_asin"], data["by_isbn"], data["book_mappings"] = all, byASIN, byISBN, maps
	case strings.Contains(q, "books("):
		var ids []int64
		if id, ok := v["bookID"].(float64); ok {
			ids = append(ids, int64(id))
		}
		if list, ok := v["ids"].([]any); ok {
			for _, id := range list {
				if f, ok := id.(float64); ok {
					ids = append(ids, int64(f))
				}
			}
		}
		books := []any{}
		for _, id := range ids {
			if b := c.book(id); b != nil {
				books = append(books, c.bookJSON(b))
			}
		}
		data["books"] = books
	default:
		s.fail(w, "unhandled query: "+firstLine(q))
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

// lookupKind names the kind of lookup q is, for FailOn.
func lookupKind(q string) string {
	switch {
	case strings.Contains(q, "search("):
		return "search"
	case strings.Contains(q, "editions(") || strings.Contains(q, "book_mappings("):
		return "identifiers"
	case strings.Contains(q, "books("):
		return "books"
	}
	return ""
}

func (s *benchServer) fail(w http.ResponseWriter, msg string) {
	s.mu.Lock()
	s.unknown = append(s.unknown, msg)
	s.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []any{map[string]any{"message": "bench: " + msg}}})
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// topLevelFields counts the fields inside the outermost braces, the unit
// the fork assumes Hardcover charges by.
func topLevelFields(q string) int {
	depth, n := 0, 0
	inParens := 0
	for i := 0; i < len(q); i++ {
		switch q[i] {
		case '(':
			inParens++
		case ')':
			inParens--
		case '{':
			if inParens == 0 {
				depth++
				if depth == 2 {
					n++
				}
			}
		case '}':
			if inParens == 0 {
				depth--
			}
		}
	}
	return max(n, 1)
}
