package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kbuechl/audible-hardcover-sync/internal/state"
)

// A page on another site must not be able to make the user's browser
// write through the UI, which has no login.
func TestHandler_RefusesCrossOriginWrites(t *testing.T) {
	store := newTestStore(t)
	if err := store.Upsert(state.BookState{ASIN: "A1", Title: "Book One", Unmatched: true}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	srv := New(store, &fakeSearcher{})
	body := `{"asin":"A1","hardcoverBookId":42}`

	tests := []struct {
		name    string
		method  string
		path    string
		headers map[string]string
		refused bool
	}{
		{"cross-site POST", http.MethodPost, "/api/resolve", map[string]string{"Sec-Fetch-Site": "cross-site"}, true},
		{"same-site POST from another port", http.MethodPost, "/api/resolve", map[string]string{"Sec-Fetch-Site": "same-site"}, true},
		{"foreign Origin without Sec-Fetch-Site", http.MethodPost, "/api/resolve", map[string]string{"Origin": "https://evil.example"}, true},
		{"same-origin POST", http.MethodPost, "/api/resolve", map[string]string{"Sec-Fetch-Site": "same-origin"}, false},
		{"matching Origin", http.MethodPost, "/api/resolve", map[string]string{"Origin": "http://example.com"}, false},
		{"no browser headers (curl)", http.MethodPost, "/api/resolve", nil, false},
		{"cross-site GET is a read", http.MethodGet, "/api/unmatched", map[string]string{"Sec-Fetch-Site": "cross-site"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req *http.Request
			if tt.method == http.MethodPost {
				req = httptest.NewRequest(tt.method, tt.path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
			} else {
				req = httptest.NewRequest(tt.method, tt.path, nil)
			}
			for k, v := range tt.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if got := rec.Code == http.StatusForbidden; got != tt.refused {
				t.Fatalf("status = %d, refused = %v, want refused = %v (body %q)", rec.Code, got, tt.refused, rec.Body.String())
			}
		})
	}
}
