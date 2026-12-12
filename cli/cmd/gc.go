package cmd

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"
)

// gcBranchJSON is one branch's reclaim cutoffs in the JSON output.
type gcBranchJSON struct {
	Branch  string           `json:"branch"`
	Cutoffs map[string]int64 `json:"cutoffs"`
}

// gcReportJSON is the JSON shape of `argon gc -o json`. It is split out of the
// command so the shape can be tested without a running server.
func gcReportJSON(dryRun bool, entriesRemoved int64, branches []gcBranchJSON) map[string]any {
	if branches == nil {
		branches = []gcBranchJSON{}
	}
	return map[string]any{
		"dry_run":         dryRun,
		"branches":        branches,
		"entries_removed": entriesRemoved,
	}
}

// gcSummaryLine is the closing line of `argon gc`. Without a cutoff there is
// no list above it, so the dry-run wording would point at nothing.
func gcSummaryLine(dryRun, hasCutoffs bool, entriesRemoved int64) string {
	if !hasCutoffs {
		return "Nothing to reclaim.\n"
	}
	if dryRun {
		return "Would remove entries below the cutoffs above (dry run).\n"
	}
	return fmt.Sprintf("Removed %d entries.\n", entriesRemoved)
}

var gcCmd = &cobra.Command{
	Use:   "gc",
	Short: "Reclaim WAL entries covered by snapshots and outside retention",
	Long: `Deletes WAL entries that no reader can need anymore: entries at or
below the newest snapshot that covers them, older than the retention
window, and not needed by a live child branch's fork point or by a pin. History
without snapshot coverage is never deleted, no matter how old.

Reclaiming entries ends time-travel, audit and undo below the cutoff —
that is what a retention window means. Use --dry-run to preview.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		projectName, _ := cmd.Flags().GetString("project")
		if projectName == "" {
			return fmt.Errorf("--project is required")
		}
		retention, _ := cmd.Flags().GetDuration("retention")
		dryRun, _ := cmd.Flags().GetBool("dry-run")

		services, err := newCommandServices(cmd)
		if err != nil {
			return fmt.Errorf("failed to connect: %w", err)
		}
		project, err := services.Projects.GetProjectByName(projectName)
		if err != nil {
			return fmt.Errorf("project %q not found: %w", projectName, err)
		}

		report, err := services.RunGC(context.Background(), project.ID, retention, dryRun)
		if err != nil {
			return fmt.Errorf("gc failed: %w", err)
		}

		if jsonOutput(cmd) {
			branches := make([]gcBranchJSON, 0, len(report.Branches))
			for _, br := range report.Branches {
				if len(br.Cutoffs) == 0 {
					continue
				}
				branches = append(branches, gcBranchJSON{Branch: br.BranchName, Cutoffs: br.Cutoffs})
			}
			return writeJSON(cmd, gcReportJSON(report.DryRun, report.EntriesRemoved, branches))
		}

		for _, br := range report.Branches {
			if len(br.Cutoffs) == 0 {
				continue
			}
			fmt.Printf("Branch %s:\n", br.BranchName)
			for coll, cutoff := range br.Cutoffs {
				fmt.Printf("  %-24s reclaim up to LSN %d\n", coll, cutoff)
			}
		}
		hasCutoffs := false
		for _, br := range report.Branches {
			if len(br.Cutoffs) > 0 {
				hasCutoffs = true
				break
			}
		}
		fmt.Print(gcSummaryLine(report.DryRun, hasCutoffs, report.EntriesRemoved))
		return nil
	},
}

func init() {
	gcCmd.Flags().StringP("project", "p", "", "Project name (required)")
	gcCmd.Flags().Duration("retention", 7*24*time.Hour, "Retention window for historical reads")
	gcCmd.Flags().Bool("dry-run", false, "Report what would be deleted without deleting")
	rootCmd.AddCommand(gcCmd)
}
