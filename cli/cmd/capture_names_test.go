package cmd

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestStatusNamesTheBranchOfEachCapture(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run deployment checks")
	}
	t.Setenv("ARGON_METADATA_DB", "argon_cli_names_"+primitive.NewObjectID().Hex())
	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	metadata := client.Database(metadataDatabase())
	t.Cleanup(func() {
		_ = metadata.Drop(ctx)
		_ = client.Disconnect(ctx)
	})

	insert := func(collection string, documents ...any) {
		t.Helper()
		if _, err := metadata.Collection(collection).InsertMany(ctx, documents); err != nil {
			t.Fatal(err)
		}
	}
	insert("wal_projects", bson.M{"_id": "p1", "name": "shop"}, bson.M{"_id": "p2", "name": "blog"})
	insert("wal_branches",
		bson.M{"_id": "b1", "project_id": "p1", "name": "main", "is_deleted": false},
		bson.M{"_id": "b2", "project_id": "p2", "name": "draft", "is_deleted": false},
		bson.M{"_id": "b3", "project_id": "gone", "name": "main", "is_deleted": false},
		bson.M{"_id": "b4", "project_id": "p1", "name": "old", "is_deleted": true})
	for _, id := range []string{"b1", "b2", "b3", "b4"} {
		insert("wal_ingest_state", bson.M{"_id": id, "capture_status": bson.M{"branch_id": id, "state": "stopped"}})
	}

	stdout, stderr, err := invokeCLI(t, uri, "status")
	if err != nil {
		t.Fatalf("status: %v (%s)", err, stderr)
	}
	for _, want := range []string{"Capture: shop/main stopped\n", "Capture: blog/draft stopped\n", "Capture: b3 stopped\n"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("status is missing %q:\n%s", want, stdout)
		}
	}
	if strings.Count(stdout, "Capture: ") != 3 {
		t.Errorf("status must leave out the deleted branch:\n%s", stdout)
	}

	stdout, stderr, err = invokeCLI(t, uri, "status", "-o", "json")
	if err != nil {
		t.Fatalf("status -o json: %v (%s)", err, stderr)
	}
	var report deploymentReport
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatal(err)
	}
	want := map[any][2]any{"b1": {"shop", "main"}, "b2": {"blog", "draft"}, "b3": {nil, nil}}
	if len(report.Capture) != len(want) {
		t.Fatalf("got %d captures, want %d: %s", len(report.Capture), len(want), stdout)
	}
	for _, capture := range report.Capture {
		if got := [2]any{capture["project"], capture["branch"]}; got != want[capture["branch_id"]] {
			t.Errorf("capture %v is named %v, want %v", capture["branch_id"], got, want[capture["branch_id"]])
		}
	}
}
