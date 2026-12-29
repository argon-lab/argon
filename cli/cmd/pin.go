package cmd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/spf13/cobra"
)

var pinCmd = &cobra.Command{
	Use:   "pin",
	Short: "Pin branch states as named, immutable datasets",
	Long: `A pin is a named, immutable reference to a branch state — Argon's
tag. Pinned history survives garbage collection and branch resets
forever, so a pinned eval dataset materializes identically no matter
what happens to the branch afterwards. Fork branches or TTL sandboxes
from a pin to run against the pinned state.`,
}

// resolvePin loads the project and pin named by the shared flags.
func resolvePin(services *walcli.Services, projectName, pinName string) (projectID string, pinBranchID string, pinLSN int64, err error) {
	project, err := services.Projects.GetProjectByName(projectName)
	if err != nil {
		return "", "", 0, notFound(err, "project %q", projectName)
	}
	p, err := services.Pins.Get(project.ID, pinName)
	if err != nil {
		return "", "", 0, err
	}
	return project.ID, p.BranchID, p.LSN, nil
}

var pinCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Pin a branch state under a name",
	RunE: func(cmd *cobra.Command, args []string) error {
		projectName, _ := cmd.Flags().GetString("project")
		branchName, _ := cmd.Flags().GetString("branch")
		name, _ := cmd.Flags().GetString("name")
		lsn, _ := cmd.Flags().GetInt64("lsn")
		atTime, _ := cmd.Flags().GetString("time")
		note, _ := cmd.Flags().GetString("note")

		services, err := newCommandServices(cmd)
		if err != nil {
			return fmt.Errorf("failed to connect: %w", err)
		}

		project, err := services.Projects.GetProjectByName(projectName)
		if err != nil {
			return notFound(err, "project %q", projectName)
		}
		if branchName == "" {
			branchName = "main"
		}
		branch, err := services.Branches.GetBranch(project.ID, branchName)
		if err != nil {
			return notFound(err, "branch %q", branchName)
		}

		if err := services.SyncBranchAtRecordedLSN(cmd.Context(), branch.ID, lsn, cmd.Flags().Changed("lsn")); err != nil {
			return err
		}
		branch, err = services.Branches.GetBranchByID(branch.ID)
		if err != nil {
			return err
		}

		if atTime != "" {
			if cmd.Flags().Changed("lsn") {
				return fmt.Errorf("--lsn and --time are mutually exclusive")
			}
			t, err := time.Parse(time.RFC3339, atTime)
			if err != nil {
				return fmt.Errorf("invalid --time (want RFC3339, e.g. 2026-07-07T12:00:00Z): %w", err)
			}
			lsn, err = services.TimeTravel.FindLSNAtTime(branch, t)
			if err != nil {
				return fmt.Errorf("failed to resolve time to LSN: %w", err)
			}
		} else if !cmd.Flags().Changed("lsn") {
			lsn = branch.HeadLSN
		}

		p, err := services.Pins.Create(project.ID, branch.ID, name, lsn, note)
		if err != nil {
			return err
		}
		if jsonOutput(cmd) {
			return writeJSON(cmd, map[string]any{"pin": p})
		}
		fmt.Printf("Pinned %s/%s at LSN %d as %q\n", projectName, branchName, p.LSN, p.Name)
		fmt.Println("This state now survives GC and resets until the pin is deleted.")
		return nil
	},
}

var pinListCmd = &cobra.Command{
	Use:   "list",
	Short: "List a project's pins",
	RunE: func(cmd *cobra.Command, args []string) error {
		projectName, _ := cmd.Flags().GetString("project")

		services, err := newCommandServices(cmd)
		if err != nil {
			return fmt.Errorf("failed to connect: %w", err)
		}
		project, err := services.Projects.GetProjectByName(projectName)
		if err != nil {
			return notFound(err, "project %q", projectName)
		}
		pins, err := services.Pins.List(project.ID)
		if err != nil {
			return err
		}
		if jsonOutput(cmd) {
			return writeJSON(cmd, map[string]any{"pins": nonNilSlice(pins)})
		}
		if len(pins) == 0 {
			fmt.Println("No pins.")
			return nil
		}
		fmt.Printf("%-24s %-16s %-10s %-24s %s\n", "NAME", "BRANCH", "LSN", "CREATED", "NOTE")
		for _, p := range pins {
			fmt.Printf("%-24s %-16s %-10d %-24s %s\n",
				p.Name, p.BranchName, p.LSN, formatTableTime(p.CreatedAt), p.Note)
		}
		return nil
	},
}

var pinDeleteCmd = &cobra.Command{
	Use:   "delete",
	Short: "Delete a pin (its history becomes reclaimable)",
	RunE: func(cmd *cobra.Command, args []string) error {
		projectName, _ := cmd.Flags().GetString("project")
		name, _ := cmd.Flags().GetString("name")

		services, err := newCommandServices(cmd)
		if err != nil {
			return fmt.Errorf("failed to connect: %w", err)
		}
		project, err := services.Projects.GetProjectByName(projectName)
		if err != nil {
			return notFound(err, "project %q", projectName)
		}
		if err := services.Pins.Delete(project.ID, name); err != nil {
			return err
		}
		if jsonOutput(cmd) {
			return writeJSON(cmd, map[string]any{"deleted": true, "pin": name})
		}
		fmt.Printf("Deleted pin %q\n", name)
		return nil
	},
}

var pinBranchCmd = &cobra.Command{
	Use:   "branch",
	Short: "Create a durable branch from a pin",
	RunE: func(cmd *cobra.Command, args []string) error {
		projectName, _ := cmd.Flags().GetString("project")
		name, _ := cmd.Flags().GetString("name")
		as, _ := cmd.Flags().GetString("as")

		services, err := newCommandServices(cmd)
		if err != nil {
			return fmt.Errorf("failed to connect: %w", err)
		}
		projectID, branchID, lsn, err := resolvePin(services, projectName, name)
		if err != nil {
			return err
		}
		branch, err := services.Restore.CreateBranchFromPin(projectID, branchID, as, lsn)
		if err != nil {
			return err
		}
		if jsonOutput(cmd) {
			return writeJSON(cmd, map[string]any{"branch": branch})
		}
		fmt.Printf("Created branch %q from pin %q (LSN %d)\n", branch.Name, name, lsn)
		return nil
	},
}

var pinSandboxCmd = &cobra.Command{
	Use:   "sandbox",
	Short: "Fork a TTL sandbox from a pin (reproducible eval runs)",
	RunE: func(cmd *cobra.Command, args []string) error {
		projectName, _ := cmd.Flags().GetString("project")
		name, _ := cmd.Flags().GetString("name")
		as, _ := cmd.Flags().GetString("as")
		ttl, _ := cmd.Flags().GetDuration("ttl")
		if cmd.Flags().Changed("ttl") && ttl <= 0 {
			return fmt.Errorf("--ttl must be positive")
		}
		if ttl > walcli.MaxSandboxTTL {
			return fmt.Errorf("--ttl is too large: at most one year; to keep a sandbox for good, use keep")
		}

		services, err := newCommandServices(cmd)
		if err != nil {
			return fmt.Errorf("failed to connect: %w", err)
		}
		projectID, branchID, lsn, err := resolvePin(services, projectName, name)
		if err != nil {
			return err
		}
		if as == "" {
			suffix := make([]byte, 4)
			if _, err := rand.Read(suffix); err != nil {
				return fmt.Errorf("failed to generate sandbox name: %w", err)
			}
			// Pins made before names were checked may contain '/'.
			as = strings.ReplaceAll(name, "/", "-") + "-run-" + hex.EncodeToString(suffix)
		}
		branch, err := services.Restore.CreateBranchFromPin(projectID, branchID, as, lsn)
		if err != nil {
			return err
		}
		info, err := services.Sandbox.Adopt(context.Background(), branch.ID, ttl)
		if err != nil {
			return err
		}
		if jsonOutput(cmd) {
			return writeJSON(cmd, map[string]any{"branch_id": info.BranchID, "name": info.BranchName, "connection_string": services.BranchConnectionString(info.PhysicalDB), "expires_at": info.ExpiresAt, "fork_lsn": lsn, "capture_managed": false, "indexes": info.Indexes, "index_notes": nonNilSlice(info.IndexNotes)})
		}
		fmt.Printf("Sandbox %q forked from pin %q (LSN %d), %d secondary index(es)\n", info.BranchName, name, lsn, info.Indexes)
		printIndexNotes(cmd, info.IndexNotes)
		fmt.Printf("Connect: %s\n", services.BranchConnectionString(info.PhysicalDB))
		fmt.Printf("Expires: %s\n", formatTableTime(info.ExpiresAt))
		fmt.Printf("Run \"argon watch -p %s -b %s\" to capture writes as history.\n", projectName, info.BranchName)
		return nil
	},
}

func init() {
	pinCreateCmd.Flags().StringP("project", "p", "", "Project name (required)")
	pinCreateCmd.Flags().StringP("branch", "b", "main", "Branch to pin")
	pinCreateCmd.Flags().String("name", "", "Pin name, unique per project (required)")
	pinCreateCmd.Flags().Int64("lsn", 0, "LSN to pin (defaults to branch head if omitted)")
	pinCreateCmd.Flags().String("time", "", "Pin the state as of this RFC3339 time instead of an LSN")
	pinCreateCmd.Flags().String("note", "", "Free-form note")
	_ = pinCreateCmd.MarkFlagRequired("project")
	_ = pinCreateCmd.MarkFlagRequired("name")

	pinListCmd.Flags().StringP("project", "p", "", "Project name (required)")
	_ = pinListCmd.MarkFlagRequired("project")

	pinDeleteCmd.Flags().StringP("project", "p", "", "Project name (required)")
	pinDeleteCmd.Flags().String("name", "", "Pin name (required)")
	_ = pinDeleteCmd.MarkFlagRequired("project")
	_ = pinDeleteCmd.MarkFlagRequired("name")

	pinBranchCmd.Flags().StringP("project", "p", "", "Project name (required)")
	pinBranchCmd.Flags().String("name", "", "Pin name (required)")
	pinBranchCmd.Flags().String("as", "", "Name for the new branch (required)")
	_ = pinBranchCmd.MarkFlagRequired("project")
	_ = pinBranchCmd.MarkFlagRequired("name")
	_ = pinBranchCmd.MarkFlagRequired("as")

	pinSandboxCmd.Flags().StringP("project", "p", "", "Project name (required)")
	pinSandboxCmd.Flags().String("name", "", "Pin name (required)")
	pinSandboxCmd.Flags().String("as", "", "Sandbox branch name (default: <pin>-run-<random>)")
	pinSandboxCmd.Flags().Duration("ttl", time.Hour, "Sandbox time-to-live")
	_ = pinSandboxCmd.MarkFlagRequired("project")
	_ = pinSandboxCmd.MarkFlagRequired("name")

	pinCmd.AddCommand(pinCreateCmd, pinListCmd, pinDeleteCmd, pinBranchCmd, pinSandboxCmd)
	rootCmd.AddCommand(pinCmd)
}
