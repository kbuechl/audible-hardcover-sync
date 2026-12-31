package hardcover

import (
	"context"
	"strings"
	"sync"
	"testing"
)

// The sync and the web UI share one Client, so its pacing state and cached
// user id must survive concurrent calls. Run with -race.
func TestClient_ConcurrentUse(t *testing.T) {
	_, c := newTestServer(t, func(query string, vars map[string]any) (any, error) {
		switch {
		case strings.Contains(query, "me {"):
			return map[string]any{"me": []map[string]any{{"id": 7, "username": "reader"}}}, nil
		case strings.Contains(query, "user_books"):
			return map[string]any{"user_books": []any{}}, nil
		default:
			return map[string]any{"search": map[string]any{"results": map[string]any{"hits": []any{}}}}, nil
		}
	})

	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := c.FetchUserBooks(ctx) // sync: caches the user id
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, err := c.SearchBooks(ctx, "dune", 5) // web UI: a manual search
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}
