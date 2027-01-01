package audible

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	audiblesdk "github.com/mstrhakr/go-audible"
)

func TestToLibraryItem(t *testing.T) {
	book := audiblesdk.Book{
		ASIN:            "B00WRHY15Y",
		ISBN13:          "",
		Title:           "A Court of Thorns and Roses",
		Authors:         []audiblesdk.Contributor{{Name: "Sarah J. Maas"}},
		IsFinished:      true,
		PercentComplete: 100,
	}

	item := toLibraryItem(book)

	if item.ASIN != "B00WRHY15Y" {
		t.Errorf("ASIN = %q", item.ASIN)
	}
	if item.Author != "Sarah J. Maas" {
		t.Errorf("Author = %q, want %q", item.Author, "Sarah J. Maas")
	}
	if !item.IsFinished {
		t.Error("IsFinished = false, want true")
	}
	if item.PercentComplete != 100 {
		t.Errorf("PercentComplete = %v, want 100", item.PercentComplete)
	}
}

func TestToLibraryItem_NoAuthor(t *testing.T) {
	item := toLibraryItem(audiblesdk.Book{ASIN: "B000000000"})
	if item.Author != "" {
		t.Errorf("Author = %q, want empty when no authors present", item.Author)
	}
}

func TestGetAuthURL(t *testing.T) {
	client := New(audiblesdk.MarketplaceUS)

	authURL, err := client.GetAuthURL()
	if err != nil {
		t.Fatalf("GetAuthURL() returned error: %v", err)
	}
	if authURL.URL == "" {
		t.Error("authURL.URL is empty, want non-empty")
	}
	if authURL.CodeVerifier == "" {
		t.Error("authURL.CodeVerifier is empty, want non-empty")
	}
	if authURL.DeviceSerial == "" {
		t.Error("authURL.DeviceSerial is empty, want non-empty")
	}
}

func TestIsAuthenticated_FreshClient(t *testing.T) {
	client := New(audiblesdk.MarketplaceUS)

	if client.IsAuthenticated() {
		t.Error("IsAuthenticated() = true for freshly-constructed client, want false")
	}
}

func TestCredentialsFile_RoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.json")

	// A freshly-constructed client has nil (not zero-value) SDK credentials,
	// and the vendored SDK's MarshalCredentials errors on nil. Seed a
	// zero-value Credentials struct via the SDK's own exported
	// SetCredentials (reachable through the wrapper's same-package sdk
	// field) so this test exercises the file I/O and JSON marshal/unmarshal
	// round-trip through this wrapper's methods, not real Audible auth
	// state — which is the correct scope for this wrapper.
	saver := New(audiblesdk.MarketplaceUS)
	saver.sdk.SetCredentials(&audiblesdk.Credentials{})
	if err := saver.SaveCredentialsFile(path); err != nil {
		t.Fatalf("SaveCredentialsFile() returned error: %v", err)
	}

	loader := New(audiblesdk.MarketplaceUS)
	if err := loader.LoadCredentialsFile(path); err != nil {
		t.Fatalf("LoadCredentialsFile() returned error: %v", err)
	}
}

func TestLoadCredentialsFile_MissingFile(t *testing.T) {
	client := New(audiblesdk.MarketplaceUS)

	path := filepath.Join(t.TempDir(), "does-not-exist.json")
	if err := client.LoadCredentialsFile(path); err == nil {
		t.Error("LoadCredentialsFile() with missing file returned nil error, want non-nil")
	}
}

func TestResponseGroups_ExtendsDefaults(t *testing.T) {
	for _, want := range []string{"listening_status", "percent_complete", "is_finished"} {
		found := false
		for _, g := range responseGroups {
			if g == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("responseGroups missing %q; got %v", want, responseGroups)
		}
	}
	for _, want := range audiblesdk.DefaultResponseGroups {
		found := false
		for _, g := range responseGroups {
			if g == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("responseGroups dropped default group %q", want)
		}
	}
}

func TestToLibraryItem_CoverURL(t *testing.T) {
	tests := []struct {
		name   string
		images audiblesdk.ProductImages
		want   string
	}{
		{name: "prefers 500px", images: audiblesdk.ProductImages{Image500: "https://m.media-amazon.com/500.jpg", Image1024: "https://m.media-amazon.com/1024.jpg"}, want: "https://m.media-amazon.com/500.jpg"},
		{name: "falls back to 1024px", images: audiblesdk.ProductImages{Image1024: "https://m.media-amazon.com/1024.jpg"}, want: "https://m.media-amazon.com/1024.jpg"},
		{name: "none", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			item := toLibraryItem(audiblesdk.Book{ASIN: "B1", ProductImages: tt.images})
			if item.CoverURL != tt.want {
				t.Errorf("CoverURL = %q, want %q", item.CoverURL, tt.want)
			}
		})
	}
}

func TestToLibraryItem_ISBNProductIDUsedAsASIN(t *testing.T) {
	// Older Audible titles use an ISBN-10 as their product id; the SDK
	// classifies it as ISBN10 and leaves ASIN empty. The item must still
	// get a unique key, or every such book collides on asin="" in state.
	item := toLibraryItem(audiblesdk.Book{ISBN10: "1250245281", Title: "Empire of the Vampire"})
	if item.ASIN != "1250245281" {
		t.Errorf("ASIN = %q, want the ISBN-10 product id", item.ASIN)
	}
	if item.ISBN10 != "1250245281" {
		t.Errorf("ISBN10 = %q, want it kept for matching", item.ISBN10)
	}
}

func TestToLibraryItem_RuntimeSeconds(t *testing.T) {
	item := toLibraryItem(audiblesdk.Book{ASIN: "B1", RuntimeMinutes: 924})
	if item.RuntimeSeconds != 924*60 {
		t.Errorf("RuntimeSeconds = %d, want %d", item.RuntimeSeconds, 924*60)
	}
}

func TestToLibraryItem_Shared(t *testing.T) {
	tests := []struct {
		name       string
		originType string
		want       bool
	}{
		{name: "sharing", originType: "Sharing", want: true},
		{name: "purchase", originType: "Purchase", want: false},
		{name: "complimentary", originType: "AudibleComplimentaryOriginal", want: false},
		{name: "absent", originType: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			item := toLibraryItem(audiblesdk.Book{ASIN: "B1", OriginType: tt.originType})
			if item.Shared != tt.want {
				t.Errorf("Shared = %v, want %v for origin_type %q", item.Shared, tt.want, tt.originType)
			}
		})
	}
}

func TestResponseGroupsIncludeOrigin(t *testing.T) {
	if !slices.Contains(responseGroups, "origin_asin") {
		t.Errorf("responseGroups missing %q; got %v", "origin_asin", responseGroups)
	}
}

func TestToLibraryItem_UnratedIsNil(t *testing.T) {
	for rating, want := range map[int]bool{-1: false, 0: false, 1: true, 5: true} {
		item := toLibraryItem(audiblesdk.Book{ProvidedReview: &audiblesdk.ProvidedReview{Ratings: &audiblesdk.ReviewRatings{OverallRating: &rating}}})
		if (item.Rating != nil) != want {
			t.Errorf("rating %d: got %v, want set %v", rating, item.Rating, want)
		}
	}
}

func TestToLibraryItem_KidsShared(t *testing.T) {
	// Shaped like the library items seen live on 2026-12-31.
	tests := []struct {
		name string
		json string
		want bool
	}{
		{"child profile", `{"asin":"B000000001","profile_sharing":{"promotable_for":[{"entityType":"PERSON","entitySubType":"CHILD"}]}}`, true},
		{"empty list", `{"asin":"B000000002","profile_sharing":{"promotable_for":[]}}`, false},
		{"group missing", `{"asin":"B000000003"}`, false},
		{"adult profile", `{"asin":"B000000004","profile_sharing":{"promotable_for":[{"entityType":"PERSON","entitySubType":"ADULT"}]}}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b audiblesdk.Book
			if err := json.Unmarshal([]byte(tt.json), &b); err != nil {
				t.Fatal(err)
			}
			if got := toLibraryItem(b).KidsShared; got != tt.want {
				t.Errorf("KidsShared = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestResponseGroupsIncludeProfileSharing(t *testing.T) {
	if !slices.Contains(responseGroups, "profile_sharing") {
		t.Errorf("responseGroups missing %q; got %v", "profile_sharing", responseGroups)
	}
}

func TestToLibraryItem_SharedFromJSON(t *testing.T) {
	// Book.UnmarshalJSON once dropped origin_type, so Shared was never set
	// for a real library.
	for raw, want := range map[string]bool{
		`{"asin":"B000000001","origin_type":"Sharing"}`:  true,
		`{"asin":"B000000002","origin_type":"Purchase"}`: false,
		`{"asin":"B000000003"}`:                          false,
	} {
		var b audiblesdk.Book
		if err := json.Unmarshal([]byte(raw), &b); err != nil {
			t.Fatal(err)
		}
		if got := toLibraryItem(b).Shared; got != want {
			t.Errorf("%s: Shared = %v, want %v", raw, got, want)
		}
	}
}
