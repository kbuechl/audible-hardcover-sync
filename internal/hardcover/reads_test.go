package hardcover

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestClient_StartRead(t *testing.T) {
	started := time.Date(2026, 10, 18, 5, 29, 0, 0, time.UTC)
	tests := []struct {
		name       string
		openReads  []map[string]any
		wantID     int64
		wantInsert bool
	}{
		{"inserts when no open read exists", nil, 7001, true},
		{"adopts an existing open read instead of duplicating", []map[string]any{{"id": 6500}}, 6500, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inserted := false
			_, c := newTestServer(t, func(query string, vars map[string]any) (any, error) {
				if strings.Contains(query, "insert_user_book_read") {
					inserted = true
					read := vars["read"].(map[string]any)
					if read["started_at"] != "2026-10-18" || read["progress_seconds"] != float64(720) {
						t.Errorf("insert read = %v", read)
					}
					return map[string]any{"insert_user_book_read": map[string]any{"id": 7001, "error": nil}}, nil
				}
				if vars["since"] != "2026-10-18" {
					t.Errorf("open-read lookup since = %v, want 2026-10-18", vars["since"])
				}
				return map[string]any{"user_book_reads": tt.openReads}, nil
			})
			id, err := c.StartRead(context.Background(), 200, started, Progress{Amount: 720})
			if err != nil {
				t.Fatalf("StartRead() error = %v", err)
			}
			if id != tt.wantID || inserted != tt.wantInsert {
				t.Errorf("StartRead() = %d inserted=%v, want %d inserted=%v", id, inserted, tt.wantID, tt.wantInsert)
			}
		})
	}
}

func TestClient_FinishRead_SendsDateAndChecksError(t *testing.T) {
	_, c := newTestServer(t, func(query string, vars map[string]any) (any, error) {
		obj := vars["object"].(map[string]any)
		if obj["finished_at"] != "2026-11-02" || len(obj) != 1 {
			t.Errorf("update object = %v, want only finished_at", obj)
		}
		return map[string]any{"update_user_book_read": map[string]any{"id": 7001, "error": "not yours"}}, nil
	})
	err := c.FinishRead(context.Background(), 7001, time.Date(2026, 11, 2, 20, 0, 0, 0, time.UTC))
	if err == nil || !strings.Contains(err.Error(), "not yours") {
		t.Errorf("FinishRead() error = %v, want mutation error surfaced", err)
	}
}

func TestClient_FetchUserBooks_LastReadDate(t *testing.T) {
	_, c := newTestServer(t, func(query string, vars map[string]any) (any, error) {
		if strings.Contains(query, "me") && !strings.Contains(query, "user_books(") {
			return map[string]any{"me": []map[string]any{{"id": 42, "username": "reader"}}}, nil
		}
		return map[string]any{"user_books": []map[string]any{
			{"id": 200, "book_id": 888, "status_id": StatusRead, "last_read_date": "2026-06-27"},
			{"id": 300, "book_id": 999, "status_id": StatusRead, "last_read_date": nil},
		}}, nil
	})
	books, err := c.FetchUserBooks(context.Background())
	if err != nil {
		t.Fatalf("FetchUserBooks() error = %v", err)
	}
	if d := books[888].LastReadDate; d == nil || d.Format(dateLayout) != "2026-06-27" {
		t.Errorf("books[888].LastReadDate = %v, want 2026-06-27", d)
	}
	if books[999].LastReadDate != nil {
		t.Errorf("books[999].LastReadDate = %v, want nil", books[999].LastReadDate)
	}
}

func TestClient_ClearFinishDate(t *testing.T) {
	cleared := false
	_, c := newTestServer(t, func(query string, vars map[string]any) (any, error) {
		if strings.Contains(query, "update_user_book_read") {
			obj := vars["object"].(map[string]any)
			if v, ok := obj["finished_at"]; !ok || v != nil || vars["id"] != float64(7244600) {
				t.Errorf("update vars = %v, want finished_at null on read 7244600", vars)
			}
			cleared = true
			return map[string]any{"update_user_book_read": map[string]any{"id": 7244600, "error": nil}}, nil
		}
		return map[string]any{"user_book_reads": []map[string]any{{"id": 7244600}}, "user_books": []map[string]any{}}, nil
	})
	if err := c.ClearFinishDate(context.Background(), 19742017); err != nil {
		t.Fatalf("ClearFinishDate() error = %v", err)
	}
	if !cleared {
		t.Error("finish date was not cleared")
	}
}

func TestClient_UpdateUserBookStatus(t *testing.T) {
	rating := 4
	_, c := newTestServer(t, func(query string, vars map[string]any) (any, error) {
		if !strings.Contains(query, "update_user_book(") || vars["id"] != float64(200) {
			t.Errorf("query = %q vars = %v", query, vars)
		}
		obj := vars["object"].(map[string]any)
		if obj["status_id"] != float64(StatusRead) || obj["rating"] != float64(4) || obj["user_date"] != "2026-10-01" || len(obj) != 3 {
			t.Errorf("update object = %v", obj)
		}
		return map[string]any{"update_user_book": map[string]any{"id": 200, "error": "not yours"}}, nil
	})
	finished := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	_, err := c.UpdateUserBookStatus(context.Background(), 200, StatusRead, &rating, &finished, nil)
	if err == nil || !strings.Contains(err.Error(), "not yours") {
		t.Errorf("UpdateUserBookStatus() error = %v, want mutation error surfaced", err)
	}
}

func TestClient_UpdateUserBookStatus_StatusOnly(t *testing.T) {
	_, c := newTestServer(t, func(query string, vars map[string]any) (any, error) {
		obj := vars["object"].(map[string]any)
		if obj["status_id"] != float64(StatusCurrentlyReading) || len(obj) != 1 {
			t.Errorf("update object = %v, want only status_id", obj)
		}
		if !strings.Contains(query, "user_book_reads { id started_at finished_at ") {
			t.Errorf("update query = %q, want the entry's reads selected", query)
		}
		return map[string]any{"update_user_book": map[string]any{"id": 200, "error": nil, "user_book": map[string]any{
			"user_book_reads": []any{map[string]any{"id": 7}, map[string]any{"id": 8}},
		}}}, nil
	})
	e, err := c.UpdateUserBookStatus(context.Background(), 200, StatusCurrentlyReading, nil, nil, nil)
	if err != nil || !slices.Equal(e.ReadIDs(), []int64{7, 8}) {
		t.Errorf("UpdateUserBookStatus() = %+v, %v; want reads [7 8]", e, err)
	}
}

func TestClient_UpdateUserBookStatus_SwitchesEdition(t *testing.T) {
	_, c := newTestServer(t, func(query string, vars map[string]any) (any, error) {
		obj := vars["object"].(map[string]any)
		if obj["status_id"] != float64(StatusCurrentlyReading) || obj["edition_id"] != float64(42) || len(obj) != 2 {
			t.Errorf("update object = %v, want status_id and edition_id", obj)
		}
		if !strings.Contains(query, "edition { audio_seconds pages }") {
			t.Errorf("update query = %q, want the edition length selected", query)
		}
		return map[string]any{"update_user_book": map[string]any{"id": 200, "error": nil, "user_book": map[string]any{
			"edition": map[string]any{"audio_seconds": 36000, "pages": nil}, "user_book_reads": []any{map[string]any{"id": 7}},
		}}}, nil
	})
	edition := int64(42)
	e, err := c.UpdateUserBookStatus(context.Background(), 200, StatusCurrentlyReading, nil, nil, &edition)
	if err != nil || len(e.Reads) != 1 || e.Reads[0].Length != (EditionLength{AudioSeconds: 36000}) {
		t.Errorf("UpdateUserBookStatus() = %+v, %v; want 36000 s", e, err)
	}
}

func TestClient_FindAudioEdition(t *testing.T) {
	audio := int64(42)
	tests := []struct {
		name  string
		books []map[string]any
		want  *int64
	}{
		{"has one", []map[string]any{{"default_audio_edition_id": 42}}, &audio},
		{"none, no other format used", []map[string]any{{"default_audio_edition_id": nil, "default_ebook_edition_id": 5}}, nil},
		{"unknown book", []map[string]any{}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, c := newTestServer(t, func(string, map[string]any) (any, error) {
				return map[string]any{"books": tt.books}, nil
			})
			got, err := c.FindAudioEdition(context.Background(), 777)
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("FindAudioEdition() = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}

func TestClient_ReadIDs(t *testing.T) {
	_, c := newTestServer(t, func(query string, vars map[string]any) (any, error) {
		if !strings.Contains(query, "user_book_reads") || vars["id"] != float64(200) {
			t.Errorf("query = %q vars = %v", query, vars)
		}
		return map[string]any{"user_book_reads": []map[string]any{{"id": 11}, {"id": 12}}}, nil
	})
	ids, err := c.ReadIDs(context.Background(), 200)
	if err != nil {
		t.Fatalf("ReadIDs() error = %v", err)
	}
	if len(ids) != 2 || ids[0] != 11 || ids[1] != 12 {
		t.Errorf("ReadIDs() = %v, want [11 12]", ids)
	}
}

func TestClient_DeleteUserBookAndRead(t *testing.T) {
	tests := []struct {
		name   string
		field  string
		call   func(c *Client) error
		result any
	}{
		{"delete entry", "delete_user_book", func(c *Client) error { return c.DeleteUserBook(context.Background(), 200) }, map[string]any{"id": "200"}}, // live API: string id
		{"delete entry already gone", "delete_user_book", func(c *Client) error { return c.DeleteUserBook(context.Background(), 200) }, nil},
		{"delete read", "delete_user_book_read", func(c *Client) error { return c.DeleteRead(context.Background(), 200) }, map[string]any{"id": 200}}, // live API: number id
		{"delete read already gone", "delete_user_book_read", func(c *Client) error { return c.DeleteRead(context.Background(), 200) }, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, c := newTestServer(t, func(query string, vars map[string]any) (any, error) {
				if !strings.Contains(query, tt.field+"(") || vars["id"] != float64(200) {
					t.Errorf("query = %q vars = %v", query, vars)
				}
				return map[string]any{tt.field: tt.result}, nil
			})
			if err := tt.call(c); err != nil {
				t.Errorf("error = %v, want nil", err)
			}
		})
	}
}

func TestClient_DeleteUserBook_SurfacesGraphQLError(t *testing.T) {
	_, c := newTestServer(t, func(string, map[string]any) (any, error) {
		return nil, errors.New("not yours")
	})
	if err := c.DeleteUserBook(context.Background(), 200); err == nil || !strings.Contains(err.Error(), "not yours") {
		t.Errorf("DeleteUserBook() error = %v, want graphql error", err)
	}
	if err := c.DeleteRead(context.Background(), 200); err == nil || !strings.Contains(err.Error(), "not yours") {
		t.Errorf("DeleteRead() error = %v, want graphql error", err)
	}
}

func TestClient_UserBookDetails(t *testing.T) {
	tests := []struct {
		name  string
		books []map[string]any
		want  *UserBookDetails
	}{
		{"gone", []map[string]any{}, nil},
		{"bare entry", []map[string]any{{"rating": nil, "has_review": false, "private_notes": nil, "user_book_reads": []map[string]any{}}}, &UserBookDetails{ReadIDs: []int64{}}},
		{"rated reviewed with notes and reads", []map[string]any{{"rating": 4.5, "has_review": true, "private_notes": "hm", "edition_id": 7, "user_book_reads": []map[string]any{{"id": 11}, {"id": 12}}}},
			&UserBookDetails{Rating: ptrF(4.5), HasReview: true, HasNotes: true, EditionID: ptrI(7), ReadIDs: []int64{11, 12}}},
		{"empty notes are no notes", []map[string]any{{"rating": nil, "has_review": false, "private_notes": "", "user_book_reads": []map[string]any{}}}, &UserBookDetails{ReadIDs: []int64{}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, c := newTestServer(t, func(query string, vars map[string]any) (any, error) {
				if !strings.Contains(query, "user_books(") || vars["id"] != float64(200) {
					t.Errorf("query = %q vars = %v", query, vars)
				}
				return map[string]any{"user_books": tt.books}, nil
			})
			got, err := c.UserBookDetails(context.Background(), 200)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("UserBookDetails() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func ptrF(f float64) *float64 { return &f }

func ptrI(n int64) *int64 { return &n }

// A mutation that returns no user_book yields no read ids, not a panic.
func TestClient_NullUserBookReads(t *testing.T) {
	_, c := newTestServer(t, func(query string, vars map[string]any) (any, error) {
		if strings.Contains(query, "insert_user_book") {
			return map[string]any{"insert_user_book": map[string]any{"id": 9, "user_book": nil}}, nil
		}
		return map[string]any{"update_user_book": map[string]any{"id": 9, "error": nil, "user_book": nil}}, nil
	})
	want := Entry{ID: 9}
	e, err := c.InsertUserBook(context.Background(), 777, StatusRead, nil, nil, nil)
	if err != nil || !reflect.DeepEqual(e, want) {
		t.Errorf("InsertUserBook() = %+v, %v; want %+v", e, err, want)
	}
	e, err = c.UpdateUserBookStatus(context.Background(), 9, StatusRead, nil, nil, nil)
	if err != nil || !reflect.DeepEqual(e, want) {
		t.Errorf("UpdateUserBookStatus() = %+v, %v; want %+v", e, err, want)
	}
}
