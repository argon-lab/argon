package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/spf13/cobra"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

var diffCmd = &cobra.Command{
	Use:   "diff",
	Short: "Show what merging a branch into its parent would change",
	Long: `Diff computes the three-way, document-level comparison between a
branch and its parent: the documents the merge would adopt, and the
documents both sides changed differently since the fork (conflicts).
Nothing is persisted; use "argon merge preview" to open a reviewable
merge plan.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		projectName, _ := cmd.Flags().GetString("project")
		branchName, _ := cmd.Flags().GetString("branch")
		if projectName == "" || branchName == "" {
			return fmt.Errorf("--project and --branch are required")
		}

		services, err := newCommandServices(cmd)
		if err != nil {
			return fmt.Errorf("failed to connect: %w", err)
		}
		branchID, err := resolveBranch(services, projectName, branchName)
		if err != nil {
			return err
		}

		if err := services.SyncBranch(cmd.Context(), branchID); err != nil {
			return err
		}
		plan, err := services.Merge.Compute(branchID)
		if err != nil {
			return fmt.Errorf("diff failed: %w", err)
		}
		if jsonOutput(cmd) {
			view := *plan
			view.Changes = nonNilSlice(view.Changes)
			view.Conflicts = nonNilSlice(view.Conflicts)
			return writeJSON(cmd, map[string]any{"plan": &view})
		}
		fmt.Printf("Merging %s → %s\n", plan.SourceBranch, plan.TargetBranch)
		for _, c := range plan.Changes {
			action := "put   "
			if c.Delete {
				action = "delete"
			}
			fmt.Printf("  %s %s/%s\n", action, c.Collection, c.DocumentID)
		}
		for _, c := range plan.Conflicts {
			fmt.Printf("  CONFLICT %s/%s (both sides changed since the fork)\n", c.Collection, c.DocumentID)
		}
		fmt.Printf("%d change(s), %d conflict(s)\n", len(plan.Changes), len(plan.Conflicts))
		return nil
	},
}

var mergeCmd = &cobra.Command{
	Use:   "merge",
	Short: "Merge a branch into its parent through a reviewable plan",
}

var mergePreviewCmd = &cobra.Command{
	Use:   "preview",
	Short: "Compute and persist a merge plan (a data pull request)",
	Long: `Compute and save a merge plan. JSON output uses canonical Extended JSON v2
for document IDs and images, preserving the saved BSON field order.
literal_dollar_paths identifies literal documents with $-prefixed keys.
sorted_images names images stored in sorted order when exact BSON was unavailable.
exact_bytes gives the BSON type and hex bytes at paths where JSON loses information.
For a followed target, inspect the lossless JSON images and use approval_digest
with --write-back --approve. Write-back requires verified before- and after-images
and the source connection string (--uri or ARGON_SOURCE_URI).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		projectName, _ := cmd.Flags().GetString("project")
		branchName, _ := cmd.Flags().GetString("branch")
		if projectName == "" || branchName == "" {
			return fmt.Errorf("--project and --branch are required")
		}

		services, err := newCommandServices(cmd)
		if err != nil {
			return fmt.Errorf("failed to connect: %w", err)
		}
		branchID, err := resolveBranch(services, projectName, branchName)
		if err != nil {
			return err
		}

		if err := services.SyncBranch(cmd.Context(), branchID); err != nil {
			return err
		}
		ctx := cmd.Context()
		plan, err := services.Merge.PreparePlan(ctx, branchID)
		if err != nil {
			return fmt.Errorf("preview failed: %w", err)
		}
		plan.ID = primitive.NewObjectID()
		var response bytes.Buffer
		if jsonOutput(cmd) {
			data, err := plan.CLIJSON(plan.FollowedDatabase != "")
			if err != nil {
				return err
			}
			if err := encodeJSON(&response, map[string]any{"plan": data}); err != nil {
				return err
			}
		} else {
			fmt.Fprintf(&response, "Merging %s → %s\n", plan.SourceBranch, plan.TargetBranch)
			for _, c := range plan.Changes {
				action := "put   "
				if c.Delete {
					action = "delete"
				}
				fmt.Fprintf(&response, "  %s %s/%s\n", action, c.Collection, c.DocumentID)
			}
			for _, c := range plan.Conflicts {
				fmt.Fprintf(&response, "  CONFLICT %s/%s (both sides changed since the fork)\n", c.Collection, c.DocumentID)
			}
			fmt.Fprintf(&response, "%d change(s), %d conflict(s)\n", len(plan.Changes), len(plan.Conflicts))
			paths, err := plan.LiteralDollarPathCount()
			if err != nil {
				return err
			}
			if paths > 0 {
				fmt.Fprintf(&response, "Warning: %d image path(s) contain literal documents with $-prefixed keys. See literal_dollar_paths in JSON output.\n", paths)
			}
			exact, err := plan.ExactBytePathCount()
			if err != nil {
				return err
			}
			printExactBytesWarning(&response, exact)
			fmt.Fprintf(&response, "\nPlan %s saved (pending).\n", plan.ID.Hex())
			apply := "argon merge apply " + plan.ID.Hex()
			if plan.FollowedDatabase != "" {
				fmt.Fprintln(&response, walcli.WriteBackReviewAdvice(projectName))
				fmt.Fprintln(&response, "Write-back requires the source URI in ARGON_SOURCE_URI or --uri.")
				fmt.Fprintf(&response, "Then run %s --write-back --approve <digest from that output>", apply)
				if len(plan.Conflicts) > 0 {
					fmt.Fprint(&response, " with --strategy theirs or --strategy ours")
				}
				fmt.Fprintln(&response, ".")
			} else if len(plan.Conflicts) > 0 {
				fmt.Fprintf(&response, "Apply with: %s --strategy theirs\n", apply)
				fmt.Fprintf(&response, "To keep the target's conflicted documents: %s --strategy ours\n", apply)
			} else {
				fmt.Fprintf(&response, "Apply with: %s\n", apply)
			}
		}
		if err := services.Merge.SavePlan(ctx, plan); err != nil {
			return fmt.Errorf("preview failed for plan %s: %w", plan.ID.Hex(), err)
		}
		// A closed stdout pipe must still let us report the saved ID on stderr.
		pipe := make(chan os.Signal, 1)
		signal.Notify(pipe, syscall.SIGPIPE)
		defer signal.Stop(pipe)
		_, writeErr := response.WriteTo(cmd.OutOrStdout())
		// Include the ID even when the last error is from closing capture.
		if err := errors.Join(writeErr, closeCommandServices()); err != nil {
			return fmt.Errorf("plan %s was saved: %w", plan.ID.Hex(), err)
		}
		return nil
	},
}

var mergeCheckCmd = &cobra.Command{
	Use:   "check <plan-id>",
	Short: "Check a saved plan against the followed source's unique indexes",
	Long: `Check the proposed final document keys before approving a write-back.
The report lists collisions with source documents or other plan documents,
and identifies unique indexes or key paths the check could not evaluate.
A collision gives a nonzero exit status. The check only reads the saved
plan and the source. Use the intended apply strategy for a plan with conflicts.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := primitive.ObjectIDFromHex(args[0])
		if err != nil {
			return fmt.Errorf("invalid plan ID %q", args[0])
		}
		strategy, _ := cmd.Flags().GetString("strategy")
		flagURI, _ := cmd.Flags().GetString("uri")
		report, err := walcli.CheckMergeUnique(cmd.Context(), id, strategy, walcli.SourceURI(flagURI))
		if err != nil {
			return err
		}
		if jsonOutput(cmd) {
			if err := writeJSON(cmd, report); err != nil {
				return err
			}
		} else {
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			if len(report.Collisions) > 0 {
				fmt.Fprintln(w, "COLLECTION\tINDEX\tKEY\tPLAN DOCUMENT ID\tCOLLIDING DOCUMENT ID")
			}
			for _, c := range report.Collisions {
				other := string(c.OtherID)
				if c.InPlan {
					other += " (in plan)"
				}
				fmt.Fprintf(w, "%q\t%q\t%s\t%s\t%s\n", c.Collection, c.Index, c.Key, c.PlanID, other)
			}
			fmt.Fprintf(w, "%d unique-index collision(s) found.\n", len(report.Collisions))
			if len(report.NotChecked) > 0 {
				fmt.Fprintln(w, "\nNot checked")
				fmt.Fprintln(w, "COLLECTION\tINDEX\tREASON")
				for _, skip := range report.NotChecked {
					fmt.Fprintf(w, "%q\t%q\t%s\n", skip.Collection, skip.Index, skip.Reason)
				}
			}
			if err := w.Flush(); err != nil {
				return err
			}
		}
		if len(report.Collisions) > 0 {
			return fmt.Errorf("plan %s has %d unique-index collision(s)", id.Hex(), len(report.Collisions))
		}
		return nil
	},
}

var mergeApplyCmd = &cobra.Command{
	Use:   "apply <plan-id>",
	Short: "Apply a pending merge plan",
	Long: `Apply a pending merge plan. Use --write-back to write to a followed
database. Read docs/OPERATIONS.md for known issues. Inspect every image with
"argon merge list -p <project> --output json", then supply that plan's
approval_digest with --approve. Even a plan with zero writes requires a digest
to complete in metadata. Every replacement and delete
checks the saved before-image byte for byte in the source transaction. Every insert
checks for an absent key. After all writes and before commit, Argon reads each
key again to verify the exact after-image or confirm deletion. A mismatch
rolls back the batch and leaves the plan pending.
Before claim, the raw BSON keys must match and each after-image must start
with _id. MongoDB replaces a top-level zero timestamp outside _id with the
current time on write. Change that field and preview again. Older plans,
missing or incorrect approval, unverified images and duplicate fields are
refused before the claim. For an older plan, preview again with this version.
Argon checks capture health in the claim transaction and waits for majority
acknowledgment. The writer has two minutes from before claim acquisition
through all source transaction and commit attempts. If a plan stays writing_back,
check the source database, let following catch up, then run "argon merge preview"
again to create a new plan.`,
	Args: func(cmd *cobra.Command, args []string) error {
		strategy, _ := cmd.Flags().GetString("strategy")
		if err := walcli.ValidateMergeStrategy(strategy); err != nil {
			return err
		}
		writeBack, _ := cmd.Flags().GetBool("write-back")
		if writeBack {
			approved, _ := cmd.Flags().GetString("approve")
			if err := walcli.ValidateApprovalDigest(approved); err != nil {
				return err
			}
		} else if cmd.Flags().Changed("approve") {
			return errors.New("--approve requires --write-back")
		}
		return cobra.ExactArgs(1)(cmd, args)
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		strategy, _ := cmd.Flags().GetString("strategy")
		writeBack, _ := cmd.Flags().GetBool("write-back")
		sourceURI, _ := cmd.Flags().GetString("uri")
		if sourceURI != "" && !writeBack {
			return fmt.Errorf("--uri names the source database for --write-back; it has no effect without it")
		}

		planID, err := primitive.ObjectIDFromHex(args[0])
		if err != nil {
			return fmt.Errorf("invalid plan ID %q", args[0])
		}

		services, err := newCommandServices(cmd)
		if err != nil {
			return fmt.Errorf("failed to connect: %w", err)
		}

		plan, err := services.Merge.GetPlan(cmd.Context(), planID)
		if err != nil {
			return err
		}
		if err := plan.RequirePending(); err != nil {
			return err
		}
		approved, _ := cmd.Flags().GetString("approve")
		if writeBack {
			if err := plan.CheckApproval(approved); err != nil {
				return err
			}
		}
		if err := services.SyncBranch(cmd.Context(), plan.SourceBranchID); err != nil {
			return err
		}
		if writeBack {
			// Only this flag, given on this invocation, reaches the source
			// database. The connection string is not taken from anything
			// stored, so a plan cannot be written back by accident.
			uri := walcli.SourceURI(sourceURI)
			if uri == "" {
				return fmt.Errorf("--write-back needs the source connection string: pass --uri or set %s", walcli.SourceURIEnv)
			}
			result, err := services.WriteBackMerge(cmd.Context(), planID, strategy, uri, approved)
			if err != nil {
				return fmt.Errorf("write-back failed: %w", err)
			}
			if jsonOutput(cmd) {
				return writeJSON(cmd, map[string]any{"plan_id": planID.Hex(), "applied": result.Applied, "conflicts_resolved": result.ConflictsResolved, "written_to_source": result.Applied > 0})
			}
			if result.Applied == 0 {
				fmt.Printf("Plan applied with zero source writes (%d conflicts resolved).\n", result.ConflictsResolved)
				return nil
			}
			fmt.Printf("Written to the source database: %d change(s) in one transaction", result.Applied)
			if result.ConflictsResolved > 0 {
				fmt.Printf(", %d conflict(s) resolved via --strategy %s", result.ConflictsResolved, strategy)
			}
			fmt.Println(".")
			fmt.Printf("%s shows them once following has read them from the source (argon source status).\n", plan.TargetBranch)
			return nil
		}
		result, err := services.Merge.Apply(context.Background(), planID, strategy)
		if err != nil {
			return fmt.Errorf("apply failed: %w", err)
		}
		if err := services.SyncBranch(cmd.Context(), plan.TargetBranchID); err != nil {
			return err
		}
		if jsonOutput(cmd) {
			return writeJSON(cmd, map[string]any{"plan_id": planID.Hex(), "applied": result.Applied, "conflicts_resolved": result.ConflictsResolved})
		}
		fmt.Printf("Merged: %d change(s) applied", result.Applied)
		if result.ConflictsResolved > 0 {
			fmt.Printf(", %d conflict(s) resolved via --strategy %s", result.ConflictsResolved, strategy)
		}
		fmt.Println(".")
		return nil
	},
}

var mergeListCmd = &cobra.Command{
	Use:   "list",
	Short: "List a project's merge plans",
	Long: `List a project's merge plans. In JSON output, document IDs and images
use canonical Extended JSON v2. New plans show stored BSON field order,
literal_dollar_paths identifies literal documents with $-prefixed keys, and
sorted_images names images stored in sorted order when exact BSON was unavailable.
exact_bytes gives original type and value bytes where JSON loses information.
Pending plans saved by this version for a followed target include approval_digest
in JSON output. Table output reports how many paths need exact_bytes for each plan.
An unreadable plan is listed with its ID and error.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		projectName, _ := cmd.Flags().GetString("project")
		if projectName == "" {
			return fmt.Errorf("--project is required")
		}

		services, err := newCommandServices(cmd)
		if err != nil {
			return fmt.Errorf("failed to connect: %w", err)
		}
		project, err := services.Projects.GetProjectByName(projectName)
		if err != nil {
			return fmt.Errorf("project %q not found: %w", projectName, err)
		}

		entries, err := services.Merge.ListPlanEntries(cmd.Context(), project.ID)
		if err != nil {
			return err
		}
		followed, err := services.FollowedMergeTargets(cmd.Context(), project.ID)
		if err != nil {
			return err
		}
		var advice string
		for _, entry := range entries {
			if entry.Plan != nil {
				if advice = entry.Plan.WritingBackAdvice(); advice != "" {
					break
				}
			}
		}
		if jsonOutput(cmd) {
			plans := make([]any, 0, len(entries))
			for _, entry := range entries {
				if entry.Err == nil {
					p := entry.Plan
					data, err := p.CLIJSON(followed[p.TargetBranchID] == p.FollowedDatabase)
					if err == nil {
						plans = append(plans, data)
						continue
					}
					entry.Err = err
				}
				plans = append(plans, map[string]string{"id": entry.ID, "error": entry.Err.Error()})
			}
			output := map[string]any{"plans": plans}
			if advice != "" {
				output["writing_back_advice"] = advice
			}
			return writeJSON(cmd, output)
		}
		if len(entries) == 0 {
			fmt.Println("No merge plans.")
			return nil
		}
		fmt.Printf("%-26s %-10s %-16s %8s %10s %s\n", "PLAN", "STATUS", "SOURCE→TARGET", "CHANGES", "CONFLICTS", "CREATED")
		for _, entry := range entries {
			if entry.Err != nil {
				fmt.Printf("%-26s error: %s\n", entry.ID, entry.Err)
				continue
			}
			p := entry.Plan
			count, err := p.ExactBytePathCount()
			if err != nil {
				fmt.Printf("%-26s error: %s\n", entry.ID, err)
				continue
			}
			fmt.Printf("%-26s %-10s %-16s %8d %10d %s\n",
				p.ID.Hex(), p.Status, p.SourceBranch+"→"+p.TargetBranch,
				len(p.Changes), len(p.Conflicts), p.CreatedAt.Format("2006-01-02 15:04:05"))
			printExactBytesWarning(cmd.OutOrStdout(), count)
			if followed[p.TargetBranchID] != "" {
				fmt.Fprintln(cmd.OutOrStdout(), walcli.WriteBackReviewAdvice(projectName))
			}
		}
		if advice != "" {
			fmt.Printf("\nFor a plan in writing_back: %s\n", advice)
		}
		return nil
	},
}

func printExactBytesWarning(out io.Writer, paths int) {
	if paths > 0 {
		fmt.Fprintf(out, "Warning: %d image path(s) need exact BSON bytes. Use --output json to inspect exact_bytes.\n", paths)
	}
}

func init() {
	for _, c := range []*cobra.Command{diffCmd, mergePreviewCmd} {
		c.Flags().StringP("project", "p", "", "Project name (required)")
		c.Flags().StringP("branch", "b", "", "Source branch to merge into its parent (required)")
	}
	mergeListCmd.Flags().StringP("project", "p", "", "Project name (required)")
	mergeCheckCmd.Flags().String("strategy", "", "Conflict resolution to check: theirs (take the branch) or ours (keep the target)")
	mergeCheckCmd.Flags().String("uri", "", "Source connection string (default $ARGON_SOURCE_URI)")
	mergeApplyCmd.Flags().String("strategy", "", "Conflict resolution: theirs (take the branch) or ours (keep the target)")
	mergeApplyCmd.Flags().Bool("write-back", false, "Write to the followed database and verify each stored image or deletion before commit (requires a source bound by replica-set ID)")
	mergeApplyCmd.Flags().String("approve", "", "With --write-back, supply the plan's approval_digest from lossless JSON output")
	mergeApplyCmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		// A bare --approve reaches the flag parser before Args can give the
		// instructions for obtaining a digest.
		if err.Error() == "flag needs an argument: --approve" {
			if writeBack, _ := cmd.Flags().GetBool("write-back"); writeBack {
				return walcli.ValidateApprovalDigest("")
			}
			return errors.New("--approve requires --write-back")
		}
		return err
	})
	mergeApplyCmd.Flags().String("uri", "", "With --write-back: source connection string (default $ARGON_SOURCE_URI); never stored")

	mergeCmd.AddCommand(mergePreviewCmd)
	mergeCmd.AddCommand(mergeCheckCmd)
	mergeCmd.AddCommand(mergeApplyCmd)
	mergeCmd.AddCommand(mergeListCmd)
	rootCmd.AddCommand(diffCmd)
	rootCmd.AddCommand(mergeCmd)
}
