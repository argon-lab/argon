package cmd

import (
	"fmt"
	"time"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/spf13/cobra"
)

var restoreCmd = &cobra.Command{
	Use:   "restore",
	Short: "Rewind a branch or fork history into a new branch",
	Long: `Restore rewinds a branch's head to a historical point (by LSN or
RFC3339 time), or forks the historical state into a new branch without
touching the original. Resets are recorded, never destructive: the
discarded entries stay in the WAL for audit, and branches forked from
the pre-reset head (or pins on it) keep reading the old state, however
many resets follow.

History a reset discarded can still be forked with "restore branch"; that
is how it is recovered. A reset to a point inside discarded history is
refused, because that point is no longer on the branch's timeline.`,
}

// restoreTargetWith resolves the --lsn/--time flags to a concrete LSN. When
// recordedOnly is set ("restore branch"), a failed drain does not stop an
// --lsn at or below the branch's recorded head.
func restoreTargetWith(cmd *cobra.Command, services *walcli.Services, branchID string, recordedOnly bool) (int64, error) {
	lsnSet := cmd.Flags().Changed("lsn")
	if lsnSet == cmd.Flags().Changed("time") {
		return 0, fmt.Errorf("exactly one of --lsn or --time is required")
	}
	lsn, _ := cmd.Flags().GetInt64("lsn")
	if recordedOnly {
		if err := services.SyncBranchAtRecordedLSN(cmd.Context(), branchID, lsn, lsnSet); err != nil {
			return 0, err
		}
	} else if err := services.SyncBranch(cmd.Context(), branchID); err != nil {
		return 0, err
	}
	if lsnSet {
		lsn, _ := cmd.Flags().GetInt64("lsn")
		return lsn, nil
	}
	atTime, _ := cmd.Flags().GetString("time")
	t, err := time.Parse(time.RFC3339, atTime)
	if err != nil {
		return 0, fmt.Errorf("invalid --time (want RFC3339, e.g. 2026-07-07T12:00:00Z): %w", err)
	}
	branch, err := services.Branches.GetBranchByID(branchID)
	if err != nil {
		return 0, err
	}
	target, err := services.TimeTravel.FindLSNAtTime(branch, t)
	if err != nil {
		return 0, fmt.Errorf("failed to resolve time to LSN: %w", err)
	}
	return target, nil
}

// restorePreviewJSON is the JSON shape of `argon restore preview -o json`.
func restorePreviewJSON(branch string, currentLSN, targetLSN int64, discard int, affected map[string]int) map[string]any {
	if affected == nil {
		affected = map[string]int{}
	}
	return map[string]any{
		"branch":                branch,
		"current_lsn":           currentLSN,
		"target_lsn":            targetLSN,
		"operations_to_discard": discard,
		"affected_collections":  affected,
	}
}

// restoreResetJSON is the JSON shape of `argon restore reset -o json`. The
// backup branch is reported only when one was created.
func restoreResetJSON(branch string, targetLSN int64, backup string) map[string]any {
	value := map[string]any{"branch": branch, "target_lsn": targetLSN}
	if backup != "" {
		value["backup_branch"] = backup
	}
	return value
}

// restoreBranchJSON is the JSON shape of `argon restore branch -o json`.
func restoreBranchJSON(branch string, targetLSN int64) map[string]any {
	return map[string]any{"branch": branch, "target_lsn": targetLSN}
}

var restorePreviewCmd = &cobra.Command{
	Use:   "preview",
	Short: "Show what a reset would discard",
	RunE: func(cmd *cobra.Command, args []string) error {
		projectName, _ := cmd.Flags().GetString("project")
		branchName, _ := cmd.Flags().GetString("branch")

		services, err := newCommandServices(cmd)
		if err != nil {
			return fmt.Errorf("failed to connect: %w", err)
		}
		branchID, err := resolveBranch(services, projectName, branchName)
		if err != nil {
			return err
		}
		target, err := restoreTargetWith(cmd, services, branchID, false)
		if err != nil {
			return err
		}

		preview, err := services.Restore.GetRestorePreview(branchID, target)
		if err != nil {
			return err
		}
		if jsonOutput(cmd) {
			return writeJSON(cmd, restorePreviewJSON(preview.BranchName, preview.CurrentLSN, preview.TargetLSN, preview.OperationsToDiscard, preview.AffectedCollections))
		}
		fmt.Printf("Branch:  %s (head LSN %d)\n", preview.BranchName, preview.CurrentLSN)
		fmt.Printf("Target:  LSN %d\n", preview.TargetLSN)
		fmt.Printf("Discards %d operation(s)\n", preview.OperationsToDiscard)
		for collection, count := range preview.AffectedCollections {
			fmt.Printf("  %-24s %d\n", collection, count)
		}
		fmt.Println("Discarded entries stay in the WAL for audit; a reset is recorded, not destructive.")
		return nil
	},
}

var restoreResetCmd = &cobra.Command{
	Use:   "reset",
	Short: "Rewind the branch head to a historical point",
	RunE: func(cmd *cobra.Command, args []string) error {
		projectName, _ := cmd.Flags().GetString("project")
		branchName, _ := cmd.Flags().GetString("branch")
		backup, _ := cmd.Flags().GetString("backup")

		services, err := newCommandServices(cmd)
		if err != nil {
			return fmt.Errorf("failed to connect: %w", err)
		}
		project, err := services.Projects.GetProjectByName(projectName)
		if err != nil {
			return notFound(err, "project %q", projectName)
		}
		branchID, err := resolveBranch(services, projectName, branchName)
		if err != nil {
			return err
		}
		target, err := restoreTargetWith(cmd, services, branchID, false)
		if err != nil {
			return err
		}

		current, err := services.Branches.GetBranchByID(branchID)
		if err != nil {
			return err
		}
		if current.IsLive() {
			return fmt.Errorf("stop writers and run argon release before resetting a live branch")
		}
		// Check the target before forking a backup, so a refused reset does
		// not leave a backup branch behind.
		if err := services.Restore.ValidateRestore(branchID, target); err != nil {
			return err
		}

		if backup != "" {
			branch, err := services.Branches.GetBranchByID(branchID)
			if err != nil {
				return err
			}
			if _, err := services.Restore.CreateBranchAtLSN(project.ID, branchID, backup, branch.HeadLSN); err != nil {
				return fmt.Errorf("failed to create backup branch: %w", err)
			}
			if !jsonOutput(cmd) {
				fmt.Printf("Backup branch %q created at LSN %d\n", backup, branch.HeadLSN)
			}
		}

		branch, err := services.Restore.ResetBranchToLSN(branchID, target)
		if err != nil {
			return err
		}
		if jsonOutput(cmd) {
			return writeJSON(cmd, restoreResetJSON(branch.Name, branch.HeadLSN, backup))
		}
		fmt.Printf("Reset %s to LSN %d\n", branch.Name, branch.HeadLSN)

		return nil
	},
}

var restoreBranchCmd = &cobra.Command{
	Use:   "branch",
	Short: "Fork the historical state into a new branch",
	RunE: func(cmd *cobra.Command, args []string) error {
		projectName, _ := cmd.Flags().GetString("project")
		branchName, _ := cmd.Flags().GetString("branch")
		as, _ := cmd.Flags().GetString("as")

		services, err := newCommandServices(cmd)
		if err != nil {
			return fmt.Errorf("failed to connect: %w", err)
		}
		project, err := services.Projects.GetProjectByName(projectName)
		if err != nil {
			return notFound(err, "project %q", projectName)
		}
		branchID, err := resolveBranch(services, projectName, branchName)
		if err != nil {
			return err
		}
		target, err := restoreTargetWith(cmd, services, branchID, true)
		if err != nil {
			return err
		}

		branch, err := services.Restore.CreateBranchAtLSN(project.ID, branchID, as, target)
		if err != nil {
			return err
		}
		if jsonOutput(cmd) {
			return writeJSON(cmd, restoreBranchJSON(branch.Name, branch.HeadLSN))
		}
		fmt.Printf("Created branch %q at LSN %d\n", branch.Name, branch.HeadLSN)
		return nil
	},
}

func addRestoreTargetFlags(cmd *cobra.Command) {
	cmd.Flags().StringP("project", "p", "", "Project name (required)")
	cmd.Flags().StringP("branch", "b", "main", "Branch to restore")
	cmd.Flags().Int64("lsn", 0, "Target LSN")
	cmd.Flags().String("time", "", "Target RFC3339 time (alternative to --lsn)")
	_ = cmd.MarkFlagRequired("project")
}

func init() {
	addRestoreTargetFlags(restorePreviewCmd)
	addRestoreTargetFlags(restoreResetCmd)
	restoreResetCmd.Flags().String("backup", "", "Fork this backup branch at the current head before resetting")
	addRestoreTargetFlags(restoreBranchCmd)
	restoreBranchCmd.Flags().String("as", "", "Name for the new branch (required)")
	_ = restoreBranchCmd.MarkFlagRequired("as")

	restoreCmd.AddCommand(restorePreviewCmd, restoreResetCmd, restoreBranchCmd)
	rootCmd.AddCommand(restoreCmd)
}
