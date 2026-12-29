package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestCLIHelperProcess(t *testing.T) {
	if os.Getenv("ARGON_CLI_TEST_HELPER") != "1" {
		return
	}
	// Set the zone in the CLI process, even on systems that ignore TZ.
	if os.Getenv("ARGON_CLI_TEST_NON_UTC") == "1" {
		time.Local = time.FixedZone("UTC-5", -5*60*60)
	}
	for i, arg := range os.Args {
		if arg == "--" {
			rootCmd.SetArgs(os.Args[i+1:])
			break
		}
	}
	if err := Execute(); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func invokeCLI(t *testing.T, uri string, args ...string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestCLIHelperProcess$", "--"}, args...)...)
	command.Env = append(os.Environ(), "ARGON_CLI_TEST_HELPER=1", "MONGODB_URI="+uri)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	return stdout.String(), stderr.String(), err
}

func TestCLIDocumentedCommandsAndUnsupportedFlags(t *testing.T) {
	stdout, stderr, err := invokeCLI(t, "mongodb://127.0.0.1:1", "--version")
	if err != nil || !strings.Contains(stdout, rootCmd.Version) {
		t.Fatalf("version mismatch: %q %v %s", stdout, err, stderr)
	}
	for _, args := range [][]string{
		{"collections", "prepare", "--help"}, {"doctor", "--help"}, {"watch", "--help"}, {"console", "--help"},
		{"projects", "list", "--help"}, {"branches", "create", "--help"},
		{"sandbox", "create", "--help"}, {"pin", "sandbox", "--help"},
		{"merge", "preview", "--help"}, {"undo", "--help"}, {"time-travel", "query", "--help"},
	} {
		_, stderr, err := invokeCLI(t, "mongodb://127.0.0.1:1", args...)
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, stderr)
		}
	}
	for _, args := range [][]string{{"projects", "list", "--output", "yaml"}, {"projects", "list", "--api-key", "unused"}, {"watch", "--output", "json"}, {"time-travel", "info", "--time", "1h ago"}} {
		_, _, err := invokeCLI(t, "mongodb://127.0.0.1:1", args...)
		if err == nil {
			t.Fatalf("unsupported command accepted: %v", args)
		}
	}
}

func TestCLIStatusConnectionFailureIsJSONAndNonzero(t *testing.T) {
	stdout, _, err := invokeCLI(t, "mongodb://127.0.0.1:1/?serverSelectionTimeoutMS=100", "status", "--output", "json")
	if err == nil {
		t.Fatal("unreachable MongoDB must fail")
	}
	var report deploymentReport
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("invalid JSON %q: %v", stdout, err)
	}
	if report.Healthy {
		t.Fatal("unreachable MongoDB reported healthy")
	}
}

func TestCLIImportRequiresStoppedSourceBeforeConnecting(t *testing.T) {
	_, stderr, err := invokeCLI(t, "mongodb://127.0.0.1:1", "import", "database",
		"--uri", "mongodb://127.0.0.1:1", "--database", "source", "--project", "target", "--yes")
	if err == nil || !strings.Contains(stderr, "--source-quiesced") {
		t.Fatalf("import must reject a missing source acknowledgment before connecting: %v %s", err, stderr)
	}
	_, stderr, err = invokeCLI(t, "mongodb://127.0.0.1:1", "import", "cleanup", "--project", "target")
	if err == nil || !strings.Contains(stderr, "stop the original importer") {
		t.Fatalf("cleanup must require stopped-importer confirmation: %v %s", err, stderr)
	}
}

func TestSandboxCredentialCLI(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_AUTH_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_AUTH_MONGODB_URI to test sandbox credentials")
	}
	metadata := "argon_cli_credential_" + primitive.NewObjectID().Hex()
	t.Setenv("ARGON_METADATA_DB", metadata)
	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = client.Database(metadata).Drop(ctx)
		_ = client.Disconnect(ctx)
	})
	if _, stderr, err := invokeCLI(t, uri, "projects", "create", "scoped"); err != nil {
		t.Fatalf("create project: %v %s", err, stderr)
	}
	stdout, stderr, err := invokeCLI(t, uri, "sandbox", "create", "-p", "scoped", "--name", "box", "--credential", "--output", "json")
	if err != nil {
		t.Fatalf("create sandbox: %v %s", err, stderr)
	}
	t.Cleanup(func() {
		if _, stderr, err := invokeCLI(t, uri, "sandbox", "discard", "-p", "scoped", "-b", "box"); err != nil {
			t.Errorf("discard: %v %s", err, stderr)
		}
	})
	var created struct {
		URI string `json:"connection_string"`
		DB  string `json:"physical_db"`
	}
	if err := json.Unmarshal([]byte(stdout), &created); err != nil {
		t.Fatal("invalid sandbox JSON")
	}
	u, err := url.Parse(created.URI)
	if err != nil || created.DB == "" || u.Query().Get("authSource") != created.DB {
		t.Fatal("sandbox URI does not authenticate against its physical database")
	}
	password, ok := u.User.Password()
	if !ok || password == "" || strings.Contains(stderr, password) || strings.Count(stdout, password) != 1 {
		t.Fatal("sandbox password must appear exactly once in the response and never on stderr")
	}
	for _, command := range []string{"connect", "checkout"} {
		output, failure, err := invokeCLI(t, uri, command, "-p", "scoped", "-b", "box")
		if err == nil || output != "" || !strings.Contains(failure, "returned at creation") {
			t.Fatalf("%s did not refuse to reissue the URI", command)
		}
	}
	stdout, stderr, err = invokeCLI(t, uri, "sandbox", "keep", "-p", "scoped", "-b", "box")
	if err != nil || !strings.Contains(stdout, "credential stays valid until the branch is discarded") {
		t.Fatalf("keep did not explain credential lifetime: %v %s", err, stderr)
	}
}

func TestSandboxSweepCLI(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB integration workflow")
	}
	t.Setenv("ARGON_METADATA_DB", "argon_cli_sweep_"+primitive.NewObjectID().Hex())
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

	call := func(args ...string) map[string]any {
		t.Helper()
		stdout, stderr, err := invokeCLI(t, uri, append(args, "-o", "json")...)
		if err != nil {
			t.Fatalf("%v failed: %v %s", args, err, stderr)
		}
		var result map[string]any
		if err := json.Unmarshal([]byte(stdout), &result); err != nil {
			t.Fatalf("%v output is not one JSON value: %v", args, err)
		}
		return result
	}
	const project = "sweep"
	call("projects", "create", project)
	empty := call("sandbox", "sweep", "-p", project)
	if !reflect.DeepEqual(empty["reaped"], []any{}) || !reflect.DeepEqual(empty["skipped"], []any{}) {
		t.Errorf("empty sweep must return two empty arrays: %v", empty)
	}

	box := call("sandbox", "create", "-p", project, "--name", "sb1")
	physical := client.Database(box["physical_db"].(string))
	t.Cleanup(func() { _ = physical.Drop(ctx) })
	call("branches", "create", "child", "-p", project, "--from", "sb1")
	// Expire the parent only after its child exists, without racing a short TTL.
	updated, err := metadata.Collection("wal_branches").UpdateOne(ctx,
		bson.M{"_id": box["branch_id"]}, bson.M{"$set": bson.M{"expires_at": time.Unix(1, 0)}})
	if err != nil || updated.MatchedCount != 1 {
		t.Fatalf("expire sb1: %v %v", updated, err)
	}

	blocked := call("sandbox", "sweep", "-p", project)
	const reason = "expired: database and credential released, branch kept because it has child branches: child"
	wantSkipped := []any{map[string]any{"branch": "sb1", "reason": reason, "children": []any{"child"}}}
	if !reflect.DeepEqual(blocked["reaped"], []any{}) || !reflect.DeepEqual(blocked["skipped"], wantSkipped) {
		t.Errorf("expected no reaped branches and skipped %v, got %v", wantSkipped, blocked)
	}
	stdout, stderr, err := invokeCLI(t, uri, "sandbox", "sweep", "-p", project)
	if err != nil || stdout != "Skipped sb1 ("+reason+")\n" {
		t.Fatalf("unexpected sweep table output: %q (%v %s)", stdout, err, stderr)
	}
}

func TestCLIPinnedWorkflowJSON(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB integration workflow")
	}
	t.Setenv("ARGON_METADATA_DB", "argon_cli_test_"+primitive.NewObjectID().Hex())
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Disconnect(context.Background()) }()
	assertCaptureStopped := func() {
		t.Helper()
		count, err := client.Database(metadataDatabase()).Collection("wal_ingest_state").CountDocuments(ctx,
			bson.M{"capture_status.state": bson.M{"$exists": true, "$nin": bson.A{"stopped", "degraded"}}})
		if err != nil || count != 0 {
			t.Fatalf("command exited with active capture: count=%d error=%v", count, err)
		}
	}
	call := func(args ...string) map[string]any {
		t.Helper()
		stdout, stderr, err := invokeCLI(t, uri, append(args, "--output", "json")...)
		if err != nil {
			for i, arg := range args {
				if arg == "-p" && i+1 < len(args) {
					var project bson.M
					_ = client.Database(metadataDatabase()).Collection("wal_projects").FindOne(ctx, bson.M{"name": args[i+1]}).Decode(&project)
					var status bson.M
					_ = client.Database(metadataDatabase()).Collection("wal_ingest_state").FindOne(ctx, bson.M{"_id": project["main_branch_id"]}).Decode(&status)
					t.Logf("main capture after failure: %v", status["capture_status"])
				}
			}
			t.Fatalf("%v failed: %v %s %s", args, err, stdout, stderr)
		}
		var result map[string]any
		if err := json.Unmarshal([]byte(stdout), &result); err != nil {
			t.Fatalf("%v output is not one JSON value: %q (%v)", args, stdout, err)
		}
		assertCaptureStopped()
		return result
	}
	call("doctor")
	project := "cli-test-" + primitive.NewObjectID().Hex()
	created := call("projects", "create", project)["project"].(map[string]any)
	if created["id"] == "" {
		t.Fatal("project ID missing")
	}
	var databases []string
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, name := range databases {
			_ = client.Database(name).Drop(cleanup)
		}
		_ = client.Database(metadataDatabase()).Drop(cleanup)
	}()
	call("projects", "list")
	t.Run("project list shows the creation time in UTC", func(t *testing.T) {
		createdAt, err := time.Parse(time.RFC3339Nano, created["created_at"].(string))
		if err != nil {
			t.Fatal(err)
		}
		out, stderr, err := invokeCLI(t, uri, "projects", "list")
		if err != nil {
			t.Fatalf("projects list: %v %s", err, stderr)
		}
		if want := "Created: " + createdAt.UTC().Format(time.RFC3339) + "\n"; !strings.Contains(out, want) {
			t.Errorf("projects list missing %q in %q", want, out)
		}
	})
	t.Run("sandbox create and list show the same UTC expiry", func(t *testing.T) {
		t.Setenv("ARGON_CLI_TEST_NON_UTC", "1")
		out, stderr, err := invokeCLI(t, uri, "sandbox", "create", "-p", project, "--name", "clock", "--ttl", "1h")
		if err != nil {
			t.Fatalf("sandbox create: %v %s", err, stderr)
		}
		t.Cleanup(func() {
			if _, stderr, err := invokeCLI(t, uri, "sandbox", "discard", "-p", project, "-b", "clock"); err != nil {
				t.Errorf("sandbox discard: %v %s", err, stderr)
			}
		})
		_, rest, _ := strings.Cut(out, "Expires: ")
		expiry, _, _ := strings.Cut(rest, "\n")
		if _, err := time.Parse(time.RFC3339, expiry); err != nil || !strings.HasSuffix(expiry, "Z") {
			t.Fatalf("sandbox create expiry = %q, want a UTC RFC 3339 timestamp", expiry)
		}
		list, stderr, err := invokeCLI(t, uri, "sandbox", "list", "-p", project)
		if err != nil || !strings.Contains(list, expiry) {
			t.Fatalf("sandbox list: want expiry %q, got %q: %v %s", expiry, list, err, stderr)
		}
	})
	t.Run("time lookup errors show UTC timestamps", func(t *testing.T) {
		_, stderr, err := invokeCLI(t, uri, "pin", "create", "-p", project, "--name", "old",
			"--time", "2000-01-01T00:00:00+02:00")
		if err == nil || !strings.Contains(stderr, "no entries found before timestamp 1999-12-31T22:00:00Z") {
			t.Errorf("pin create: %v %s", err, stderr)
		}
		_, stderr, err = invokeCLI(t, uri, "restore", "preview", "-p", project, "-b", "main",
			"--time", "2099-12-15T10:16:25-05:00")
		if err == nil || !strings.Contains(stderr, "cannot find LSN for future timestamp 2099-12-15T15:16:25Z") {
			t.Errorf("restore preview: %v %s", err, stderr)
		}
	})
	checkout := call("checkout", "-p", project)
	dbName := checkout["physical_db"].(string)
	databases = append(databases, dbName)
	if checkout["capture_managed"] != false {
		t.Fatal("one-shot checkout must not claim a managed watcher")
	}
	call("collections", "prepare", "accounts", "-p", project)
	for _, id := range []any{"customer", 2, 1} {
		if _, err := client.Database(dbName).Collection("accounts").InsertOne(ctx, bson.M{"_id": id, "discount": 0}); err != nil {
			t.Fatal(err)
		}
	}
	call("collections", "prepare", "pagination", "-p", project)
	docs := make([]any, 51)
	for i := range docs {
		docs[i] = bson.M{"_id": i}
	}
	if _, err := client.Database(dbName).Collection("pagination").InsertMany(ctx, docs); err != nil {
		t.Fatal(err)
	}
	// Pin syncs even when no separate watch process was started.
	pin := call("pin", "create", "-p", project, "--name", "baseline")["pin"].(map[string]any)
	if pin["lsn"].(float64) <= 0 {
		t.Fatal("pin did not capture seeded data")
	}
	t.Run("pin create takes LSN 0 literally", func(t *testing.T) {
		zero := call("pin", "create", "-p", project, "--name", "start", "--lsn", "0")["pin"].(map[string]any)
		if zero["lsn"] != float64(0) {
			t.Errorf("--lsn 0 pinned LSN %v", zero["lsn"])
		}
		call("branches", "create", "zero-fork", "-p", project)
		_, stderr, err := invokeCLI(t, uri, "pin", "create", "-p", project, "-b", "zero-fork", "--name", "fork-start", "--lsn", "0")
		if err == nil || !strings.Contains(stderr, "outside branch range") {
			t.Errorf("--lsn 0 on a fork: %v %s", err, stderr)
		}
		_, stderr, err = invokeCLI(t, uri, "pin", "create", "-p", project, "--name", "both", "--lsn", "0", "--time", "2026-01-01T00:00:00Z")
		if err == nil || !strings.Contains(stderr, "mutually exclusive") {
			t.Errorf("--lsn 0 with --time: %v %s", err, stderr)
		}
	})
	t.Run("collection query prints one document per line in key order", func(t *testing.T) {
		out, stderr, err := invokeCLI(t, uri, "time-travel", "query", "-p", project, "--lsn", fmtLSN(pin["lsn"].(float64)), "-c", "accounts")
		if err != nil {
			t.Fatalf("time-travel query: %v %s", err, stderr)
		}
		want := `{"_id":"customer","discount":0}
{"_id":1,"discount":0}
{"_id":2,"discount":0}
`
		if out != want {
			t.Fatalf("got %q, want %q", out, want)
		}
	})
	t.Run("time travel defaults to head and pages without changing the total", func(t *testing.T) {
		var page struct {
			LSN       int64                      `json:"lsn"`
			Total     int                        `json:"total"`
			Documents map[string]json.RawMessage `json:"documents"`
		}
		out, stderr, err := invokeCLI(t, uri, "time-travel", "query", "-p", project,
			"-c", "accounts", "--limit", "1", "--skip", "1", "-o", "json")
		if err != nil {
			t.Fatalf("time-travel query: %v %s", err, stderr)
		}
		if err := json.Unmarshal([]byte(out), &page); err != nil {
			t.Fatalf("invalid JSON query output %q: %v", out, err)
		}
		head := int64(pin["lsn"].(float64))
		if page.LSN != head || page.Total != 3 || len(page.Documents) != 1 {
			t.Fatalf("query LSN=%d, total=%d, page=%v; want head %d and 1 of 3 documents",
				page.LSN, page.Total, page.Documents, head)
		}
		for _, doc := range page.Documents {
			var account struct {
				ID int `json:"_id"`
			}
			if err := json.Unmarshal(doc, &account); err != nil || account.ID != 1 {
				t.Fatalf("wrong second account: %s (%v)", doc, err)
			}
		}

		out, stderr, err = invokeCLI(t, uri, "time-travel", "query", "-p", project,
			"-c", "accounts", "--limit", "1", "--skip", "1")
		if err != nil || out != "{\"_id\":1,\"discount\":0}\n" ||
			!strings.Contains(stderr, fmt.Sprintf("LSN %d: showing 1 of 3 documents", head)) {
			t.Fatalf("paged JSON lines: stdout=%q stderr=%q err=%v", out, stderr, err)
		}
	})
	t.Run("collection query defaults to 50 documents", func(t *testing.T) {
		out, stderr, err := invokeCLI(t, uri, "time-travel", "query", "-p", project, "-c", "pagination")
		if err != nil {
			t.Fatalf("time-travel query: %v %s", err, stderr)
		}
		lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
		if len(lines) != 50 || !strings.Contains(stderr, "showing 50 of 51 documents") {
			t.Fatalf("default page: got %d lines and stderr %q, want 50 lines and showing 50 of 51 documents", len(lines), stderr)
		}
	})
	t.Run("time travel refuses a page out of range", func(t *testing.T) {
		for _, tc := range []struct{ flag, value, want string }{
			{"--limit", "0", "limit must be between 1 and 500"},
			{"--limit", "-1", "limit must be between 1 and 500"},
			{"--limit", "501", "limit must be between 1 and 500"},
			{"--skip", "-1", "skip must be at least 0"},
		} {
			_, stderr, err := invokeCLI(t, uri, "time-travel", "query", "-p", project, "-c", "pagination", tc.flag, tc.value)
			if err == nil || !strings.Contains(stderr, tc.want) {
				t.Errorf("%s %s: want %q, got %v %s", tc.flag, tc.value, tc.want, err, stderr)
			}
			_, stderr, err = invokeCLI(t, uri, "time-travel", "query", "-p", project, tc.flag, "1")
			if err == nil || !strings.Contains(stderr, "require --collection") {
				t.Errorf("%s without --collection: %v %s", tc.flag, err, stderr)
			}
		}
		for limit, want := range map[string]string{"1": "showing 1 of 51", "500": "showing 51 of 51"} {
			_, stderr, err := invokeCLI(t, uri, "time-travel", "query", "-p", project, "-c", "pagination", "--limit", limit)
			if err != nil || !strings.Contains(stderr, want) {
				t.Errorf("--limit %s: want %q, got %v %s", limit, want, err, stderr)
			}
		}
	})
	t.Run("time travel summary defaults to head", func(t *testing.T) {
		state := call("time-travel", "query", "-p", project)
		if state["lsn"] != pin["lsn"] {
			t.Fatalf("summary LSN = %v, want branch head %v", state["lsn"], pin["lsn"])
		}
		zero := call("time-travel", "query", "-p", project, "--lsn", "0")
		if zero["lsn"] != float64(0) {
			t.Fatalf("explicit zero LSN became %v", zero["lsn"])
		}
	})
	t.Run("time travel rejects negative LSNs", func(t *testing.T) {
		for _, extra := range [][]string{{"-c", "accounts"}, nil} {
			args := append([]string{"time-travel", "query", "-p", project, "--lsn", "-1"}, extra...)
			if _, stderr, err := invokeCLI(t, uri, args...); err == nil || !strings.Contains(stderr, "invalid LSN: -1") {
				t.Fatalf("%v must be rejected: %v %s", args, err, stderr)
			}
		}
	})

	// Duplicate pin creation fails after synchronization has started capture.
	// Error returns must also join its checkpoint worker before process exit.
	if _, _, err := invokeCLI(t, uri, "pin", "create", "-p", project, "--name", "baseline", "--output", "json"); err == nil {
		t.Fatal("duplicate pin must fail")
	}
	assertCaptureStopped()
	call("pin", "list", "-p", project)
	sandbox := call("pin", "sandbox", "-p", project, "--name", "baseline", "--as", "candidate")
	for _, key := range []string{"indexes", "index_notes"} {
		if _, ok := sandbox[key]; !ok {
			t.Fatalf("pin sandbox JSON has no %q: %v", key, sandbox)
		}
	}
	uriValue := sandbox["connection_string"].(string)
	physical := strings.Split(strings.Split(uriValue, "://")[1], "/")[1]
	physical = strings.Split(physical, "?")[0]
	databases = append(databases, physical)
	if _, err := client.Database(physical).Collection("accounts").UpdateOne(ctx, bson.M{"_id": "customer"}, bson.M{"$set": bson.M{"discount": 10}}); err != nil {
		t.Fatal(err)
	}
	call("sandbox", "list", "-p", project)
	call("branches", "list", "-p", project)
	plan := call("merge", "preview", "-p", project, "-b", "candidate")["plan"].(map[string]any)
	if len(plan["changes"].([]any)) != 1 {
		t.Fatal("merge preview did not synchronize native write")
	}
	call("merge", "apply", plan["id"].(string))
	var account bson.M
	if err := client.Database(dbName).Collection("accounts").FindOne(ctx, bson.M{"_id": "customer"}).Decode(&account); err != nil {
		t.Fatal(err)
	}
	if account["discount"] != int32(10) {
		t.Fatalf("unexpected merged state: %v", account)
	}
	call("merge", "list", "-p", project)
	call("undo", "-p", project, "-b", "candidate", "--from-lsn", fmtLSN(pin["lsn"].(float64)+1), "--dry-run")
	call("sandbox", "discard", "-p", project, "-b", "candidate")
	call("pin", "delete", "-p", project, "--name", "baseline")
	restore := func(verb string, args ...string) (string, string, error) {
		t.Helper()
		out, stderr, err := invokeCLI(t, uri, append([]string{"restore", verb, "-p", project}, args...)...)
		assertCaptureStopped()
		return out, stderr, err
	}
	mustRestore := func(want, verb string, args ...string) {
		t.Helper()
		out, stderr, err := restore(verb, args...)
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("restore %s %v: want %q, got %q: %v %s", verb, args, want, out, err, stderr)
		}
	}
	if _, stderr, err := restore("reset", "--lsn", "0"); err == nil || !strings.Contains(stderr, "before resetting a live branch") {
		t.Fatalf("zero is a valid target but cannot reset a live branch: %v %s", err, stderr)
	}
	call("release", "-p", project)
	mustRestore("Target:  LSN 0\n", "preview", "--lsn", "0")
	positiveLSN := fmtLSN(pin["lsn"].(float64))
	mustRestore("Target:  LSN "+positiveLSN+"\n", "preview", "--lsn", positiveLSN)
	at := time.Now().UTC().Format(time.RFC3339Nano)
	mustRestore("Target:  LSN ", "preview", "--time", at)
	before := call("branches", "list", "-p", project)
	if _, stderr, err := restore("reset", "--lsn", "0", "--time", at, "--backup", "invalid-mixed-backup"); err == nil || !strings.Contains(stderr, "exactly one of --lsn or --time is required") {
		t.Fatalf("restore must reject mixed zero LSN and time: %v %s", err, stderr)
	}
	if after := call("branches", "list", "-p", project); !reflect.DeepEqual(before, after) {
		t.Fatalf("invalid restore changed branch metadata: before=%v after=%v", before, after)
	}
	mustRestore("Created branch \"initial\" at LSN 0", "branch", "--lsn", "0", "--as", "initial")
	mustRestore("Reset main to LSN 0", "reset", "--lsn", "0")
	for _, branch := range []string{"main", "initial"} {
		state := call("time-travel", "query", "-p", project, "-b", branch, "--lsn", "0", "-c", "accounts")
		if len(state["documents"].(map[string]any)) != 0 {
			t.Fatalf("branch %s should have no documents at its initial state", branch)
		}
	}
}

func fmtLSN(value float64) string { data, _ := json.Marshal(value); return string(data) }

// The proxy forwards to MongoDB without authenticating clients, so it must
// not listen beyond loopback unless that was asked for explicitly.
func TestProxyListensOnLoopbackUnlessRemoteAccessIsExplicit(t *testing.T) {
	if got := proxyCmd.Flags().Lookup("listen").DefValue; !isLoopbackListen(got) {
		t.Fatalf("default --listen %q is not loopback", got)
	}
	for _, addr := range []string{"127.0.0.1:27018", "localhost:27018", "[::1]:27018", "127.8.9.10:1"} {
		if !isLoopbackListen(addr) {
			t.Errorf("%s should count as loopback", addr)
		}
		if err := validateProxyListen(addr, false); err != nil {
			t.Errorf("%s: %v", addr, err)
		}
	}
	for _, addr := range []string{":27018", "0.0.0.0:27018", "[::]:27018", "192.168.1.20:27018", "db.internal:27018"} {
		if isLoopbackListen(addr) {
			t.Errorf("%s must not count as loopback", addr)
		}
		err := validateProxyListen(addr, false)
		if err == nil || !strings.Contains(err.Error(), "--allow-remote") {
			t.Errorf("%s: expected a refusal naming --allow-remote, got %v", addr, err)
		}
		if err := validateProxyListen(addr, true); err != nil {
			t.Errorf("%s with --allow-remote: %v", addr, err)
		}
	}
	if err := validateProxyListen("no-port", true); err == nil {
		t.Error("an address without a port must be rejected")
	}

	// The refusal happens before any connection is attempted.
	_, stderr, err := invokeCLI(t, "mongodb://127.0.0.1:1/?serverSelectionTimeoutMS=100", "proxy", "--listen", ":27018")
	if err == nil || !strings.Contains(stderr, "--allow-remote") {
		t.Fatalf("expected the CLI to refuse a public listener: %v %s", err, stderr)
	}
}

// The documented incident flow, end to end through the CLI: reset with
// --backup, then reset again because the first target was not far enough
// back. The backup and an earlier pin must keep reading everything; a reset
// into the discarded stretch is refused without side effects; forking that
// stretch recovers it.
func TestCLIRepeatedResetsKeepBackupAndPin(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB integration workflow")
	}
	t.Setenv("ARGON_METADATA_DB", "argon_cli_reset_test_"+primitive.NewObjectID().Hex())
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Disconnect(context.Background()) }()

	run := func(args ...string) (string, string, error) {
		t.Helper()
		return invokeCLI(t, uri, args...)
	}
	call := func(args ...string) map[string]any {
		t.Helper()
		stdout, stderr, err := run(append(args, "--output", "json")...)
		if err != nil {
			t.Fatalf("%v failed: %v %s %s", args, err, stdout, stderr)
		}
		var result map[string]any
		if err := json.Unmarshal([]byte(stdout), &result); err != nil {
			t.Fatalf("%v output is not one JSON value: %q (%v)", args, stdout, err)
		}
		return result
	}
	project := "cli-reset-" + primitive.NewObjectID().Hex()
	call("projects", "create", project)
	checkout := call("checkout", "-p", project)
	physical := checkout["physical_db"].(string)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = client.Database(physical).Drop(cleanup)
		_ = client.Database(metadataDatabase()).Drop(cleanup)
	}()
	call("collections", "prepare", "orders", "-p", project)

	// Three batches of orders; a pin after each records where it ended.
	orders := client.Database(physical).Collection("orders")
	batch := func(prefix, pin string) string {
		t.Helper()
		for i := 0; i < 3; i++ {
			if _, err := orders.InsertOne(ctx, bson.M{"_id": fmt.Sprintf("%s%d", prefix, i)}); err != nil {
				t.Fatal(err)
			}
		}
		return fmtLSN(call("pin", "create", "-p", project, "--name", pin)["pin"].(map[string]any)["lsn"].(float64))
	}
	afterK := batch("k", "after-k")
	afterM := batch("m", "after-m")
	afterX := batch("x", "everything")
	call("release", "-p", project)

	count := func(branch, lsn string) int {
		t.Helper()
		state := call("time-travel", "query", "-p", project, "-b", branch, "--lsn", lsn, "-c", "orders")
		return len(state["documents"].(map[string]any))
	}
	reset := func(args ...string) (string, string, error) {
		t.Helper()
		return run(append([]string{"restore", "reset", "-p", project}, args...)...)
	}

	if out, stderr, err := reset("--lsn", afterM, "--backup", "pre-incident"); err != nil || !strings.Contains(out, "Reset main to LSN "+afterM) {
		t.Fatalf("first reset: %v %s %s", err, out, stderr)
	}
	if got := count("pre-incident", afterX); got != 9 {
		t.Fatalf("backup after the first reset: %d documents, want 9", got)
	}
	if out, stderr, err := reset("--lsn", afterK); err != nil || !strings.Contains(out, "Reset main to LSN "+afterK) {
		t.Fatalf("second reset: %v %s %s", err, out, stderr)
	}
	if got := count("pre-incident", afterX); got != 9 {
		t.Fatalf("backup after the second reset: %d documents, want 9", got)
	}
	call("pin", "branch", "-p", project, "--name", "everything", "--as", "from-pin")
	if got := count("from-pin", afterX); got != 9 {
		t.Fatalf("branch from the earlier pin: %d documents, want 9", got)
	}
	if got := count("main", afterK); got != 3 {
		t.Fatalf("main after both resets: %d documents, want 3", got)
	}

	// afterM is now inside discarded history: not a reset target, and the
	// refusal must not leave a backup branch behind.
	before := call("branches", "list", "-p", project)
	if _, stderr, err := reset("--lsn", afterM, "--backup", "should-not-exist"); err == nil || !strings.Contains(stderr, "earlier reset discarded") {
		t.Fatalf("reset into discarded history must be refused: %v %s", err, stderr)
	}
	if _, stderr, err := run("restore", "preview", "-p", project, "--lsn", afterM); err == nil || !strings.Contains(stderr, "earlier reset discarded") {
		t.Fatalf("preview must fail the way the reset would: %v %s", err, stderr)
	}
	if after := call("branches", "list", "-p", project); !reflect.DeepEqual(before, after) {
		t.Fatalf("a refused reset changed branch metadata: before=%v after=%v", before, after)
	}

	// The discarded stretch is still readable and forkable.
	if got := count("main", afterM); got != 6 {
		t.Fatalf("historical read of discarded LSN %s: %d documents, want 6", afterM, got)
	}
	if out, stderr, err := run("restore", "branch", "-p", project, "--lsn", afterM, "--as", "recovered"); err != nil || !strings.Contains(out, `Created branch "recovered" at LSN `+afterM) {
		t.Fatalf("recovering discarded history: %v %s %s", err, out, stderr)
	}
	if got := count("recovered", afterM); got != 6 {
		t.Fatalf("recovered branch: %d documents, want 6", got)
	}
	// Reading beyond anything the branch ever held is an error, with or
	// without a collection filter.
	beyond := fmtLSN(1 << 40)
	for _, extra := range [][]string{{"-c", "orders"}, nil} {
		args := append([]string{"time-travel", "query", "-p", project, "--lsn", beyond}, extra...)
		if _, stderr, err := run(args...); err == nil || !strings.Contains(stderr, "beyond branch HEAD") {
			t.Fatalf("%v must be rejected: %v %s", args, err, stderr)
		}
	}
}

// A watched sandbox is capturing before its connection string exists, labels
// the run, captures a collection the run creates, and stops cleanly on
// interrupt with its writes in history.
func TestCLISandboxCreateWatch(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB integration workflow")
	}
	t.Setenv("ARGON_METADATA_DB", "argon_cli_test_"+primitive.NewObjectID().Hex())
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Disconnect(context.Background()) }()
	var databases []string
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, name := range databases {
			_ = client.Database(name).Drop(cleanup)
		}
		_ = client.Database(metadataDatabase()).Drop(cleanup)
	}()

	project := "cli-watch-" + primitive.NewObjectID().Hex()
	if _, stderr, err := invokeCLI(t, uri, "projects", "create", project, "--output", "json"); err != nil {
		t.Fatalf("project create failed: %v %s", err, stderr)
	}
	if _, stderr, err := invokeCLI(t, uri, "sandbox", "create", "-p", project, "--actor", "agent:run"); err == nil || !strings.Contains(stderr, "--watch") {
		t.Fatalf("--actor without --watch must be rejected: %v %s", err, stderr)
	}

	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCLIHelperProcess$", "--",
		"sandbox", "create", "-p", project, "--name", "watched", "--watch", "--actor", "agent:run", "--output", "json")
	command.Env = append(os.Environ(), "ARGON_CLI_TEST_HELPER=1", "MONGODB_URI="+uri)
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	exited := false
	defer func() {
		if !exited {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	}()
	// The JSON value arrives only once capture is running.
	var sandbox map[string]any
	if err := json.NewDecoder(stdout).Decode(&sandbox); err != nil {
		t.Fatalf("no sandbox JSON: %v %s", err, stderr.String())
	}
	if sandbox["capture_managed"] != true {
		t.Fatal("a watched sandbox must report managed capture")
	}
	physical := sandbox["physical_db"].(string)
	databases = append(databases, physical)
	// The run creates this collection and updates a document at once, before
	// capture can have enabled images on it.
	orders := client.Database(physical).Collection("orders")
	if _, err := orders.InsertOne(ctx, bson.M{"_id": "o1", "total": 5}); err != nil {
		t.Fatal(err)
	}
	if _, err := orders.UpdateOne(ctx, bson.M{"_id": "o1"}, bson.M{"$set": bson.M{"total": 6}}); err != nil {
		t.Fatal(err)
	}

	if err := command.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	rest, _ := io.ReadAll(stdout)
	err = command.Wait()
	exited = true
	if err != nil {
		t.Fatalf("watched sandbox did not stop cleanly: %v %s", err, stderr.String())
	}
	if strings.TrimSpace(string(rest)) != "" {
		t.Fatalf("stdout must hold one JSON value, got extra %q", rest)
	}
	count, err := client.Database(metadataDatabase()).Collection("wal_ingest_state").CountDocuments(ctx,
		bson.M{"capture_status.state": bson.M{"$exists": true, "$nin": bson.A{"stopped", "degraded"}}})
	if err != nil || count != 0 {
		t.Fatalf("command exited with active capture: count=%d error=%v", count, err)
	}

	out, errText, err := invokeCLI(t, uri, "merge", "preview", "-p", project, "-b", "watched", "--output", "json")
	if err != nil {
		t.Fatalf("preview after a watched run failed: %v %s", err, errText)
	}
	var preview map[string]any
	if err := json.Unmarshal([]byte(out), &preview); err != nil {
		t.Fatal(err)
	}
	if changes := preview["plan"].(map[string]any)["changes"].([]any); len(changes) != 1 {
		t.Fatalf("expected the one new document, got %v", changes)
	}
}

// mcpProcess is "argon mcp" running as a subprocess and driven over its
// stdio, the way an MCP client runs it.
type mcpProcess struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	lines  chan string
	stderr string
	nextID int
	exited bool
}

func startMCPProcess(t *testing.T, uri string, args ...string) *mcpProcess {
	t.Helper()
	// The child writes its log straight to a file, so a failing step can
	// quote it while the process is still running.
	logFile, err := os.CreateTemp(t.TempDir(), "mcp-stderr-*")
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(os.Args[0], append([]string{"-test.run=^TestCLIHelperProcess$", "--", "mcp"}, args...)...)
	command.Env = append(os.Environ(), "ARGON_CLI_TEST_HELPER=1", "MONGODB_URI="+uri)
	command.Stderr = logFile
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	_ = logFile.Close()
	p := &mcpProcess{t: t, cmd: command, stdin: stdin, lines: make(chan string), stderr: logFile.Name()}
	go func() {
		defer close(p.lines)
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for scanner.Scan() {
			p.lines <- scanner.Text()
		}
	}()
	t.Cleanup(func() {
		if !p.exited {
			_ = command.Process.Kill()
			for range p.lines {
			}
			_ = command.Wait()
		}
	})
	return p
}

func (p *mcpProcess) log() string {
	data, _ := os.ReadFile(p.stderr)
	return string(data)
}

func (p *mcpProcess) send(message map[string]any) {
	p.t.Helper()
	payload, err := json.Marshal(message)
	if err != nil {
		p.t.Fatal(err)
	}
	if _, err := p.stdin.Write(append(payload, '\n')); err != nil {
		p.t.Fatalf("server is not reading requests: %v\n%s", err, p.log())
	}
}

// call sends a request and returns the reply to it.
func (p *mcpProcess) call(method string, params any) map[string]any {
	p.t.Helper()
	p.nextID++
	request := map[string]any{"jsonrpc": "2.0", "id": p.nextID, "method": method}
	if params != nil {
		request["params"] = params
	}
	p.send(request)
	select {
	case line, ok := <-p.lines:
		if !ok {
			p.t.Fatalf("server exited without answering %s\n%s", method, p.log())
		}
		var reply map[string]any
		if err := json.Unmarshal([]byte(line), &reply); err != nil {
			p.t.Fatalf("%s: stdout must carry only protocol messages, got %q", method, line)
		}
		if reply["id"] != float64(p.nextID) {
			p.t.Fatalf("%s: reply %v does not answer request %d", method, reply, p.nextID)
		}
		return reply
	case <-time.After(60 * time.Second):
		p.t.Fatalf("no reply to %s\n%s", method, p.log())
		return nil
	}
}

// result is call for a request that must succeed at the protocol level.
func (p *mcpProcess) result(method string, params any) map[string]any {
	p.t.Helper()
	reply := p.call(method, params)
	result, ok := reply["result"].(map[string]any)
	if !ok {
		p.t.Fatalf("%s failed: %v\n%s", method, reply, p.log())
	}
	return result
}

func (p *mcpProcess) toolNames() []string {
	p.t.Helper()
	var names []string
	for _, tool := range p.result("tools/list", nil)["tools"].([]any) {
		names = append(names, tool.(map[string]any)["name"].(string))
	}
	sort.Strings(names)
	return names
}

// tool calls a tool and returns its text and whether it reported an error.
func (p *mcpProcess) tool(name string, args map[string]any) (string, bool) {
	p.t.Helper()
	result := p.result("tools/call", map[string]any{"name": name, "arguments": args})
	text := result["content"].([]any)[0].(map[string]any)["text"].(string)
	failed, _ := result["isError"].(bool)
	return text, failed
}

// close ends the session the way a client does, by closing the server's
// input, and returns how the process exited.
func (p *mcpProcess) close() error {
	p.t.Helper()
	_ = p.stdin.Close()
	deadline := time.After(90 * time.Second)
	for {
		select {
		case line, ok := <-p.lines:
			if !ok {
				p.exited = true
				return p.cmd.Wait()
			}
			p.t.Fatalf("unrequested output after the last reply: %q", line)
		case <-deadline:
			p.t.Fatalf("server did not exit when its input closed\n%s", p.log())
		}
	}
}

var mcpToolNames = []string{
	"argon_branch_list", "argon_connect", "argon_diff", "argon_merge_apply", "argon_merge_preview",
	"argon_pin_create", "argon_pin_list", "argon_pin_sandbox", "argon_project_list", "argon_sandbox_create",
	"argon_sandbox_discard", "argon_sandbox_extend", "argon_sandbox_keep", "argon_snapshot_create", "argon_time_travel_query", "argon_undo",
}

// A client that only wants to know what the server offers, such as a directory
// that lists it, starts it with no database. The handshake and the tool list
// must not depend on MongoDB; a tool call says what is missing and leaves the
// server running.
func TestCLIMCPServesWithoutMongoDB(t *testing.T) {
	const unreachable = "mongodb://127.0.0.1:1/?serverSelectionTimeoutMS=100"

	p := startMCPProcess(t, unreachable)
	initialized := p.result("initialize", map[string]any{"protocolVersion": "2025-06-18"})
	if initialized["protocolVersion"] != "2025-06-18" {
		t.Fatalf("unexpected handshake: %v", initialized)
	}
	if info := initialized["serverInfo"].(map[string]any); info["name"] != "argon" || info["version"] != rootCmd.Version {
		t.Fatalf("unexpected server info: %v", info)
	}
	p.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	if result := p.result("ping", nil); len(result) != 0 {
		t.Fatalf("unexpected ping result: %v", result)
	}
	if names := p.toolNames(); !reflect.DeepEqual(names, mcpToolNames) {
		t.Fatalf("tools/list without a database: %v", names)
	}

	for attempt := 1; attempt <= 2; attempt++ {
		text, failed := p.tool("argon_branch_list", map[string]any{"project": "demo"})
		if !failed {
			t.Fatalf("attempt %d: a tool cannot succeed without MongoDB: %q", attempt, text)
		}
		for _, want := range []string{"MongoDB is not reachable", "MONGODB_URI", "replica set"} {
			if !strings.Contains(text, want) {
				t.Fatalf("attempt %d: the tool error should mention %q: %q", attempt, want, text)
			}
		}
		// The failed call is an answer, not a crash.
		if result := p.result("ping", nil); len(result) != 0 {
			t.Fatalf("unexpected ping result: %v", result)
		}
	}
	if names := p.toolNames(); !reflect.DeepEqual(names, mcpToolNames) {
		t.Fatalf("tools/list after a failed call: %v", names)
	}
	if err := p.close(); err != nil {
		t.Fatalf("a server that never reached MongoDB must still exit cleanly: %v\n%s", err, p.log())
	}

	// Restrictions are applied to the list without a database as well.
	readOnly := startMCPProcess(t, unreachable, "--read-only")
	if names := readOnly.toolNames(); !reflect.DeepEqual(names, []string{"argon_branch_list", "argon_diff", "argon_pin_list", "argon_project_list", "argon_time_travel_query"}) {
		t.Fatalf("--read-only without a database: %v", names)
	}
	if err := readOnly.close(); err != nil {
		t.Fatalf("%v\n%s", err, readOnly.log())
	}
	restricted := startMCPProcess(t, unreachable, "--disable-tools", "argon_merge_apply,argon_undo")
	names := restricted.toolNames()
	if len(names) != len(mcpToolNames)-2 || strings.Contains(strings.Join(names, " "), "argon_merge_apply") || strings.Contains(strings.Join(names, " "), "argon_undo") {
		t.Fatalf("--disable-tools without a database: %v", names)
	}
	// A withheld tool is refused as before, without a connection attempt.
	if reply := restricted.call("tools/call", map[string]any{"name": "argon_undo", "arguments": map[string]any{}}); reply["error"] == nil {
		t.Fatalf("a withheld tool must be refused: %v", reply)
	}
	if err := restricted.close(); err != nil {
		t.Fatalf("%v\n%s", err, restricted.log())
	}
	if _, stderr, err := invokeCLI(t, unreachable, "mcp", "--disable-tools", "argon_merge_aply"); err == nil || !strings.Contains(stderr, "unknown tool") {
		t.Fatalf("a misspelled tool name must still be rejected at startup: %v %s", err, stderr)
	}
}

// gatedListener stands on a loopback port in place of MongoDB. Until open is
// called every connection is dropped at once, as on a port where nothing
// serves yet; afterwards connections are relayed to the real deployment. The
// address stays the same, as it does when a database comes up.
type gatedListener struct {
	listener net.Listener
	target   string
	serving  atomic.Bool
}

func newGatedListener(t *testing.T, target string) *gatedListener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := &gatedListener{listener: listener, target: target}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go g.relay(conn)
		}
	}()
	return g
}

func (g *gatedListener) relay(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	if !g.serving.Load() {
		return
	}
	upstream, err := net.Dial("tcp", g.target)
	if err != nil {
		return
	}
	defer func() { _ = upstream.Close() }()
	go func() {
		_, _ = io.Copy(upstream, conn)
		_ = upstream.Close()
	}()
	_, _ = io.Copy(conn, upstream)
}

func (g *gatedListener) open() { g.serving.Store(true) }

// The short server selection only shortens the call made before the gate
// opens; it is generous for everything after it.
func (g *gatedListener) uri() string {
	return "mongodb://" + g.listener.Addr().String() + "/?directConnection=true&serverSelectionTimeoutMS=2000"
}

// The server is started before its database. When MongoDB comes up at the
// same address the next tool call connects, the sandbox it hands out is
// captured, and closing the session stops capture and exits cleanly.
func TestCLIMCPConnectsWhenMongoDBBecomesReachable(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB integration workflow")
	}
	t.Setenv("ARGON_METADATA_DB", "argon_cli_test_"+primitive.NewObjectID().Hex())
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Disconnect(context.Background()) }()
	var databases []string
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, name := range databases {
			_ = client.Database(name).Drop(cleanup)
		}
		_ = client.Database(metadataDatabase()).Drop(cleanup)
	}()
	var hello struct {
		Primary string `bson:"primary"`
	}
	if err := client.Database("admin").RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello); err != nil || hello.Primary == "" {
		t.Fatalf("no replica-set primary to relay to: %q %v", hello.Primary, err)
	}

	project := "cli-mcp-" + primitive.NewObjectID().Hex()
	if _, stderr, err := invokeCLI(t, uri, "projects", "create", project, "--output", "json"); err != nil {
		t.Fatalf("project create failed: %v %s", err, stderr)
	}

	gate := newGatedListener(t, hello.Primary)
	p := startMCPProcess(t, gate.uri())
	p.result("initialize", map[string]any{"protocolVersion": "2025-06-18"})
	if names := p.toolNames(); !reflect.DeepEqual(names, mcpToolNames) {
		t.Fatalf("tools/list before MongoDB is up: %v", names)
	}
	text, failed := p.tool("argon_branch_list", map[string]any{"project": project})
	if !failed || !strings.Contains(text, "MongoDB is not reachable") {
		t.Fatalf("a call before MongoDB is up must say so: %v %q", failed, text)
	}

	gate.open()
	text, failed = p.tool("argon_branch_list", map[string]any{"project": project})
	if failed || !strings.Contains(text, "main: head LSN") {
		t.Fatalf("the call after MongoDB came up must connect: %v %q\n%s", failed, text, p.log())
	}

	// The late connection supervises capture like one made at startup.
	text, failed = p.tool("argon_sandbox_create", map[string]any{"project": project, "name": "run-1", "actor": "agent:run"})
	if failed || !strings.Contains(text, "Connection string: ") {
		t.Fatalf("sandbox create failed: %q\n%s", text, p.log())
	}
	sandboxURI := strings.Fields(strings.SplitN(text, "Connection string: ", 2)[1])[0]
	physical := strings.Split(strings.Split(strings.Split(sandboxURI, "://")[1], "/")[1], "?")[0]
	databases = append(databases, physical)
	agent, err := mongo.Connect(ctx, options.Client().ApplyURI(sandboxURI))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = agent.Disconnect(context.Background()) }()
	if _, err := agent.Database(physical).Collection("orders").InsertOne(ctx, bson.M{"_id": "o1", "total": 5}); err != nil {
		t.Fatalf("the sandbox connection string must work as handed out: %v", err)
	}
	text, failed = p.tool("argon_diff", map[string]any{"project": project, "branch": "run-1"})
	if failed || !strings.Contains(text, "put orders/o1") {
		t.Fatalf("the sandbox write was not captured: %q\n%s", text, p.log())
	}

	if err := p.close(); err != nil {
		t.Fatalf("server did not exit cleanly: %v\n%s", err, p.log())
	}
	count, err := client.Database(metadataDatabase()).Collection("wal_ingest_state").CountDocuments(ctx,
		bson.M{"capture_status.state": bson.M{"$exists": true, "$nin": bson.A{"stopped", "degraded"}}})
	if err != nil || count != 0 {
		t.Fatalf("server exited with active capture: count=%d error=%v", count, err)
	}
	stopped, err := client.Database(metadataDatabase()).Collection("wal_ingest_state").CountDocuments(ctx,
		bson.M{"capture_status.state": "stopped", "capture_status.actor": "agent:run"})
	if err != nil || stopped != 1 {
		t.Fatalf("the sandbox's capture should be recorded as stopped: count=%d error=%v", stopped, err)
	}
}

func TestCLIRejectsBlankNames(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_AUTH_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_AUTH_MONGODB_URI to test blank names")
	}
	metadata := "argon_cli_blankname_" + primitive.NewObjectID().Hex()
	t.Setenv("ARGON_METADATA_DB", metadata)
	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = client.Database(metadata).Drop(ctx)
		_ = client.Disconnect(ctx)
	})
	for _, name := range []string{"", "  "} {
		out, stderr, err := invokeCLI(t, uri, "projects", "create", name)
		if err == nil || !strings.Contains(out+stderr, "project name must not be empty") {
			t.Fatalf("projects create %q: err=%v out=%q stderr=%q", name, err, out, stderr)
		}
	}
	if _, stderr, err := invokeCLI(t, uri, "projects", "create", "blankname"); err != nil {
		t.Fatalf("create project: %v %s", err, stderr)
	}
	for _, name := range []string{"", "  "} {
		out, stderr, err := invokeCLI(t, uri, "branches", "create", "-p", "blankname", name)
		if err == nil || !strings.Contains(out+stderr, "branch name must not be empty") {
			t.Fatalf("branches create %q: err=%v out=%q stderr=%q", name, err, out, stderr)
		}
	}
}

// Pins made before names were checked can contain '/'. Their default sandbox
// name is derived from the pin name and must still be a valid branch name.
func TestCLIPinSandboxDefaultNameForLegacySlashPin(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB integration workflow")
	}
	metadata := "argon_cli_legacypin_" + primitive.NewObjectID().Hex()
	t.Setenv("ARGON_METADATA_DB", metadata)
	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	var databases []string
	t.Cleanup(func() {
		for _, name := range databases {
			_ = client.Database(name).Drop(ctx)
		}
		_ = client.Database(metadata).Drop(ctx)
		_ = client.Disconnect(ctx)
	})
	call := func(args ...string) map[string]any {
		t.Helper()
		stdout, stderr, err := invokeCLI(t, uri, append(args, "--output", "json")...)
		if err != nil {
			t.Fatalf("%v failed: %v %s %s", args, err, stdout, stderr)
		}
		var result map[string]any
		if err := json.Unmarshal([]byte(stdout), &result); err != nil {
			t.Fatalf("%v output is not one JSON value: %q (%v)", args, stdout, err)
		}
		return result
	}
	call("projects", "create", "legacypin")
	call("pin", "create", "-p", "legacypin", "--name", "baseline")
	// Rename in the database, as an older version that allowed '/' would have stored it.
	renamed, err := client.Database(metadata).Collection("wal_pins").UpdateOne(ctx, bson.M{"name": "baseline"}, bson.M{"$set": bson.M{"name": "v1/eval"}})
	if err != nil || renamed.ModifiedCount != 1 {
		t.Fatalf("rename pin: modified=%v err=%v", renamed, err)
	}
	sandbox := call("pin", "sandbox", "-p", "legacypin", "--name", "v1/eval")
	connection := sandbox["connection_string"].(string)
	physical := strings.Split(strings.Split(strings.Split(connection, "://")[1], "/")[1], "?")[0]
	databases = append(databases, physical)
	name, _ := sandbox["name"].(string)
	if !strings.HasPrefix(name, "v1-eval-run-") || strings.Contains(name, "/") {
		t.Fatalf("default sandbox name = %q, want v1-eval-run-<random>", name)
	}
}

func TestCLIImportRejectsSlashInProjectName(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB import checks")
	}
	metadata := "argon_cli_importslash_" + primitive.NewObjectID().Hex()
	t.Setenv("ARGON_METADATA_DB", metadata)
	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	source := client.Database("argon_cli_importslash_src_" + primitive.NewObjectID().Hex())
	t.Cleanup(func() {
		_ = source.Drop(ctx)
		_ = client.Database(metadata).Drop(ctx)
		_ = client.Disconnect(ctx)
	})
	if _, err := source.Collection("items").InsertOne(ctx, bson.M{"_id": 1}); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := invokeCLI(t, uri, "import", "database", "--uri", uri, "--database", source.Name(),
		"--project", "a/b", "--source-quiesced", "--yes")
	if err == nil || !strings.Contains(out+stderr, "project name must not contain '/'") {
		t.Fatalf("import with a '/' in the project name: err=%v out=%q stderr=%q", err, out, stderr)
	}
	// Neither a published nor a staged project may be left behind.
	left, err := client.Database(metadata).Collection("wal_projects").CountDocuments(ctx, bson.M{})
	if err != nil || left != 0 {
		t.Fatalf("projects left behind by the refused import: count=%d err=%v", left, err)
	}
}
