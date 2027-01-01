// Package audible is a thin wrapper around the vendored
// github.com/mstrhakr/go-audible SDK, decoupling this project's data model
// from the SDK's wire format.
package audible

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	audiblesdk "github.com/mstrhakr/go-audible"

	"github.com/kbuechl/audible-hardcover-sync/internal/secretfile"
)

// LibraryItem is the subset of Audible library data this project needs,
// decoupled from the vendored SDK's wire-format Book type.
type LibraryItem struct {
	ASIN            string
	Title           string
	Author          string
	ISBN10          string
	ISBN13          string
	IsFinished      bool
	PercentComplete float64
	// FinishedAt is the timestamp when the user finished listening to
	// the book, from Audible's listening_status.finished_at_timestamp.
	// Nil if the book isn't finished or the timestamp is absent/unparseable.
	FinishedAt *time.Time
	// LastListened is when the book was last listened to, from Audible's
	// last-positions endpoint. FetchLibrary leaves it nil; the sync fills
	// it in for the books it needs to date. Nil when unknown.
	LastListened *time.Time
	// Rating is the user's personal star rating (1-5) from Audible's
	// provided_review.ratings.overall_rating. Nil if the user hasn't
	// rated the book on Audible.
	Rating *int
	// CoverURL is Audible's cover art (500px, falling back to 1024px).
	// Empty if Audible returned no product images.
	CoverURL string
	// RuntimeSeconds is the audiobook's length, used to turn
	// PercentComplete into Hardcover's progress_seconds. 0 if unknown.
	RuntimeSeconds int
	// Shared is true when the book was shared into the household library
	// (Audible origin_type "Sharing") rather than purchased by this account.
	Shared bool
	// KidsShared is true when the account has shared the book with one of
	// its Audible kids profiles. Such books never sync: they are the
	// children's listening, not the account holder's. See kidsShared for
	// how it is detected.
	KidsShared bool
}

// originTypeSharing is the Audible origin_type of a book shared into the
// household library rather than purchased by the account.
const originTypeSharing = "Sharing"

// responseGroups extends the SDK's default set (WithResponseGroups replaces
// rather than merges, so the defaults must be repeated here explicitly).
var responseGroups = slices.Concat(audiblesdk.DefaultResponseGroups, []string{
	"listening_status", "percent_complete", "is_finished", "provided_review",
	"origin_asin", "profile_sharing",
})

type Client struct {
	sdk *audiblesdk.Client
	// credentialsKey, when set, encrypts the credentials file at rest.
	credentialsKey string
}

func New(marketplace audiblesdk.Marketplace) *Client {
	return &Client{sdk: audiblesdk.NewClient(marketplace)}
}

// SetCredentialsKey makes LoadCredentialsFile and SaveCredentialsFile
// encrypt the credentials file with key. An empty key stores plain JSON.
func (c *Client) SetCredentialsKey(key string) {
	c.credentialsKey = key
}

func (c *Client) IsAuthenticated() bool {
	return c.sdk.IsAuthenticated()
}

func (c *Client) GetAuthURL() (*audiblesdk.AuthURL, error) {
	return c.sdk.GetAuthURL()
}

func (c *Client) Authenticate(ctx context.Context, req audiblesdk.DeviceRegistrationRequest) error {
	return c.sdk.Authenticate(ctx, req)
}

// LoadCredentialsFile reads and applies credentials previously written by
// SaveCredentialsFile. The SDK's own LoadCredentials/SaveCredentials methods
// are unimplemented placeholders (see its README), so this project persists
// credentials itself via Marshal/UnmarshalCredentials. The file is
// encrypted when a key is set with SetCredentialsKey (see secretfile).
func (c *Client) LoadCredentialsFile(path string) error {
	data, err := secretfile.Read(path, c.credentialsKey)
	if err != nil {
		return fmt.Errorf("read credentials file: %w", err)
	}
	if err := c.sdk.UnmarshalCredentials(data); err != nil {
		return fmt.Errorf("unmarshal credentials: %w", err)
	}
	return nil
}

func (c *Client) SaveCredentialsFile(path string) error {
	data, err := c.sdk.MarshalCredentials()
	if err != nil {
		return fmt.Errorf("marshal credentials: %w", err)
	}
	return secretfile.Write(path, c.credentialsKey, data)
}

// Deregister removes this tool's device registration from the Audible
// account, so the saved tokens stop working.
func (c *Client) Deregister(ctx context.Context) error {
	return c.sdk.DeregisterDevice(ctx)
}

func (c *Client) FetchLibrary(ctx context.Context) ([]LibraryItem, error) {
	books, err := c.sdk.GetAllLibrary(ctx, audiblesdk.WithResponseGroups(responseGroups...))
	if err != nil {
		return nil, fmt.Errorf("fetch audible library: %w", err)
	}

	items := make([]LibraryItem, 0, len(books))
	for _, b := range books {
		items = append(items, toLibraryItem(b))
	}
	return items, nil
}

func toLibraryItem(b audiblesdk.Book) LibraryItem {
	author := ""
	if len(b.Authors) > 0 {
		author = b.Authors[0].Name
	}
	var rating *int
	if b.ProvidedReview != nil && b.ProvidedReview.Ratings != nil {
		// Audible may send 0 for a book the user hasn't rated.
		if r := b.ProvidedReview.Ratings.OverallRating; r != nil && *r > 0 {
			rating = r
		}
	}
	return LibraryItem{
		// Audible's product id is an ISBN for some older titles, which the
		// SDK files under ISBN10/ISBN13 instead of ASIN. Fall back to it so
		// every item has a unique key in state.
		ASIN:            cmp.Or(b.ASIN, b.ISBN10, b.ISBN13, b.OtherID),
		Title:           b.Title,
		Author:          author,
		ISBN10:          b.ISBN10,
		ISBN13:          b.ISBN13,
		IsFinished:      b.IsFinished,
		PercentComplete: b.PercentComplete,
		FinishedAt:      parseAudibleTimestamp(b.ListeningStatus.FinishedAtTimestamp),
		Rating:          rating,
		CoverURL:        cmp.Or(b.ProductImages.Image500, b.ProductImages.Image1024),
		RuntimeSeconds:  b.RuntimeMinutes * 60,
		Shared:          b.OriginType == originTypeSharing,
		KidsShared:      kidsShared(b),
	}
}

// kidsShared reports whether b is shared with a kids profile: its
// undocumented "profile_sharing" group lists a CHILD profile. Read off a
// real library with tools/probe-sharing on 2026-12-31: 57 of 236 books
// listed one, including every book the account holder named as shared,
// and they confirmed about 57 were shared. Every other book had an empty
// list.
func kidsShared(b audiblesdk.Book) bool {
	if b.ProfileSharing == nil {
		return false
	}
	for _, e := range b.ProfileSharing.PromotableFor {
		if strings.EqualFold(e.EntitySubType, "CHILD") {
			return true
		}
	}
	return false
}

// GetRaw is a read-only GET of an Audible API path, returning the raw
// body. It is for development tools that look at fields this project
// doesn't model.
func (c *Client) GetRaw(ctx context.Context, path string) ([]byte, error) {
	return c.sdk.GetRaw(ctx, path)
}

// parseAudibleTimestamp parses an ISO 8601 timestamp from Audible's API
// (e.g. "2025-10-11T19:34:29.561Z"). Returns nil if the string is empty
// or unparseable — the caller treats nil as "no date available".
func parseAudibleTimestamp(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		// Audible timestamps may have millisecond precision with a 'Z'
		// suffix which RFC3339 handles, but try a couple of fallbacks
		// just in case.
		t, err = time.Parse("2006-01-02T15:04:05.000000Z", s)
		if err != nil {
			return nil
		}
	}
	return &t
}
