package mcpserver

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestMCPParseOptionalTTLMinutes(t *testing.T) {
	// Omitted or null defaults to one hour.
	for _, args := range []map[string]interface{}{{}, {"ttl_minutes": nil}} {
		got, err := parseOptionalTTLMinutes(args)
		if err != nil || got != time.Hour {
			t.Fatalf("%v: got (%v, %v), want (1h, nil)", args, got, err)
		}
	}

	got, err := parseOptionalTTLMinutes(map[string]interface{}{"ttl_minutes": float64(30)})
	if err != nil || got != 30*time.Minute {
		t.Fatalf("30: got (%v, %v), want (30m, nil)", got, err)
	}

	invalidCases := []interface{}{"abc", float64(0), float64(-5), true}
	for _, bad := range invalidCases {
		args := map[string]interface{}{"project": "demo", "pin": "v1", "ttl_minutes": bad}
		if _, err := toolSandboxCreate(context.Background(), &Server{}, args); err == nil || !strings.Contains(err.Error(), "ttl_minutes must be a positive number") {
			t.Fatalf("toolSandboxCreate(%v): expected positive number error, got %v", bad, err)
		}
		if _, err := toolPinSandbox(context.Background(), &Server{}, args); err == nil || !strings.Contains(err.Error(), "ttl_minutes must be a positive number") {
			t.Fatalf("toolPinSandbox(%v): expected positive number error, got %v", bad, err)
		}
	}
}
