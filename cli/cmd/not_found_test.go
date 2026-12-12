package cmd

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestNotFoundDoesNotShowTheDriverError(t *testing.T) {
	err := notFound(mongo.ErrNoDocuments, "merge plan %s", "000000000000000000000000")
	if want := "merge plan 000000000000000000000000 not found"; err.Error() != want {
		t.Errorf("got %q, want %q", err.Error(), want)
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		t.Error("errors.Is no longer matches mongo.ErrNoDocuments")
	}
}

// The two errors from issue #288, as a user sees them on stderr.
func TestCLINotFoundErrorsReadAsOneSentence(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB integration workflow")
	}
	t.Setenv("ARGON_METADATA_DB", "argon_cli_test_"+primitive.NewObjectID().Hex())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = client.Database(metadataDatabase()).Drop(context.Background())
		_ = client.Disconnect(context.Background())
	}()
	project := "nf" + primitive.NewObjectID().Hex()[16:]
	if _, stderr, err := invokeCLI(t, uri, "projects", "create", project); err != nil {
		t.Fatalf("projects create: %v %s", err, stderr)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"merge", "apply", "000000000000000000000000"}, "Error: merge plan 000000000000000000000000 not found\n"},
		{[]string{"checkout", "-p", project, "-b", "nosuch"}, "Error: branch \"nosuch\" not found\n"},
	} {
		_, stderr, err := invokeCLI(t, uri, tc.args...)
		if err == nil {
			t.Fatalf("%v succeeded", tc.args)
		}
		if !strings.Contains(stderr, tc.want) {
			t.Errorf("%v stderr = %q, want a line %q", tc.args, stderr, tc.want)
		}
		if strings.Contains(stderr, "no documents in result") {
			t.Errorf("%v shows the driver error: %q", tc.args, stderr)
		}
	}
}
