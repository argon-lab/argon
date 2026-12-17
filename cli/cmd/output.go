package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"
)

func formatTableTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

func jsonOutput(cmd *cobra.Command) bool {
	format, _ := cmd.Flags().GetString("output")
	return format == "json"
}

func wantsExtendedJSON(cmd *cobra.Command) (bool, error) {
	extended, err := cmd.Flags().GetBool("extended-json")
	if err != nil {
		return false, err
	}
	if extended && !jsonOutput(cmd) {
		return false, fmt.Errorf("--extended-json requires --output json")
	}
	return extended, nil
}

// One JSON value per successful command; diagnostics stay on stderr.
func writeJSON(cmd *cobra.Command, value any) error {
	return encodeJSON(cmd.OutOrStdout(), value)
}

func encodeJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func init() {
	for _, command := range []*cobra.Command{diffCmd, timeTravelQueryCmd, undoCmd} {
		command.Flags().Bool("extended-json", false, "Preserve BSON types in JSON document output")
	}
	for _, command := range []*cobra.Command{
		projectsCreateCmd, projectsListCmd, projectsDeleteCmd, branchesCreateCmd, branchesListCmd, branchesDeleteCmd,
		sandboxCreateCmd, sandboxListCmd, sandboxDiscardCmd, sandboxKeepCmd, sandboxExtendCmd, sandboxSweepCmd,
		pinCreateCmd, pinListCmd, pinDeleteCmd, pinBranchCmd, pinSandboxCmd,
		diffCmd, mergePreviewCmd, mergeCheckCmd, mergeApplyCmd, mergeListCmd, undoCmd,
		checkoutCmd, connectCmd, releaseCmd, statusCmd, doctorCmd,
		timeTravelInfoCmd, timeTravelQueryCmd, snapshotCreateCmd, snapshotListCmd,
		gcCmd, restorePreviewCmd, restoreResetCmd, restoreBranchCmd,
		migrateCmd,
	} {
		command.Flags().StringP("output", "o", "table", "Output format: table or json")
	}
}

// printIndexNotes lists the indexes a checkout built differently from their
// recorded definition or could not build.
func printIndexNotes(cmd *cobra.Command, notes []string) {
	for _, note := range notes {
		fmt.Fprintf(cmd.OutOrStdout(), "Note: %s\n", note)
	}
}
