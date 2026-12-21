package cmd

import (
	"strings"
	"testing"
)

func TestSandboxCreateAndPinRejectNonPositiveTTL(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"sandbox create --ttl 0", []string{"sandbox", "create", "-p", "proj", "--ttl", "0"}},
		{"sandbox create --ttl -5m", []string{"sandbox", "create", "-p", "proj", "--ttl", "-5m"}},
		{"pin sandbox --ttl 0", []string{"pin", "sandbox", "-p", "proj", "--name", "v1", "--ttl", "0"}},
		{"pin sandbox --ttl -1h", []string{"pin", "sandbox", "-p", "proj", "--name", "v1", "--ttl", "-1h"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr, err := invokeCLI(t, "mongodb://127.0.0.1:1", tc.args...)
			if err == nil || !strings.Contains(stderr, "--ttl must be positive") {
				t.Fatalf("%v: expected --ttl must be positive before connecting, got err=%v stderr=%q", tc.args, err, stderr)
			}
		})
	}
}

func TestSandboxTTLBeyondOneYearRejectedBeforeConnecting(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"sandbox create --ttl 2000000h", []string{"sandbox", "create", "-p", "proj", "--ttl", "2000000h"}},
		{"pin sandbox --ttl 2000000h", []string{"pin", "sandbox", "-p", "proj", "--name", "v1", "--ttl", "2000000h"}},
		{"sandbox extend --ttl 2000000h", []string{"sandbox", "extend", "-p", "proj", "-b", "box", "--ttl", "2000000h"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr, err := invokeCLI(t, "mongodb://127.0.0.1:1", tc.args...)
			if err == nil || !strings.Contains(stderr, "--ttl is too large") {
				t.Fatalf("%v: expected --ttl is too large before connecting, got err=%v stderr=%q", tc.args, err, stderr)
			}
		})
	}
}

func TestSandboxCleanupHelp(t *testing.T) {
	for _, tc := range []struct {
		command string
		want    []string
	}{
		{"create", []string{"expiry alone", "credential"}},
		{"sweep", []string{"pin", "child branches", "credential", "reaped", "skipped", "sandbox list"}},
	} {
		t.Run(tc.command, func(t *testing.T) {
			stdout, stderr, err := invokeCLI(t, "mongodb://127.0.0.1:1", "sandbox", tc.command, "--help")
			if err != nil {
				t.Fatalf("help: %v %s", err, stderr)
			}
			help := strings.ToLower(strings.Join(strings.Fields(stdout), " "))
			for _, phrase := range tc.want {
				if !strings.Contains(help, phrase) {
					t.Errorf("sandbox %s help missing %q", tc.command, phrase)
				}
			}
		})
	}
}
