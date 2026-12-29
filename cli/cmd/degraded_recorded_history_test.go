package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// After a collection drop degrades capture, the history recorded before the
// drop is still complete. An LSN at or below the recorded head can be read,
// pinned and forked; a read without an LSN still expects the latest writes
// and is refused, and the refusal names the recorded head (#334).
func TestCLIDegradedBranchKeepsRecordedHistory(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the degraded-history checks")
	}
	metadataDB := "argon_cli_test_" + primitive.NewObjectID().Hex()
	t.Setenv("ARGON_METADATA_DB", metadataDB)
	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	var physicalDBs []string
	t.Cleanup(func() {
		for _, name := range physicalDBs {
			_ = client.Database(name).Drop(ctx)
		}
		_ = client.Database(metadataDB).Drop(ctx)
		_ = client.Disconnect(ctx)
	})

	run := func(args ...string) string {
		t.Helper()
		stdout, stderr, err := invokeCLI(t, uri, args...)
		if err != nil {
			t.Fatalf("argon %s: %v\n%s%s", strings.Join(args, " "), err, stdout, stderr)
		}
		return stdout
	}
	const project = "h334"
	run("projects", "create", project)
	run("checkout", "-p", project)
	for _, collection := range []string{"users", "tmp"} {
		run("collections", "prepare", collection, "-p", project)
	}
	conn := run("connect", "-p", project)
	physical := ""
	for _, field := range strings.Fields(conn) {
		if i := strings.Index(field, "argon_br_"); i >= 0 {
			physical = strings.SplitN(field[i:], "?", 2)[0]
		}
	}
	if physical == "" {
		t.Fatalf("no physical database in connect output: %q", conn)
	}
	physicalDBs = append(physicalDBs, physical)

	watchCtx, stopWatch := context.WithTimeout(ctx, 60*time.Second)
	defer stopWatch()
	watch := exec.CommandContext(watchCtx, os.Args[0], "-test.run=^TestCLIHelperProcess$", "--", "watch", "-p", project)
	watch.Env = append(os.Environ(), "ARGON_CLI_TEST_HELPER=1", "MONGODB_URI="+uri, "ARGON_METADATA_DB="+metadataDB)
	if err := watch.Start(); err != nil {
		t.Fatal(err)
	}
	watchDone := make(chan struct{})
	go func() { _ = watch.Wait(); close(watchDone) }()

	db := client.Database(physical)
	// Give the watcher time to open its change stream before writing.
	time.Sleep(time.Second)
	for i := 0; i < 5; i++ {
		if _, err := db.Collection("users").InsertOne(ctx, bson.M{"_id": i}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Collection("tmp").InsertOne(ctx, bson.M{"_id": 1}); err != nil {
		t.Fatal(err)
	}
	// Give capture time to record the inserts before the drop.
	time.Sleep(2 * time.Second)
	if err := db.Collection("tmp").Drop(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-watchDone:
	case <-time.After(30 * time.Second):
		t.Fatal("watch did not stop after the drop")
	}

	branches := run("branches", "list", "-p", project, "-o", "json")
	var listed struct {
		Branches []struct {
			Name    string `json:"name"`
			HeadLSN int64  `json:"head_lsn"`
		} `json:"branches"`
	}
	if err := json.Unmarshal([]byte(branches), &listed); err != nil {
		t.Fatal(err)
	}
	head := listed.Branches[0].HeadLSN
	if head != 8 {
		t.Fatalf("recorded head = %d, want 8 (the tmp insert before the drop)", head)
	}

	ids := func(out string) []int {
		var got []int
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if !strings.HasPrefix(line, "{") {
				continue
			}
			var doc struct {
				ID int `json:"_id"`
			}
			if err := json.Unmarshal([]byte(line), &doc); err == nil {
				got = append(got, doc.ID)
			}
		}
		return got
	}
	out := run("time-travel", "query", "-p", project, "-c", "users", "--lsn", "5")
	if got := ids(out); fmt.Sprint(got) != "[0 1 2]" {
		t.Fatalf("query at LSN 5 returned %v, want [0 1 2]\n%s", got, out)
	}
	out = run("time-travel", "query", "-p", project, "-c", "users", "--lsn", "8")
	if got := ids(out); fmt.Sprint(got) != "[0 1 2 3 4]" {
		t.Fatalf("query at the recorded head returned %v, want [0 1 2 3 4]\n%s", got, out)
	}
	run("pin", "create", "-p", project, "--name", "before", "--lsn", "5")
	run("restore", "branch", "-p", project, "--lsn", "5", "--as", "recovered")
	out = run("time-travel", "query", "-p", project, "-b", "recovered", "-c", "users", "--lsn", "5")
	if got := ids(out); fmt.Sprint(got) != "[0 1 2]" {
		t.Fatalf("forked branch at LSN 5 returned %v, want [0 1 2]\n%s", got, out)
	}

	hint := "LSNs up to the recorded head 8 can still be read and forked"
	for _, args := range [][]string{
		{"time-travel", "query", "-p", project, "-c", "users"},
		{"time-travel", "query", "-p", project, "-c", "users", "--lsn", "9"},
		{"pin", "create", "-p", project, "--name", "latest"},
		{"restore", "branch", "-p", project, "--time", "2026-01-01T00:00:00Z", "--as", "by-time"},
	} {
		stdout, stderr, err := invokeCLI(t, uri, args...)
		if err == nil {
			t.Fatalf("argon %s succeeded on a degraded branch:\n%s", strings.Join(args, " "), stdout)
		}
		if !strings.Contains(stderr, "branch history is incomplete") || !strings.Contains(stderr, hint) {
			t.Fatalf("argon %s: want the capture error with %q, got %q", strings.Join(args, " "), hint, stderr)
		}
	}
	// Preview and reset still need a successful drain.
	if _, stderr, err := invokeCLI(t, uri, "restore", "preview", "-p", project, "--lsn", "5"); err == nil || !strings.Contains(stderr, "branch history is incomplete") {
		t.Fatalf("restore preview: err=%v stderr=%q", err, stderr)
	}
}
