package cmd

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/spf13/cobra"
	"go.mongodb.org/mongo-driver/bson"
)

var timeTravelCmd = &cobra.Command{
	Use:   "time-travel",
	Short: "Query historical database states",
	Long:  `Travel back in time to query your MongoDB database at any previous point.`,
}

var timeTravelInfoCmd = &cobra.Command{
	Use:   "info",
	Short: "Show time travel information for a branch",
	RunE: func(cmd *cobra.Command, args []string) error {
		projectName, _ := cmd.Flags().GetString("project")
		branchName, _ := cmd.Flags().GetString("branch")

		if projectName == "" || branchName == "" {
			return fmt.Errorf("--project and --branch are required")
		}

		services, err := newCommandServices(cmd)
		if err != nil {
			return err
		}

		projectID, err := resolveProjectID(services, projectName)
		if err != nil {
			return err
		}
		branch, err := services.Branches.GetBranch(projectID, branchName)
		if err != nil {
			return notFound(err, "branch %q", branchName)
		}

		if err := services.SyncBranch(cmd.Context(), branch.ID); err != nil {
			return err
		}
		branch, err = services.Branches.GetBranchByID(branch.ID)
		if err != nil {
			return err
		}
		info, err := services.TimeTravel.GetTimeTravelInfo(branch)
		if err != nil {
			return fmt.Errorf("failed to get time travel info: %w", err)
		}

		if jsonOutput(cmd) {
			return writeJSON(cmd, map[string]any{"branch_id": branch.ID, "earliest_lsn": info.EarliestLSN, "latest_lsn": info.LatestLSN, "entry_count": info.EntryCount, "earliest_time": info.EarliestTime, "latest_time": info.LatestTime})
		}
		fmt.Printf("🕰️  Time Travel Info for '%s/%s':\n\n", projectName, branchName)
		fmt.Printf("   LSN Range: %d → %d\n", info.EarliestLSN, info.LatestLSN)
		fmt.Printf("   Total History: %d operations\n", info.EntryCount)

		if !info.EarliestTime.IsZero() {
			fmt.Printf("   Time Range: %s → %s\n",
				formatTableTime(info.EarliestTime), formatTableTime(info.LatestTime))
		}

		fmt.Println()
		fmt.Println("💡 Query any point in history:")
		fmt.Printf("   argon time-travel query --project %s --branch %s --lsn %d\n",
			projectName, branchName, info.LatestLSN)

		return nil
	},
}

var timeTravelQueryCmd = &cobra.Command{
	Use:   "query",
	Short: "Query database state at a specific point in time",
	RunE: func(cmd *cobra.Command, args []string) error {
		canonical, err := wantsExtendedJSON(cmd)
		if err != nil {
			return err
		}
		projectName, _ := cmd.Flags().GetString("project")
		branchName, _ := cmd.Flags().GetString("branch")
		lsn, _ := cmd.Flags().GetInt64("lsn")
		atTime, _ := cmd.Flags().GetString("time")
		limit, _ := cmd.Flags().GetInt("limit")
		skip, _ := cmd.Flags().GetInt("skip")
		collection, _ := cmd.Flags().GetString("collection")

		if projectName == "" || branchName == "" {
			return fmt.Errorf("--project and --branch are required")
		}
		byTime := cmd.Flags().Changed("time")
		if byTime && cmd.Flags().Changed("lsn") {
			return fmt.Errorf("--lsn and --time are mutually exclusive")
		}
		var at time.Time
		if byTime {
			if at, err = time.Parse(time.RFC3339, atTime); err != nil {
				return fmt.Errorf("invalid --time (want RFC3339, e.g. 2026-07-07T12:00:00Z): %w", err)
			}
		}
		if collection == "" && (cmd.Flags().Changed("limit") || cmd.Flags().Changed("skip")) {
			return fmt.Errorf("--limit and --skip require --collection")
		}

		services, err := newCommandServices(cmd)
		if err != nil {
			return err
		}
		if err := services.TimeTravel.CheckPage(int64(skip), int64(limit)); err != nil {
			return err
		}

		projectID, err := resolveProjectID(services, projectName)
		if err != nil {
			return err
		}
		branch, err := services.Branches.GetBranch(projectID, branchName)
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
		if byTime {
			lsn, err = services.TimeTravel.FindLSNAtTime(branch, at)
			if err != nil {
				return fmt.Errorf("failed to resolve time to LSN: %w", err)
			}
		} else if !cmd.Flags().Changed("lsn") {
			lsn = branch.HeadLSN
		}
		if collection != "" {
			state, err := services.TimeTravel.MaterializeAtLSN(branch, collection, lsn)
			if err != nil {
				return err
			}
			// Match the REST endpoint's storage-key order.
			total := len(state)
			skip = min(skip, total)
			ids := slices.Sorted(maps.Keys(state))
			page := ids[skip : skip+min(limit, total-skip)]

			if jsonOutput(cmd) {
				documents := make(map[string]bson.M, len(page))
				for _, id := range page {
					documents[id] = state[id]
				}
				response := map[string]any{"lsn": lsn, "collection": collection, "total": total}
				if !canonical {
					response["documents"] = plainDocuments(documents)
				} else {
					var paths []string
					encoded, err := encodeTimeTravelDocuments(documents, &paths, "documents")
					if err != nil {
						return err
					}
					response["documents"] = encoded
					if len(paths) > 0 {
						response["literal_dollar_paths"] = paths
					}
				}
				return writeJSON(cmd, response)
			}
			// Keep stdout usable as a stream of JSON documents.
			if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "LSN %d: showing %d of %d documents\n", lsn, len(page), total); err != nil {
				return err
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			for _, id := range page {
				if err := enc.Encode(walcli.PlainDocument(state[id])); err != nil {
					return err
				}
			}
		} else {
			// Through the time-travel service, like the single-collection
			// path, so both reject an LSN the branch's history never reached.
			state, err := services.TimeTravel.GetBranchStateAtLSN(branch, lsn)
			if err != nil {
				return err
			}
			if jsonOutput(cmd) {
				response := map[string]any{"lsn": lsn}
				if !canonical {
					collections := make(map[string]map[string]bson.M, len(state))
					for name, documents := range state {
						collections[name] = plainDocuments(documents)
					}
					response["collections"] = collections
				} else {
					collections := make(map[string]map[string]json.RawMessage, len(state))
					var paths []string
					for _, name := range slices.Sorted(maps.Keys(state)) {
						encoded, err := encodeTimeTravelDocuments(state[name], &paths, "collections", name)
						if err != nil {
							return fmt.Errorf("collection %q: %w", name, err)
						}
						collections[name] = encoded
					}
					response["collections"] = collections
					if len(paths) > 0 {
						response["literal_dollar_paths"] = paths
					}
				}
				return writeJSON(cmd, response)
			}
			if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "LSN %d\n", lsn); err != nil {
				return err
			}
			for name, documents := range state {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s: %d documents\n", name, len(documents)); err != nil {
					return err
				}
			}
		}

		return nil
	},
}

func plainDocuments(documents map[string]bson.M) map[string]bson.M {
	out := make(map[string]bson.M, len(documents))
	for id, doc := range documents {
		out[id] = walcli.PlainDocument(doc)
	}
	return out
}

func encodeTimeTravelDocuments(documents map[string]bson.M, paths *[]string, path ...string) (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage, len(documents))
	for _, id := range slices.Sorted(maps.Keys(documents)) {
		encoded, markers, err := walcli.CanonicalDocumentJSON(documents[id], append(path, id)...)
		if err != nil {
			return nil, fmt.Errorf("document %q: %w", id, err)
		}
		out[id] = encoded
		*paths = append(*paths, markers...)
	}
	return out, nil
}

func init() {
	// Add flags
	timeTravelInfoCmd.Flags().StringP("project", "p", "", "Project name (required)")
	timeTravelInfoCmd.Flags().StringP("branch", "b", "main", "Branch name")
	_ = timeTravelInfoCmd.MarkFlagRequired("project")

	timeTravelQueryCmd.Flags().StringP("project", "p", "", "Project name (required)")
	timeTravelQueryCmd.Flags().StringP("branch", "b", "main", "Branch name")
	timeTravelQueryCmd.Flags().Int64("lsn", 0, "LSN to query (defaults to branch head if omitted)")
	timeTravelQueryCmd.Flags().String("time", "", "Query the state as of this RFC3339 time instead of an LSN")
	timeTravelQueryCmd.Flags().Int("limit", 50, "Maximum documents to return with --collection (1 to 500)")
	timeTravelQueryCmd.Flags().Int("skip", 0, "Documents to skip with --collection")
	timeTravelQueryCmd.Flags().StringP("collection", "c", "", "Collection name")
	_ = timeTravelQueryCmd.MarkFlagRequired("project")

	// Add subcommands
	timeTravelCmd.AddCommand(timeTravelInfoCmd)
	timeTravelCmd.AddCommand(timeTravelQueryCmd)

	// Add to root command
	rootCmd.AddCommand(timeTravelCmd)
}
