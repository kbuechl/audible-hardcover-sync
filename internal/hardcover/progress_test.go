package hardcover

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestClient_FetchUserBooks_LatestReadProgress(t *testing.T) {
	_, c := newTestServer(t, func(query string, vars map[string]any) (any, error) {
		if strings.Contains(query, "me") && !strings.Contains(query, "user_books(") {
			return map[string]any{"me": []map[string]any{{"id": 42, "username": "reader"}}}, nil
		}
		if !strings.Contains(query, "progress_seconds") {
			t.Errorf("FetchUserBooks query does not select progress_seconds: %s", query)
		}
		return map[string]any{"user_books": []map[string]any{
			{"id": 200, "book_id": 888, "status_id": StatusCurrentlyReading,
				"edition":         map[string]any{"audio_seconds": 55440},
				"user_book_reads": []map[string]any{{"progress_seconds": 1200}}},
			{"id": 300, "book_id": 999, "status_id": StatusCurrentlyReading,
				"user_book_reads": []map[string]any{{"progress_seconds": nil}}},
			{"id": 400, "book_id": 111, "status_id": StatusCurrentlyReading, "edition_id": 7, "rating": 4.5, "book": map[string]any{"slug": "emma"},
				"edition":         map[string]any{"reading_format_id": 1, "pages": 435},
				"open_reads":      []map[string]any{{"id": 41, "progress_pages": 90}},
				"user_book_reads": []map[string]any{{"progress_pages": 100}}},
			{"id": 500, "book_id": 222, "status_id": StatusWantToRead, "edition_id": 8,
				"edition": map[string]any{"reading_format_id": 2}},
		}}, nil
	})

	books, err := c.FetchUserBooks(context.Background())
	if err != nil {
		t.Fatalf("FetchUserBooks() error = %v", err)
	}
	if got := books[888].ProgressSeconds; got != 1200 {
		t.Errorf("books[888].ProgressSeconds = %d, want 1200", got)
	}
	if got := books[888].AudioSeconds; got != 55440 {
		t.Errorf("books[888].AudioSeconds = %d, want 55440", got)
	}
	if got := books[999].ProgressSeconds; got != 0 {
		t.Errorf("books[999].ProgressSeconds = %d, want 0 for null progress", got)
	}
	b := books[111]
	if b.Pages != 435 || b.ProgressPages != 100 || b.Audiobook || b.EditionID == nil || *b.EditionID != 7 || b.OpenProgress[41].Pages != 90 || !b.Rated || b.Slug != "emma" {
		t.Errorf("print entry = %+v", b)
	}
	if books[888].Rated || books[888].Slug != "" {
		t.Errorf("entry without rating or book = %+v", books[888])
	}
	if !books[888].Audiobook || !books[222].Audiobook || books[999].Audiobook {
		t.Error("Audiobook should follow audio_seconds or the audio format")
	}
}

func TestClient_InsertUserBook_ReturnsID(t *testing.T) {
	_, c := newTestServer(t, func(query string, vars map[string]any) (any, error) {
		if !strings.Contains(query, "user_book_reads { id }") {
			t.Errorf("insert query = %q, want the entry's reads selected", query)
		}
		return map[string]any{"insert_user_book": map[string]any{"id": 4321, "user_book": map[string]any{
			"user_book_reads": []any{map[string]any{"id": 55}}, "edition": map[string]any{"audio_seconds": nil, "pages": 435},
			"book": map[string]any{"slug": "emma"},
		}}}, nil
	})
	e, err := c.InsertUserBook(context.Background(), 777, StatusCurrentlyReading, nil, nil, nil)
	if err != nil {
		t.Fatalf("InsertUserBook() error = %v", err)
	}
	if e.ID != 4321 || !slices.Equal(e.ReadIDs, []int64{55}) || e.Length != (EditionLength{Pages: 435}) || e.Slug != "emma" {
		t.Errorf("InsertUserBook() = %+v; want 4321, [55], 435 pages", e)
	}
}

func TestClient_SetReadProgress(t *testing.T) {
	tests := []struct {
		name         string
		existingRead []map[string]any
		audioSeconds any // edition length on Hardcover; nil when unknown
		pages        any
		wantMutation string
		wantSeconds  float64
		wantPages    bool // wantSeconds holds pages
		mutationErr  string
		wantErr      bool
	}{
		{name: "uses Hardcover edition length", existingRead: []map[string]any{{"id": 55}}, audioSeconds: 55440, wantMutation: "update_user_book_read", wantSeconds: 31046},
		{name: "falls back to Audible runtime", existingRead: []map[string]any{{"id": 55}}, audioSeconds: nil, wantMutation: "update_user_book_read", wantSeconds: 504},
		{name: "inserts read when none exists", existingRead: []map[string]any{}, audioSeconds: nil, wantMutation: "insert_user_book_read", wantSeconds: 504},
		{name: "print edition gets pages", existingRead: []map[string]any{{"id": 55}}, pages: 435, wantMutation: "update_user_book_read", wantSeconds: 243, wantPages: true},
		{name: "print edition without reads", existingRead: []map[string]any{}, pages: 435, wantMutation: "insert_user_book_read", wantSeconds: 243, wantPages: true},
		{name: "never lowers pages", existingRead: []map[string]any{{"id": 55, "progress_pages": 300}}, pages: 435},
		{name: "never lowers seconds", existingRead: []map[string]any{{"id": 55, "progress_seconds": 5000}}},
		{name: "finished read is left alone", existingRead: []map[string]any{{"id": 55, "finished_at": "2025-01-01"}}, pages: 435},
		{name: "mutation error field is an error", existingRead: []map[string]any{{"id": 55}}, wantMutation: "update_user_book_read", wantSeconds: 504, mutationErr: "nope", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var called string
			var gotSeconds any
			field := "progress_seconds"
			if tt.wantPages {
				field = "progress_pages"
			}
			_, c := newTestServer(t, func(query string, vars map[string]any) (any, error) {
				switch {
				case strings.Contains(query, "update_user_book_read"):
					called = "update_user_book_read"
					if vars["id"] != float64(55) {
						t.Errorf("update id = %v, want 55", vars["id"])
					}
					gotSeconds = vars["object"].(map[string]any)[field]
					return map[string]any{"update_user_book_read": map[string]any{"id": 55, "error": nilIfEmpty(tt.mutationErr)}}, nil
				case strings.Contains(query, "insert_user_book_read"):
					called = "insert_user_book_read"
					if vars["userBookID"] != float64(4321) {
						t.Errorf("insert user_book_id = %v, want 4321", vars["userBookID"])
					}
					gotSeconds = vars["read"].(map[string]any)[field]
					return map[string]any{"insert_user_book_read": map[string]any{"id": 56, "error": nilIfEmpty(tt.mutationErr)}}, nil
				case strings.Contains(query, "user_book_reads("):
					return map[string]any{
						"user_book_reads": tt.existingRead,
						"user_books":      []map[string]any{{"edition": map[string]any{"audio_seconds": tt.audioSeconds, "pages": tt.pages}}},
					}, nil
				}
				t.Fatalf("unexpected query: %s", query)
				return nil, nil
			})

			// 56% of a 15.4h edition = 31046s; of Audible's 900s runtime, 504s.
			written, err := c.SetReadProgress(context.Background(), 4321, 56, 900)
			if (err != nil) != tt.wantErr {
				t.Fatalf("SetReadProgress() error = %v, wantErr %v", err, tt.wantErr)
			}
			if called != tt.wantMutation {
				t.Errorf("called %q, want %q", called, tt.wantMutation)
			}
			if want := tt.wantMutation != "" && !tt.wantErr; written != want {
				t.Errorf("written = %v, want %v", written, want)
			}
			if called != "" && gotSeconds != tt.wantSeconds {
				t.Errorf("progress_seconds = %v, want %v", gotSeconds, tt.wantSeconds)
			}
		})
	}
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
