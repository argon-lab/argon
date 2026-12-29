package cmd

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

// A branch reads its parent only up to the fork point, so a parent whose
// capture is degraded stops only the commands that compare the two.
func TestBranchWorksWhileItsParentIsDegraded(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB integration workflow")
	}
	t.Setenv("ARGON_METADATA_DB", "argon_cli_parent_"+primitive.NewObjectID().Hex())
	ctx := t.Context()
	services, err := walcli.NewServicesAt(uri, metadataDatabase())
	if err != nil {
		t.Fatal(err)
	}
	var physical []string
	t.Cleanup(func() {
		for _, name := range append(physical, metadataDatabase()) {
			_ = services.Client.Database(name).Drop(context.Background())
		}
	})
	run := func(args ...string) string {
		t.Helper()
		stdout, stderr, err := invokeCLI(t, uri, append(args, "-p", "shop")...)
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, stderr)
		}
		return stdout
	}
	if _, stderr, err := invokeCLI(t, uri, "projects", "create", "shop"); err != nil {
		t.Fatalf("create project: %v %s", err, stderr)
	}
	var checkout struct {
		DB string `json:"physical_db"`
	}
	if err := json.Unmarshal([]byte(run("checkout", "-o", "json")), &checkout); err != nil {
		t.Fatal(err)
	}
	physical = append(physical, checkout.DB)
	main := services.Client.Database(checkout.DB)
	if _, err := main.Collection("users").InsertOne(ctx, bson.M{"_id": "u1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := main.Collection("tmp").InsertOne(ctx, bson.M{"_id": 1}); err != nil {
		t.Fatal(err)
	}
	run("branches", "create", "work")
	if err := main.Collection("tmp").Drop(ctx); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := invokeCLI(t, uri, "time-travel", "info", "-p", "shop"); err == nil || !strings.Contains(stderr, "is not captured") {
		t.Fatalf("the capture of main must be degraded: %v %s", err, stderr)
	}

	if out := run("time-travel", "query", "-b", "work", "-c", "users"); !strings.Contains(out, "u1") {
		t.Errorf("query of the child: %s", out)
	}
	run("time-travel", "info", "-b", "work")
	run("pin", "create", "-b", "work", "--name", "base")
	if err := json.Unmarshal([]byte(run("checkout", "-b", "work", "-o", "json")), &checkout); err != nil {
		t.Fatal(err)
	}
	physical = append(physical, checkout.DB)
	if _, err := services.Client.Database(checkout.DB).Collection("users").InsertOne(ctx, bson.M{"_id": "u2"}); err != nil {
		t.Fatal(err)
	}
	run("snapshot", "create", "-b", "work")
	run("branches", "create", "next", "--from", "work")
	for _, args := range [][]string{{"diff"}, {"merge", "preview"}} {
		_, stderr, err := invokeCLI(t, uri, append(args, "-p", "shop", "-b", "work")...)
		if err == nil || !strings.Contains(stderr, `parent branch "main": `) {
			t.Errorf("%v must name the degraded parent: %v %s", args, err, stderr)
		}
	}
}
