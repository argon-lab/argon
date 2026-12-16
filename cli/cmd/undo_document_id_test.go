package cmd

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestUndoDryRunTextShowsDocumentIDs(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB integration workflow")
	}
	db := "argon_cli_undo_" + primitive.NewObjectID().Hex()
	t.Setenv("ARGON_METADATA_DB", db)
	services, err := walcli.NewServicesAt(uri, db)
	if err != nil {
		t.Fatal(err)
	}
	meta := services.Client.Database(db)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = meta.Drop(ctx)
		_ = services.Client.Disconnect(ctx)
	})

	const project = "undo-ids"
	p, err := services.Projects.CreateProject(project)
	if err != nil {
		t.Fatal(err)
	}
	branch, err := services.Branches.GetBranch(p.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	writer, err := services.WriterFor(project, "main")
	if err != nil {
		t.Fatal(err)
	}
	oid := primitive.NewObjectID()
	for _, id := range []any{int32(7), oid, "plain"} {
		if _, err := writer.Put(t.Context(), "users", bson.M{"_id": id, "v": 1}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Put(t.Context(), "users", bson.M{"_id": id, "v": 2}); err != nil {
			t.Fatal(err)
		}
	}
	from := branch.HeadLSN + 1

	// Record a captured update without a pre-image, the way degraded capture
	// does. Undo cannot restore it, so it is reported as unrecoverable.
	ctx := t.Context()
	var counter struct {
		Next int64 `bson:"next"`
	}
	err = meta.Collection("wal_counters").FindOneAndUpdate(ctx, bson.M{"_id": branch.ProjectID},
		bson.M{"$inc": bson.M{"next": 1}}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&counter)
	if err != nil {
		t.Fatal(err)
	}
	lsn := counter.Next
	key, err := bson.Marshal(bson.D{{Key: "i", Value: int32(8)}})
	if err != nil {
		t.Fatal(err)
	}
	post, err := bson.Marshal(bson.M{"_id": int32(8), "v": 2})
	if err != nil {
		t.Fatal(err)
	}
	stored := make([]byte, 5+len(post)) // uncompressed image: type 0, length, data
	binary.LittleEndian.PutUint32(stored[1:5], uint32(len(post)))
	copy(stored[5:], post)
	_, err = meta.Collection("wal_log").InsertOne(ctx, bson.M{
		"lsn": lsn, "timestamp": time.Now().UTC(), "project_id": branch.ProjectID, "branch_id": branch.ID,
		"operation": "put", "collection": "users",
		"document_id": "~argon:bson:" + base64.RawURLEncoding.EncodeToString(key), "key_v": 1,
		"post": stored, "actor": "agent:run", "metadata": bson.M{"capture_operation": "update"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := meta.Collection("wal_branches").UpdateOne(ctx, bson.M{"_id": branch.ID}, bson.M{"$set": bson.M{"head_lsn": lsn}}); err != nil {
		t.Fatal(err)
	}

	args := []string{"undo", "-p", project, "-b", "main", "--from-lsn", strconv.FormatInt(from, 10), "--to-lsn", strconv.FormatInt(lsn, 10), "--dry-run"}
	out, stderr, err := invokeCLI(t, uri, args...)
	if err != nil {
		t.Fatalf("undo --dry-run: %v: %s", err, stderr)
	}
	for _, want := range []string{"users/7\n", "users/{\"$oid\":\"" + oid.Hex() + "\"}\n", "users/plain\n", "UNRECOVERABLE users/8:"} {
		if !strings.Contains(out, want) {
			t.Errorf("undo text missing %q in %q", want, out)
		}
	}
	if strings.Contains(out, "~argon:bson:") {
		t.Errorf("undo text includes internal keys: %q", out)
	}

	out, stderr, err = invokeCLI(t, uri, append(args, "--output", "json")...)
	if err != nil || !strings.Contains(out, "~argon:bson:") {
		t.Fatalf("undo JSON must keep its original document_id representation: %q (%v: %s)", out, err, stderr)
	}
	out, stderr, err = invokeCLI(t, uri, append(args, "-o", "json", "--extended-json")...)
	if err != nil {
		t.Fatalf("typed undo --dry-run: %v: %s", err, stderr)
	}
	var result struct {
		Plan struct {
			Compensations []json.RawMessage
		}
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatal(err)
	}
	foundOID := false
	for _, raw := range result.Plan.Compensations {
		var compensation bson.M
		if err := bson.UnmarshalExtJSON(raw, true, &compensation); err != nil {
			t.Fatal(err)
		}
		if id, ok := compensation["id"].(primitive.ObjectID); ok && id == oid {
			foundOID = true
			if compensation["restore"] != nil {
				t.Errorf("undoing an insertion should retain a null restore document: %s", raw)
			}
		}
	}
	if !foundOID {
		t.Fatalf("undo did not preserve the original ObjectID: %s", out)
	}

}
