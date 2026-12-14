package cmd

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// walkCommands visits every command under root, including root itself.
func walkCommands(cmd *cobra.Command, fn func(*cobra.Command)) {
	fn(cmd)
	for _, sub := range cmd.Commands() {
		walkCommands(sub, fn)
	}
}

// TestOutputFlagWordingIsUniform enforces a single wording for the --output
// flag across the whole CLI (issue #289): every command that offers it says
// "table or json", never the drifting "table, json".
func TestOutputFlagWordingIsUniform(t *testing.T) {
	const want = "Output format: table or json"
	seen := 0
	walkCommands(rootCmd, func(c *cobra.Command) {
		flag := c.Flags().Lookup("output")
		if flag == nil {
			return
		}
		seen++
		if flag.Usage != want {
			t.Errorf("%s --output usage is %q, want %q", c.CommandPath(), flag.Usage, want)
		}
	})
	if seen == 0 {
		t.Fatal("no --output flags found; the walk did not reach the command tree")
	}
}

// TestBranchDefaultSpelledOnce guards issue #289's first defect: the
// time-travel commands used to say "(default: main)" in the help text while
// cobra already appends `(default "main")`, printing the default twice.
// The usage string must not pre-spell the default.
func TestBranchDefaultSpelledOnce(t *testing.T) {
	for _, c := range []*cobra.Command{timeTravelInfoCmd, timeTravelQueryCmd} {
		flag := c.Flags().Lookup("branch")
		if flag == nil {
			t.Fatalf("%s has no --branch flag", c.CommandPath())
		}
		if flag.DefValue != "main" {
			t.Errorf("%s --branch default is %q, want \"main\"", c.CommandPath(), flag.DefValue)
		}
		if strings.Contains(flag.Usage, "default") {
			t.Errorf("%s --branch usage %q spells the default itself; cobra already appends it", c.CommandPath(), flag.Usage)
		}
	}
}

// TestUndoFromLSNMentionsMergeException guards issue #289's third defect:
// --from-lsn is not required when --merge is given, so the help must say so.
func TestUndoFromLSNMentionsMergeException(t *testing.T) {
	flag := undoCmd.Flags().Lookup("from-lsn")
	if flag == nil {
		t.Fatal("undo has no --from-lsn flag")
	}
	if !strings.Contains(flag.Usage, "unless --merge is given") {
		t.Errorf("undo --from-lsn usage is %q, want it to mention the --merge exception", flag.Usage)
	}
}
