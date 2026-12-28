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

func TestTimeTravelQueryRefusesBadTimeFlags(t *testing.T) {
	for _, tc := range []struct {
		want string
		args []string
	}{
		{"invalid --time", []string{"--time", "yesterday"}},
		{"invalid --time", []string{"--time", ""}},
		{"mutually exclusive", []string{"--time", "2026-07-07T12:00:00Z", "--lsn", "0"}},
	} {
		args := append([]string{"time-travel", "query", "-p", "any"}, tc.args...)
		_, stderr, err := invokeCLI(t, "mongodb://127.0.0.1:1", args...)
		if err == nil || !strings.Contains(stderr, tc.want) {
			t.Fatalf("%v: want an error with %q, got %v %s", tc.args, tc.want, err, stderr)
		}
	}
}

func TestTimeTravelQueryAtTime(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB integration workflow")
	}
	db := "argon_cli_query_time_" + primitive.NewObjectID().Hex()
	t.Setenv("ARGON_METADATA_DB", db)
	services, err := walcli.NewServicesAt(uri, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = services.Client.Database(db).Drop(context.Background())
		_ = services.Client.Disconnect(context.Background())
	})
	if _, err := services.Projects.CreateProject("times"); err != nil {
		t.Fatal(err)
	}
	writer, err := services.WriterFor("times", "main")
	if err != nil {
		t.Fatal(err)
	}
	put := func(value int) int64 {
		t.Helper()
		lsn, err := writer.Put(t.Context(), "docs", bson.M{"_id": "a", "value": value})
		if err != nil {
			t.Fatal(err)
		}
		return lsn
	}

	before := time.Now().Add(-time.Hour)
	first := put(1)
	time.Sleep(20 * time.Millisecond)
	between := time.Now()
	time.Sleep(20 * time.Millisecond)
	put(2)

	query := func(at time.Time) (string, string, error) {
		return invokeCLI(t, uri, "time-travel", "query", "-p", "times", "-c", "docs", "-o", "json",
			"--time", at.Format(time.RFC3339Nano))
	}
	stdout, stderr, err := query(between)
	if err != nil {
		t.Fatalf("%v %s", err, stderr)
	}
	var got struct {
		LSN       int64
		Documents map[string]struct{ Value int }
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("%v: %s", err, stdout)
	}
	if got.LSN != first || len(got.Documents) != 1 {
		t.Fatalf("want the one document at LSN %d, got %s", first, stdout)
	}
	for _, document := range got.Documents {
		if document.Value != 1 {
			t.Fatalf("want the first write, got %s", stdout)
		}
	}

	if _, stderr, err := query(before); err == nil || !strings.Contains(stderr, "no entries found before") {
		t.Fatalf("time before the first entry: %v %s", err, stderr)
	}
	if _, stderr, err := query(time.Now().Add(time.Hour)); err == nil || !strings.Contains(stderr, "future timestamp") {
		t.Fatalf("time in the future: %v %s", err, stderr)
	}
}
