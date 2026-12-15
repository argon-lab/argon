package server

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestParseOptionalTTLMinutes(t *testing.T) {
	// Omitted (nil) yields 0 so SandboxService applies DefaultTTL (1h).
	got, err := parseOptionalTTLMinutes(nil)
	if err != nil || got != 0 {
		t.Fatalf("nil: got (%v, %v), want (0, nil)", got, err)
	}

	pos := 15.0
	got, err = parseOptionalTTLMinutes(&pos)
	if err != nil || got != 15*time.Minute {
		t.Fatalf("15: got (%v, %v), want (15m, nil)", got, err)
	}

	for _, bad := range []float64{0, -5, 1e-12, math.NaN(), math.Inf(1), math.Inf(-1)} {
		v := bad
		_, err := parseOptionalTTLMinutes(&v)
		if err == nil || !strings.Contains(err.Error(), "ttl_minutes must be positive") {
			t.Fatalf("%v: expected ttl_minutes must be positive, got %v", bad, err)
		}
	}
}

func TestParseOptionalTTLMinutesBoundsAtOneYear(t *testing.T) {
	atLimit := float64(365 * 24 * 60)
	if got, err := parseOptionalTTLMinutes(&atLimit); err != nil || got != 365*24*time.Hour {
		t.Fatalf("one year: got (%v, %v), want (8760h, nil)", got, err)
	}
	// 99999999999 minutes wrapped into a wrong expiry before the bound existed.
	for _, v := range []float64{atLimit + 1, 99999999999} {
		got, err := parseOptionalTTLMinutes(&v)
		if err == nil || !strings.Contains(err.Error(), "too large") {
			t.Fatalf("ttl_minutes=%v: expected too large error, got (%v, %v)", v, got, err)
		}
	}
}
