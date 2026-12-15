package cmd

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestDiffTextShowsDocumentIDs(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB integration workflow")
	}
	db := "argon_cli_diff_" + primitive.NewObjectID().Hex()
	t.Setenv("ARGON_METADATA_DB", db)
	services, err := walcli.NewServicesAt(uri, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = services.Client.Database(db).Drop(ctx)
		_ = services.Client.Disconnect(ctx)
	})

	const project = "diff-ids"
	p, err := services.Projects.CreateProject(project)
	if err != nil {
		t.Fatal(err)
	}
	main, err := services.Branches.GetBranch(p.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := services.Branches.CreateBranch(p.ID, "changes", main.ID); err != nil {
		t.Fatal(err)
	}
	writer, err := services.WriterFor(project, "changes")
	if err != nil {
		t.Fatal(err)
	}
	oid := primitive.NewObjectID()
	for _, id := range []any{int32(7), oid, "plain"} {
		if _, err := writer.Put(t.Context(), "users", bson.M{"_id": id, "v": 1}); err != nil {
			t.Fatal(err)
		}
	}

	for _, command := range [][]string{{"diff"}, {"merge", "preview"}} {
		args := append(append([]string(nil), command...), "-p", project, "-b", "changes")
		out, stderr, err := invokeCLI(t, uri, args...)
		if err != nil {
			t.Fatalf("%v: %v: %s", command, err, stderr)
		}
		for _, want := range []string{"users/7\n", "users/{\"$oid\":\"" + oid.Hex() + "\"}\n", "users/plain\n"} {
			if !strings.Contains(out, want) {
				t.Errorf("%v: text missing %q in %q", command, want, out)
			}
		}
		if strings.Contains(out, "~argon:bson:") {
			t.Errorf("%v: text includes internal keys: %q", command, out)
		}
	}
	out, stderr, err := invokeCLI(t, uri, "diff", "-p", project, "-b", "changes", "--output", "json")
	if err != nil || !strings.Contains(out, "~argon:bson:") {
		t.Fatalf("diff JSON must keep its original document_id representation: %q (%v: %s)", out, err, stderr)
	}
}
