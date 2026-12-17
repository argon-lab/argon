package cmd

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strconv"
	"testing"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestCanonicalDocumentPaths(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB integration workflow")
	}
	db := "argon_cli_ejson_" + primitive.NewObjectID().Hex()
	t.Setenv("ARGON_METADATA_DB", db)
	services, err := walcli.NewServicesAt(uri, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = services.Client.Database(db).Drop(context.Background())
		_ = services.Client.Disconnect(context.Background())
	})
	const project = "ejson"
	p, err := services.Projects.CreateProject(project)
	if err != nil {
		t.Fatal(err)
	}
	main, err := services.Branches.GetBranch(p.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := services.Branches.CreateBranch(p.ID, "work", main.ID); err != nil {
		t.Fatal(err)
	}
	writer, err := services.WriterFor(project, "work")
	if err != nil {
		t.Fatal(err)
	}

	oid := primitive.NewObjectID()
	pointer := primitive.DBPointer{DB: `db"with\escapes`, Pointer: oid}
	const collection, id = "events.raw", `doc\.v1`
	doc := bson.M{
		"_id": id, "actual": oid, "ref": pointer,
		"nested": bson.A{bson.M{"$oid": oid.Hex()}},
		"long":   int64(9007199254740993),
	}
	_, err = writer.Put(t.Context(), collection, doc)
	if err != nil {
		t.Fatal(err)
	}
	lsn, err := writer.Put(t.Context(), collection, doc)
	if err != nil {
		t.Fatal(err)
	}

	type image struct {
		Document json.RawMessage
		Restore  json.RawMessage
		Before   json.RawMessage
		Paths    []string `json:"literal_dollar_paths"`
	}
	type result struct {
		Documents   map[string]json.RawMessage
		Collections map[string]map[string]json.RawMessage
		Paths       []string `json:"literal_dollar_paths"`
		Plan        struct {
			Changes       []image
			Compensations []image
		}
	}
	run := func(t *testing.T, args ...string) result {
		t.Helper()
		args = append(args, "-p", project, "-b", "work", "-o", "json", "--extended-json")
		out, stderr, err := invokeCLI(t, uri, args...)
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, stderr)
		}
		var got result
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("%v: %v in %q", args, err, out)
		}
		return got
	}
	check := func(t *testing.T, raw json.RawMessage, paths, want []string) {
		t.Helper()
		if !reflect.DeepEqual(paths, want) {
			t.Errorf("literal paths = %q, want %q", paths, want)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		// The same JSON bytes are a real ObjectID in actual and a literal
		// object under nested. The sidecar paths distinguish the two.
		var literal []map[string]string
		if err := json.Unmarshal(fields["nested"], &literal); err != nil {
			t.Fatal(err)
		}
		if len(literal) != 1 || literal[0]["$oid"] != oid.Hex() {
			t.Fatalf("literal object changed: %s", fields["nested"])
		}
		delete(fields, "nested")
		typed, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		var decoded bson.M
		if err := bson.UnmarshalExtJSON(typed, true, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded["ref"] != pointer || decoded["actual"] != oid || decoded["long"] != int64(9007199254740993) {
			t.Errorf("typed values changed: %#v", decoded)
		}
	}
	t.Run("diff", func(t *testing.T) {
		got := run(t, "diff")
		if len(got.Plan.Changes) != 1 {
			t.Fatalf("want one change, got %+v", got.Plan.Changes)
		}
		item := got.Plan.Changes[0]
		check(t, item.Document, item.Paths, []string{"document.nested.0"})
	})
	t.Run("time travel collection", func(t *testing.T) {
		got := run(t, "time-travel", "query", "-c", collection)
		check(t, got.Documents[id], got.Paths, []string{`documents.doc\\\.v1.nested.0`})
	})
	t.Run("time travel branch", func(t *testing.T) {
		got := run(t, "time-travel", "query")
		check(t, got.Collections[collection][id], got.Paths, []string{`collections.events\.raw.doc\\\.v1.nested.0`})
	})
	t.Run("undo", func(t *testing.T) {
		got := run(t, "undo", "--from-lsn", strconv.FormatInt(lsn, 10), "--dry-run")
		if len(got.Plan.Compensations) != 1 {
			t.Fatalf("want one compensation, got %+v", got.Plan.Compensations)
		}
		item := got.Plan.Compensations[0]
		want := []string{"before.nested.0", "restore.nested.0"}
		check(t, item.Restore, item.Paths, want)
		check(t, item.Before, item.Paths, want)
	})
}
