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
