package cmd

import (
	"context"
	"encoding/json"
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
		if _, err := writer.Put(t.Context(), "users", bson.M{"_id": id, "v": int64(9007199254740993)}); err != nil {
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
	for _, command := range [][]string{{"diff"}, {"time-travel", "query", "-c", "users"}} {
		t.Run(command[0], func(t *testing.T) {
			args := append(append([]string(nil), command...), "-p", project, "-b", "changes", "-o", "json", "--extended-json")
			out, stderr, err := invokeCLI(t, uri, args...)
			if err != nil {
				t.Fatalf("%v: %v: %s", command, err, stderr)
			}
			var result struct {
				Plan struct {
					Changes []struct{ Document json.RawMessage }
				}
				Documents map[string]json.RawMessage
			}
			if err := json.Unmarshal([]byte(out), &result); err != nil {
				t.Fatal(err)
			}
			docs := make([]json.RawMessage, 0, 3)
			for _, change := range result.Plan.Changes {
				docs = append(docs, change.Document)
			}
			for _, doc := range result.Documents {
				docs = append(docs, doc)
			}
			if len(docs) != 3 {
				t.Fatalf("got %d documents, want 3: %s", len(docs), out)
			}
			for _, doc := range docs {
				var decoded bson.M
				if err := bson.UnmarshalExtJSON(doc, true, &decoded); err != nil {
					t.Fatal(err)
				}
				if got := decoded["v"]; got != int64(9007199254740993) {
					t.Errorf("v = %v (%T), want original int64", got, got)
				}
			}
		})
	}

}
