package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/spf13/cobra"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestCLIImportStatusOutput(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB import checks")
	}
	metadata := "argon_cli_import_status_" + primitive.NewObjectID().Hex()
	t.Setenv("ARGON_METADATA_DB", metadata)
	t.Setenv("MONGODB_URI", uri)
	services, err := walcli.NewServicesAt(uri, metadata)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db := services.Client.Database(metadata)
	source := services.Client.Database(metadata + "_source")
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = source.Drop(cleanup)
		_ = db.Drop(cleanup)
		_ = services.Client.Disconnect(cleanup)
	})
	empty, err := services.Projects.CreateProject("empty")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Collection("items").InsertMany(ctx, []any{bson.M{"_id": "one"}, bson.M{"_id": "two"}}); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := invokeCLI(t, uri, "import", "database", "--uri", uri,
		"--database", source.Name(), "--project", "imported", "--source-quiesced", "--yes", "-o", "json")
	if err != nil {
		t.Fatalf("import: %v %s %s", err, stdout, stderr)
	}
	var imported ImportResult
	if err := json.Unmarshal([]byte(stdout), &imported); err != nil {
		t.Fatal(err)
	}
	// A killed import can leave documents in main while the project is hidden.
	staged, err := services.Projects.CreateProject("unfinished")
	if err != nil {
		t.Fatal(err)
	}
	writer, err := services.WriterFor(staged.Name, "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Put(ctx, "items", bson.M{"_id": "copied"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection("wal_projects").UpdateOne(ctx, bson.M{"_id": staged.ID}, bson.M{"$set": bson.M{"importing": true}}); err != nil {
		t.Fatal(err)
	}
	reservedID := primitive.NewObjectID().Hex()
	if _, err := db.Collection("wal_projects").InsertOne(ctx, bson.M{
		"_id": reservedID, "name": "reserved", "created_at": time.Now().UTC().Truncate(time.Millisecond),
		"use_wal": true, "importing": true,
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, projectID, branchID string
		importing                 bool
		entries                   int
	}{
		{"empty", empty.ID, empty.MainBranchID, false, 0},
		{"imported", imported.ProjectID, imported.BranchID, false, 2},
		{"unfinished", staged.ID, staged.MainBranchID, true, 1},
		{"reserved", reservedID, "", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, err := invokeCLI(t, uri, "import", "status", "-p", tc.name, "-o", "json")
			if err != nil {
				t.Fatalf("status: %v %s %s", err, stdout, stderr)
			}
			var report map[string]any
			if err := json.Unmarshal([]byte(stdout), &report); err != nil {
				t.Fatalf("stdout is not one JSON object: %q (%v)", stdout, err)
			}
			for key, want := range map[string]any{
				"project": tc.name, "project_id": tc.projectID, "branch_id": tc.branchID,
				"importing": tc.importing, "entry_count": float64(tc.entries),
			} {
				if got, ok := report[key]; !ok || got != want {
					t.Errorf("%s = %v (present: %v), want %v", key, got, ok, want)
				}
			}
			created, _ := report["created_at"].(string)
			if _, err := time.Parse(time.RFC3339Nano, created); err != nil {
				t.Errorf("invalid created_at: %q", created)
			}
			earliest, hasEarliest := report["earliest_lsn"].(float64)
			latest, hasLatest := report["latest_lsn"].(float64)
			if !hasEarliest || !hasLatest || earliest < 0 || latest < earliest || (tc.entries > 0 && earliest == 0) {
				t.Errorf("invalid WAL range: %v", report)
			}
			if tc.branchID == "" && (earliest != 0 || latest != 0) {
				t.Errorf("reservation without main must have a zero WAL range: %v", report)
			}

			var out bytes.Buffer
			command := &cobra.Command{Use: "status"}
			command.SetContext(ctx)
			command.Flags().String("project", tc.name, "")
			command.Flags().String("output", "table", "")
			command.SetOut(&out)
			err = importStatusCmd.RunE(command, nil)
			cleanupErr := closeCommandServices()
			if err != nil || cleanupErr != nil {
				t.Fatalf("table status: %v; cleanup: %v", err, cleanupErr)
			}
			if !strings.Contains(out.String(), "Project ID: "+tc.projectID) ||
				!strings.Contains(out.String(), "Importing: "+strconv.FormatBool(tc.importing)) {
				t.Errorf("table status missing from command output: %q", out.String())
			}
			if strings.Contains(out.String(), "argon import cleanup") != tc.importing {
				t.Errorf("unexpected cleanup advice: %q", out.String())
			}
			if tc.importing && !strings.Contains(out.String(), "Stop the original importer before") {
				t.Errorf("cleanup advice must require stopping the importer first: %q", out.String())
			}
			if !strings.HasPrefix(out.String(), "Import Status for Project '"+tc.name+"'\n") {
				t.Errorf("unexpected status heading: %q", out.String())
			}
		})
	}
	if _, err := services.Projects.GetProjectByName("unfinished"); err == nil {
		t.Fatal("status must not publish an unfinished import")
	}
	stdout, stderr, err = invokeCLI(t, uri, "import", "status", "-p", "missing", "-o", "json")
	if err == nil || stdout != "" || !strings.Contains(stderr, "project not found") {
		t.Fatalf("missing project: %v %q %q", err, stdout, stderr)
	}
}
