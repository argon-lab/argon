package wal_test

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/argon-lab/argon/v2/internal/importer"
	"github.com/argon-lab/argon/v2/internal/merge"
	projectwal "github.com/argon-lab/argon/v2/internal/project/wal"
	"github.com/argon-lab/argon/v2/internal/walwriter"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

// TestMergeDensity compares the two plan algorithms on the same histories.
// It is opt-in; timings vary with the machine, MongoDB and document workload.
func TestMergeDensity(t *testing.T) {
	spec := os.Getenv("ARGON_MERGE_DENSITY_DOCS")
	if spec == "" {
		t.Skip("set ARGON_MERGE_DENSITY_DOCS to a comma-separated list of document counts")
	}
	densitySpec := os.Getenv("ARGON_MERGE_DENSITY_PERCENT")
	if densitySpec == "" {
		densitySpec = "1,10,25,50,75,100"
	}
	for _, field := range strings.Split(spec, ",") {
		count, err := strconv.Atoi(strings.TrimSpace(field))
		require.NoError(t, err)
		require.Positive(t, count)
		t.Run(fmt.Sprintf("%d-docs", count), func(t *testing.T) {
			ctx := context.Background()
			db := setupTestDB(t)
			sourceName := fmt.Sprintf("argon_density_src_%d", time.Now().UnixNano())
			source := setupTestSourceDB(t, sourceName)
			payload := strings.Repeat("x", 128)
			document := func(i int, changed bool) bson.M {
				n := i
				if changed {
					n = -i - 1
				}
				return bson.M{"_id": fmt.Sprintf("doc-%09d", i), "n": int32(n), "payload": payload}
			}

			const batchSize = 1000
			for start := 0; start < count; start += batchSize {
				batch := make([]interface{}, 0, batchSize)
				for i := start; i < min(start+batchSize, count); i++ {
					batch = append(batch, document(i, false))
				}
				_, err := source.Collection("items").InsertMany(ctx, batch)
				require.NoError(t, err)
			}
			f := newSnapshotFixture(t, db)
			projects, err := projectwal.NewProjectService(db, f.wal, f.branches)
			require.NoError(t, err)
			imports := importer.NewImportService(f.wal, projects, f.branches)
			imported, err := imports.ImportDatabase(ctx, importer.ImportOptions{
				MongoURI: getTestMongoURI(), DatabaseName: sourceName, ProjectName: "merge-density", SourceQuiesced: true,
			})
			require.NoError(t, err)
			require.EqualValues(t, count, imported.ImportedDocs)
			main, err := f.branches.GetBranchByID(imported.BranchID)
			require.NoError(t, err)
			_, err = f.snapshots.CreateSnapshot(ctx, main.ID, main.HeadLSN)
			require.NoError(t, err)
			svc := merge.NewService(db, f.wal, f.branches, f.mat, db.Client())

			for _, str := range strings.Split(densitySpec, ",") {
				percent, err := strconv.Atoi(strings.TrimSpace(str))
				require.NoError(t, err)
				require.GreaterOrEqual(t, percent, 1)
				require.LessOrEqual(t, percent, 100)
				t.Run(fmt.Sprintf("changed-%d-pct", percent), func(t *testing.T) {
					changed := max(1, count*percent/100)
					feature, err := f.branches.CreateBranch(imported.ProjectID, fmt.Sprintf("changed-%d", percent), main.ID)
					require.NoError(t, err)
					writer := walwriter.New(f.wal, f.branches, f.mat, feature)
					for start := 0; start < changed; start += batchSize {
						batch := make([]bson.M, 0, batchSize)
						for i := start; i < min(start+batchSize, changed); i++ {
							batch = append(batch, document(i*count/changed, true))
						}
						_, err = writer.PutMany(ctx, "items", batch)
						require.NoError(t, err)
					}

					run := func(fn func(string) (*merge.Plan, error)) (*merge.Plan, time.Duration) {
						started := time.Now()
						plan, err := fn(feature.ID)
						elapsed := time.Since(started)
						require.NoError(t, err)
						return plan, elapsed
					}
					full, _ := run(svc.ComputeFull) // warm both paths
					candidate, _ := run(svc.ComputeChanged)
					require.Len(t, candidate.Changes, changed)
					requireSamePlan(t, full, candidate, "changed vs full")

					const samples = 5
					var fullElapsed, changedElapsed [samples]time.Duration
					for i := range samples {
						if i%2 == 0 {
							_, fullElapsed[i] = run(svc.ComputeFull)
							_, changedElapsed[i] = run(svc.ComputeChanged)
						} else {
							_, changedElapsed[i] = run(svc.ComputeChanged)
							_, fullElapsed[i] = run(svc.ComputeFull)
						}
					}
					t.Logf("density docs=%d changed=%d pct=%d full_p50_ms=%.3f changed_p50_ms=%.3f full_samples=%v changed_samples=%v", count, changed, percent, medianMillis(fullElapsed[:]), medianMillis(changedElapsed[:]), fullElapsed, changedElapsed)
				})
			}
		})
	}
}
