package cmd

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestCLIProjectDeleteUnknownProjectBeforeConfirmation(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to test project deletion")
	}
	db := "argon_cli_project_delete_" + primitive.NewObjectID().Hex()
	t.Setenv("ARGON_METADATA_DB", db)
	_, stderr, err := invokeCLI(t, uri, "projects", "delete", "missing")
	if err == nil || strings.Contains(stderr, "--yes") || !strings.Contains(stderr, `cannot open project "missing"`) {
		t.Fatalf("unknown project should be reported before asking for --yes: %v %s", err, stderr)
	}
}

func TestCLIProjectDeleteRequiresConfirmation(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to test project deletion")
	}
	db := "argon_cli_project_delete_" + primitive.NewObjectID().Hex()
	t.Setenv("ARGON_METADATA_DB", db)
	if _, stderr, err := invokeCLI(t, uri, "projects", "create", "keep"); err != nil {
		t.Fatalf("create: %v %s", err, stderr)
	}
	_, stderr, err := invokeCLI(t, uri, "projects", "delete", "keep")
	if err == nil || !strings.Contains(stderr, `pass --yes to confirm deleting project "keep"`) {
		t.Fatalf("delete should refuse without --yes: %v %s", err, stderr)
	}
	if out, stderr, err := invokeCLI(t, uri, "projects", "list"); err != nil || !strings.Contains(out, "keep") {
		t.Fatalf("project should survive a refused delete: %v %s %s", err, out, stderr)
	}
}

func TestCLIProjectDeleteAndReuse(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to test project deletion")
	}
	db := "argon_cli_project_delete_" + primitive.NewObjectID().Hex()
	t.Setenv("ARGON_METADATA_DB", db)
	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = client.Database(db).Drop(ctx)
		_ = client.Disconnect(ctx)
	})
	run := func(args ...string) string {
		t.Helper()
		out, stderr, err := invokeCLI(t, uri, args...)
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, stderr)
		}
		return out
	}
	run("projects", "create", "disposable")
	out := run("projects", "delete", "disposable", "--yes", "--output", "json")
	var result map[string]string
	if err := json.Unmarshal([]byte(out), &result); err != nil || result["deleted"] != "disposable" {
		t.Fatalf("unexpected delete result: %s (%v)", out, err)
	}
	run("projects", "create", "disposable")
}
