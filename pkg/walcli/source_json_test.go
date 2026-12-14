package walcli

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSourceInfoJSONOmitsUnsetCaptureTimes(t *testing.T) {
	raw, err := json.Marshal(SourceInfo{Mode: "exact", InexactRanges: []InexactRange{}})
	if err != nil {
		t.Fatal(err)
	}
	out := string(raw)
	for _, field := range []string{"last_captured_at", "last_event_at", "waiting_since"} {
		if strings.Contains(out, field) {
			t.Errorf("unset %s is in the JSON: %s", field, out)
		}
	}
	if strings.Contains(strings.ReplaceAll(out, "\"updated_at\":\"0001-01-01T00:00:00Z\"", ""), "0001-01-01") {
		t.Errorf("a zero time is in the JSON: %s", out)
	}

	at := time.Date(2026, 12, 12, 18, 9, 59, 0, time.UTC)
	raw, err = json.Marshal(SourceInfo{LastCapturedAt: at, LastEventAt: at})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"\"last_captured_at\":\"2026-12-12T18:09:59Z\"", "\"last_event_at\":\"2026-12-12T18:09:59Z\""} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("missing %s in %s", want, raw)
		}
	}
}
