// Package notify sends unmatched-book, review and finished-book messages
// to external notification services (Slack, Discord, email, etc.) via shoutrrr.
package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/containrrr/shoutrrr"

	"github.com/kbuechl/audible-hardcover-sync/internal/state"
)

// Notifier delivers unmatched-book notifications via shoutrrr-configured
// service URLs. It implements sync.Notifier.
type Notifier struct {
	urls      []string
	publicURL string
}

// New returns a Notifier that sends to the given shoutrrr service URLs and
// links back to publicURL in messages.
func New(urls []string, publicURL string) *Notifier {
	return &Notifier{urls: urls, publicURL: publicURL}
}

// Configured reports whether any notification URL is set, i.e. whether a
// message could actually be delivered.
func (n *Notifier) Configured() bool { return len(n.urls) > 0 }

// NotifyUnmatched sends a single summary notification for items that could
// not be matched to a Hardcover book. It is a no-op when no notification
// URLs are configured or when there are no items to report.
func (n *Notifier) NotifyUnmatched(ctx context.Context, items []state.BookState) error {
	if len(n.urls) == 0 || len(items) == 0 {
		return nil
	}

	sender, err := shoutrrr.CreateSender(n.urls...)
	if err != nil {
		return fmt.Errorf("create notification sender: %w", redact(err))
	}

	msg := buildMessage(items, n.publicURL)
	for _, sendErr := range sender.Send(msg, nil) {
		if sendErr != nil {
			return fmt.Errorf("send notification: %w", redact(sendErr))
		}
	}
	return nil
}

// NotifyReview sends one message saying count books wait for the user's
// review. It is a no-op when no notification URLs are configured or count
// is zero.
func (n *Notifier) NotifyReview(ctx context.Context, count int) error {
	if len(n.urls) == 0 || count <= 0 {
		return nil
	}
	sender, err := shoutrrr.CreateSender(n.urls...)
	if err != nil {
		return fmt.Errorf("create notification sender: %w", redact(err))
	}
	for _, sendErr := range sender.Send(buildReviewMessage(count, n.publicURL), nil) {
		if sendErr != nil {
			return fmt.Errorf("send notification: %w", redact(sendErr))
		}
	}
	return nil
}

// NotifyFinished sends one message asking the user to rate the books they
// finished. Each service is tried on its own, and one accepting it counts
// as sent (the others are logged), so a broken service can't cause the
// message to repeat. attempted reports whether any service was actually
// sent the message. It is a no-op without notification URLs or books.
func (n *Notifier) NotifyFinished(ctx context.Context, books []state.FinishedBook) (attempted bool, err error) {
	if len(n.urls) == 0 || len(books) == 0 {
		return false, nil
	}
	msg := buildFinishedMessage(books)
	var failed []error
	for _, u := range n.urls {
		sent, err := send(u, msg)
		attempted = attempted || sent
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", Mask(u), err))
		}
	}
	err = errors.Join(failed...)
	if len(failed) == len(n.urls) {
		return attempted, fmt.Errorf("send notification: %w", err)
	}
	if err != nil {
		slog.Error("send finished message to some services", "error", err)
	}
	return attempted, nil
}

// reviewURL is the Hardcover page where the user rates and reviews a book.
func reviewURL(slug string) string {
	return "https://hardcover.app/books/" + slug + "/reviews/edit"
}

func buildFinishedMessage(books []state.FinishedBook) string {
	if len(books) == 1 {
		return fmt.Sprintf("You finished %s. Rate it: %s", books[0].Title, reviewURL(books[0].Slug))
	}
	lines := []string{fmt.Sprintf("You finished %d books. Rate them:", len(books))}
	for _, b := range books {
		lines = append(lines, b.Title+": "+reviewURL(b.Slug))
	}
	return strings.Join(lines, "\n")
}

func buildReviewMessage(count int, publicURL string) string {
	msg := fmt.Sprintf("%d book(s) waiting for review on Hardcover sync", count)
	if publicURL == "" {
		return msg + ". Open the web UI to review them."
	}
	return msg + ": " + strings.TrimRight(publicURL, "/") + "/#review"
}

func buildMessage(items []state.BookState, publicURL string) string {
	msg := fmt.Sprintf("%d book(s) need manual matching on Hardcover", len(items))
	if publicURL == "" {
		return msg + ". Open the web UI to match them."
	}
	// The match page is the web UI's root.
	return msg + ": " + strings.TrimRight(publicURL, "/") + "/"
}
