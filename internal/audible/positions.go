package audible

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// lastPositionsBatch is how many ASINs go in one last-positions request.
// The endpoint's own cap is unknown; 5 were checked live, and a few dozen
// keep the URL short.
const lastPositionsBatch = 25

// LastPosition is where and when the account last left off in a book.
type LastPosition struct {
	// Status is Audible's own word for the record: "Exists", or
	// "DoesNotExist" for a book with no position.
	Status     string
	PositionMs int64
	// LastUpdatedRaw is the timestamp exactly as Audible sent it.
	LastUpdatedRaw string
	// LastUpdated is LastUpdatedRaw parsed, nil when absent or unreadable.
	LastUpdated *time.Time
}

// LastPositions reads the last listened position of each book from
// Audible's batch last-positions endpoint, one read-only GET per
// lastPositionsBatch ASINs. The result has an entry for every ASIN whose
// request was answered, with or without a timestamp; an ASIN missing from
// it was not answered. On an error it returns the entries answered before
// the failure, so a caller can tell a failed lookup from a book with no
// record.
func (c *Client) LastPositions(ctx context.Context, asins []string) (map[string]LastPosition, error) {
	out := map[string]LastPosition{}
	for start := 0; start < len(asins); start += lastPositionsBatch {
		batch := asins[start:min(start+lastPositionsBatch, len(asins))]
		raw, err := c.sdk.GetLastPositionsRaw(ctx, batch)
		if err != nil {
			return out, fmt.Errorf("audible last positions: %w", err)
		}
		got := map[string]LastPosition{}
		if err := parseLastPositions(raw, got); err != nil {
			return out, err
		}
		// An ASIN the answer leaves out has no record; it was still answered.
		for _, a := range batch {
			p, ok := got[a]
			if !ok {
				p = LastPosition{Status: "Missing"}
			}
			out[a] = p
		}
	}
	return out, nil
}

func parseLastPositions(raw []byte, out map[string]LastPosition) error {
	var resp struct {
		Annots []struct {
			ASIN string `json:"asin"`
			LPH  *struct {
				Status      string `json:"status"`
				PositionMs  int64  `json:"position_ms"`
				LastUpdated string `json:"last_updated"`
			} `json:"last_position_heard"`
		} `json:"asin_last_position_heard_annots"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("decode audible last positions: %w", err)
	}
	for _, a := range resp.Annots {
		var p LastPosition
		if a.LPH != nil {
			p = LastPosition{Status: a.LPH.Status, PositionMs: a.LPH.PositionMs, LastUpdatedRaw: a.LPH.LastUpdated}
			if p.Status == "" || p.Status == "Exists" {
				p.LastUpdated = parseLastUpdated(a.LPH.LastUpdated)
			}
		}
		out[a.ASIN] = p
	}
	return nil
}

// parseLastUpdated accepts RFC 3339 and Audible's zone-less form
// ("2026-12-23 05:23:01.757"), which it reads as UTC: checked live against
// finish times that are marked UTC.
func parseLastUpdated(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if t := parseAudibleTimestamp(s); t != nil {
		return t
	}
	for _, layout := range []string{"2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05"} {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return &t
		}
	}
	return nil
}
