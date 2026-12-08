package notify

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/kbuechl/audible-hardcover-sync/internal/state"
)

func TestNotifier_NotifyUnmatched(t *testing.T) {
	tests := []struct {
		name      string
		urls      []string
		items     []state.BookState
		publicURL string
		wantErr   bool
	}{
		{
			name:      "no URLs configured is a no-op",
			urls:      nil,
			items:     []state.BookState{{ASIN: "A1"}},
			publicURL: "http://example.com",
			wantErr:   false,
		},
		{
			name: "no items is a no-op even with an invalid-looking URL",
			// An invalid-looking URL would normally fail sender creation; confirm we
			// never even try when there's nothing to report.
			urls:      []string{"invalid://not-a-real-service"},
			items:     nil,
			publicURL: "http://example.com",
			wantErr:   false,
		},
		{
			name:      "invalid service URL with items fails sender creation",
			urls:      []string{"invalid://not-a-real-service"},
			items:     []state.BookState{{ASIN: "A1"}},
			publicURL: "http://example.com",
			wantErr:   true,
		},
		{
			name:      "valid service URL with items sends successfully",
			urls:      []string{"logger://"},
			items:     []state.BookState{{ASIN: "A1"}, {ASIN: "A2"}},
			publicURL: "http://example.com",
			wantErr:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := New(tt.urls, tt.publicURL)
			err := n.NotifyUnmatched(context.Background(), tt.items)
			if (err != nil) != tt.wantErr {
				t.Errorf("NotifyUnmatched() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestBuildMessage(t *testing.T) {
	tests := []struct {
		name      string
		items     []state.BookState
		publicURL string
		want      string
	}{
		{
			name:      "multiple items",
			items:     []state.BookState{{ASIN: "A1"}, {ASIN: "A2"}},
			publicURL: "http://homeserver.local:8080",
			want:      "2 book(s) need manual matching on Hardcover: http://homeserver.local:8080/",
		},
		{
			name:      "single item",
			items:     []state.BookState{{ASIN: "A1"}},
			publicURL: "http://homeserver.local:8080",
			want:      "1 book(s) need manual matching on Hardcover: http://homeserver.local:8080/",
		},
		{
			name:      "trailing slash in public URL",
			items:     []state.BookState{{ASIN: "A1"}},
			publicURL: "http://homeserver.local:8080/",
			want:      "1 book(s) need manual matching on Hardcover: http://homeserver.local:8080/",
		},
		{
			name:      "no public URL",
			items:     []state.BookState{{ASIN: "A1"}},
			publicURL: "",
			want:      "1 book(s) need manual matching on Hardcover. Open the web UI to match them.",
		},
		{
			name:      "zero items",
			items:     nil,
			publicURL: "http://homeserver.local:8080",
			want:      "0 book(s) need manual matching on Hardcover: http://homeserver.local:8080/",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := buildMessage(tt.items, tt.publicURL)
			if msg != tt.want {
				t.Errorf("buildMessage() = %q, want %q", msg, tt.want)
			}
		})
	}
}

func TestBuildReviewMessage(t *testing.T) {
	tests := []struct {
		name, publicURL, want string
		count                 int
	}{
		{"with public URL", "http://homeserver.local:8080", "3 book(s) waiting for review on Hardcover sync: http://homeserver.local:8080/#review", 3},
		{"trailing slash", "http://homeserver.local:8080/", "1 book(s) waiting for review on Hardcover sync: http://homeserver.local:8080/#review", 1},
		{"no public URL", "", "2 book(s) waiting for review on Hardcover sync. Open the web UI to review them.", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := buildReviewMessage(tt.count, tt.publicURL); got != tt.want {
				t.Errorf("buildReviewMessage() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNotifier_NotifyReview_NoOp(t *testing.T) {
	if err := New(nil, "").NotifyReview(context.Background(), 2); err != nil {
		t.Errorf("no URLs: error = %v", err)
	}
	if err := New([]string{"bogus://x"}, "").NotifyReview(context.Background(), 0); err != nil {
		t.Errorf("zero count: error = %v", err)
	}
}

func TestNotifier_Configured(t *testing.T) {
	if New(nil, "").Configured() || !New([]string{"x://y"}, "").Configured() {
		t.Error("Configured() should follow whether URLs are set")
	}
}

func TestBuildFinishedMessage(t *testing.T) {
	assassin := state.FinishedBook{Title: "Royal Assassin", Slug: "royal-assassin"}
	emma := state.FinishedBook{Title: "Emma", Slug: "emma"}
	tests := []struct {
		name  string
		books []state.FinishedBook
		want  string
	}{
		{"one", []state.FinishedBook{assassin}, "You finished Royal Assassin. Rate it: https://hardcover.app/books/royal-assassin/reviews/edit"},
		{"several", []state.FinishedBook{assassin, emma}, "You finished 2 books. Rate them:\n" +
			"Royal Assassin: https://hardcover.app/books/royal-assassin/reviews/edit\nEmma: https://hardcover.app/books/emma/reviews/edit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := buildFinishedMessage(tt.books); got != tt.want {
				t.Errorf("buildFinishedMessage() = %q, want %q", got, tt.want)
			}
		})
	}
}

// One working service is enough; a broken one must not cause repeats.
func TestNotifier_NotifyFinished(t *testing.T) {
	books := []state.FinishedBook{{Title: "Emma", Slug: "emma"}}
	tests := []struct {
		name    string
		urls    []string
		books   []state.FinishedBook
		wantErr bool
	}{
		{"no URLs", nil, books, false},
		{"no books", []string{"bogus://x"}, nil, false},
		{"works", []string{"logger://"}, books, false},
		{"broken first, working second", []string{"bogus://x", "logger://"}, books, false},
		{"working first, broken second", []string{"logger://", "bogus://x"}, books, false},
		{"all broken", []string{"bogus://x", "bogus://y"}, books, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := New(tt.urls, "").NotifyFinished(context.Background(), tt.books); (err != nil) != tt.wantErr {
				t.Errorf("NotifyFinished() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// A send that reached a service counts as an attempt; a URL no sender can
// be made from does not.
func TestNotifier_NotifyFinished_Attempted(t *testing.T) {
	books := []state.FinishedBook{{Title: "Emma", Slug: "emma"}}
	for u, want := range map[string]bool{
		"bogus://x": false,
		"gotify://127.0.0.1:1/AzyoeNS.D4iJLVa?disabletls=yes": true, // nothing listens there
	} {
		attempted, err := New([]string{u}, "").NotifyFinished(context.Background(), books)
		if err == nil || attempted != want {
			t.Errorf("%s: attempted = %v, error = %v; want %v and an error", u, attempted, err, want)
		}
		if err != nil && strings.Contains(err.Error(), "AzyoeNS") {
			t.Errorf("error leaks the token: %v", err)
		}
	}
}

func TestRedact(t *testing.T) {
	inner := errors.New("connection refused")
	post := &url.Error{Op: "Post", URL: "https://example.com/hook/SECRET", Err: inner}
	for name, err := range map[string]error{
		"url.Error": post,
		"wrapped":   fmt.Errorf("send: %w", post),
		"flattened": fmt.Errorf("failed to send: %s", post), // several shoutrrr services do this
	} {
		got := redact(err).Error()
		if strings.Contains(got, "SECRET") || !strings.Contains(got, "connection refused") {
			t.Errorf("%s: redact() = %q", name, got)
		}
	}
	if redact(nil) != nil {
		t.Error("redact(nil) should be nil")
	}
}
