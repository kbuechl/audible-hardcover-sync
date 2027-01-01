package audible

import (
	"testing"
	"time"
)

func TestParseLastPositions(t *testing.T) {
	raw := []byte(`{"asin_last_position_heard_annots":[
		{"asin":"A","last_position_heard":{"last_updated":"2026-12-23 05:23:01.757","position_ms":1000,"status":"Exists"}},
		{"asin":"B","last_position_heard":{"status":"DoesNotExist"}},
		{"asin":"C","last_position_heard":{"last_updated":"garbage","status":"Exists"}},
		{"asin":"D"}
	],"response_groups":["always-returned"]}`)
	got := map[string]LastPosition{}
	if err := parseLastPositions(raw, got); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 23, 5, 23, 1, 757_000_000, time.UTC)
	if a := got["A"]; a.LastUpdated == nil || !a.LastUpdated.Equal(want) || a.PositionMs != 1000 {
		t.Errorf("A = %+v, want %v at 1000 ms", a, want)
	}
	for _, asin := range []string{"B", "C", "D"} {
		p, answered := got[asin]
		if !answered || p.LastUpdated != nil {
			t.Errorf("%s = %+v (answered %v), want answered with no time", asin, p, answered)
		}
	}
	if err := parseLastPositions([]byte("nope"), got); err == nil {
		t.Error("bad JSON accepted")
	}
}

func TestParseLastUpdated(t *testing.T) {
	want := time.Date(2023, 9, 9, 9, 8, 35, 881_000_000, time.UTC)
	for _, s := range []string{"2023-09-09 09:08:35.881", "2023-09-09T09:08:35.881Z"} {
		if got := parseLastUpdated(s); got == nil || !got.Equal(want) {
			t.Errorf("parseLastUpdated(%q) = %v, want %v", s, got, want)
		}
	}
	if parseLastUpdated("") != nil || parseLastUpdated("yesterday") != nil {
		t.Error("empty or garbage parsed")
	}
}
