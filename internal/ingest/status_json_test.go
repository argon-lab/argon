package ingest

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// A status leaves out the timestamps it has no value for and writes the ones
// it has in UTC, whatever zone the ingester recorded them in.
func TestStatusesJSONOmitsUnsetTimesAndUsesUTC(t *testing.T) {
	east := time.FixedZone("UTC-5", -5*60*60)
	at := time.Date(2026, 12, 11, 18, 9, 59, 0, east)
	s := &Service{statuses: map[string]Status{
		"fresh": {BranchID: "fresh", State: "running", UpdatedAt: at.UTC()},
		"busy": {BranchID: "busy", State: "running", UpdatedAt: at.UTC(), LastCapturedAt: at,
			LastEventAt: at, WaitingSince: at, HeadLSN: 22,
			Source: &SourceStatus{Consistent: &ConsistentPoint{At: at}, Resync: &ResyncState{StartedAt: at}}},
	}}

	body, err := json.Marshal(s.Statuses())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "0001-01-01") {
		t.Fatalf("status reports an unset time as year 1: %s", body)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	// Statuses sorts by branch: busy, then fresh.
	for _, field := range []string{"last_captured_at", "last_event_at", "waiting_since"} {
		if _, ok := decoded[1][field]; ok {
			t.Errorf("fresh status has %s: %s", field, body)
		}
		if got := decoded[0][field]; got != "2026-12-11T23:09:59Z" {
			t.Errorf("busy %s = %v, want 2026-12-11T23:09:59Z", field, got)
		}
	}
	source := decoded[0]["source"].(map[string]any)
	if got := source["consistent"].(map[string]any)["at"]; got != "2026-12-11T23:09:59Z" {
		t.Errorf("source.consistent.at = %v, want UTC", got)
	}
	if got := source["resync"].(map[string]any)["started_at"]; got != "2026-12-11T23:09:59Z" {
		t.Errorf("source.resync.started_at = %v, want UTC", got)
	}
	// The ingester's own record keeps its zone; only the copy is converted.
	stored := s.statuses["busy"]
	if stored.LastEventAt.Location() != east || stored.Source.Consistent.At.Location() != east {
		t.Error("Statuses changed the stored status")
	}
}
