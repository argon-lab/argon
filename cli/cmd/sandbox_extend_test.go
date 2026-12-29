package cmd

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestSandboxExtendFlagValidation(t *testing.T) {
	for _, args := range [][]string{
		{"sandbox", "extend", "-b", "box", "--ttl", "1h"},
		{"sandbox", "extend", "-p", "proj", "--ttl", "1h"},
	} {
		_, stderr, err := invokeCLI(t, "mongodb://127.0.0.1:1", args...)
		if err == nil || !strings.Contains(stderr, "--project and --branch are required") {
			t.Fatalf("%v: expected a missing-flag error before connecting: %v %s", args, err, stderr)
		}
	}
	for _, ttl := range []string{"0s", "-5m"} {
		_, stderr, err := invokeCLI(t, "mongodb://127.0.0.1:1", "sandbox", "extend", "-p", "proj", "-b", "box", "--ttl", ttl)
		if err == nil || !strings.Contains(stderr, "--ttl must be positive") {
			t.Fatalf("--ttl %s: expected a non-positive TTL error before connecting: %v %s", ttl, err, stderr)
		}
	}
}

func TestSandboxExtendCLI(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB integration workflow")
	}
	metadata := "argon_cli_extend_" + primitive.NewObjectID().Hex()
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
	project := "extend"
	if _, stderr, err := invokeCLI(t, uri, "projects", "create", project); err != nil {
		t.Fatalf("create project: %v %s", err, stderr)
	}
	stdout, stderr, err := invokeCLI(t, uri, "sandbox", "create", "-p", project, "--name", "box", "--ttl", "1m", "--output", "json")
	if err != nil {
		t.Fatalf("create sandbox: %v %s", err, stderr)
	}
	t.Cleanup(func() {
		if _, stderr, err := invokeCLI(t, uri, "sandbox", "discard", "-p", project, "-b", "box"); err != nil {
			t.Errorf("discard: %v %s", err, stderr)
		}
	})
	var created struct {
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal([]byte(stdout), &created); err != nil {
		t.Fatalf("invalid sandbox JSON: %v %s", err, stdout)
	}
	if until := time.Until(created.ExpiresAt); until > 2*time.Minute {
		t.Fatalf("sandbox created with --ttl 1m expires in %s", until)
	}

	stdout, stderr, err = invokeCLI(t, uri, "sandbox", "extend", "-p", project, "-b", "box", "--ttl", "2h", "--output", "json")
	if err != nil {
		t.Fatalf("extend sandbox: %v %s", err, stderr)
	}
	var extended struct {
		BranchID  string    `json:"branch_id"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal([]byte(stdout), &extended); err != nil {
		t.Fatalf("invalid extend JSON: %v %s", err, stdout)
	}
	if until := time.Until(extended.ExpiresAt); until < 2*time.Hour-time.Minute || until > 2*time.Hour {
		t.Fatalf("extend --ttl 2h set the expiry %s from now", until)
	}
	if extended.BranchID == "" {
		t.Fatal("extend JSON has no branch_id")
	}

	stdout, stderr, err = invokeCLI(t, uri, "sandbox", "list", "-p", project, "--output", "json")
	if err != nil {
		t.Fatalf("list sandboxes: %v %s", err, stderr)
	}
	var listed struct {
		Sandboxes []struct {
			Name      string    `json:"name"`
			ExpiresAt time.Time `json:"expires_at"`
		} `json:"sandboxes"`
	}
	if err := json.Unmarshal([]byte(stdout), &listed); err != nil {
		t.Fatalf("invalid list JSON: %v %s", err, stdout)
	}
	// MongoDB stores dates with millisecond precision.
	if len(listed.Sandboxes) != 1 || listed.Sandboxes[0].ExpiresAt.Sub(extended.ExpiresAt).Abs() >= time.Millisecond {
		t.Fatalf("list does not show the extended expiry %s: %s", extended.ExpiresAt, stdout)
	}

	if _, stderr, err := invokeCLI(t, uri, "sandbox", "extend", "-p", project, "-b", "main", "--ttl", "1h"); err == nil || !strings.Contains(stderr, "not a sandbox") {
		t.Fatalf("extend must refuse a branch without a TTL: %v %s", err, stderr)
	}
	if _, stderr, err := invokeCLI(t, uri, "sandbox", "extend", "-p", project, "-b", "missing", "--ttl", "1h"); err == nil {
		t.Fatalf("extend must refuse an unknown branch: %s", stderr)
	}
}

// keep refuses a branch without a TTL, and release says when there was
// nothing to drop, exiting 0 in both of its forms.
func TestSandboxKeepAndReleaseOnPlainBranchCLI(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB integration workflow")
	}
	metadata := "argon_cli_keep_" + primitive.NewObjectID().Hex()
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
	if _, stderr, err := invokeCLI(t, uri, "projects", "create", "keep"); err != nil {
		t.Fatalf("create project: %v %s", err, stderr)
	}
	if _, stderr, err := invokeCLI(t, uri, "sandbox", "keep", "-p", "keep", "-b", "main"); err == nil || !strings.Contains(stderr, "not a sandbox (no TTL)") {
		t.Fatalf("keep must refuse a branch without a TTL: %v %s", err, stderr)
	}

	// discard is for sandboxes, also kept ones. branches delete takes any branch.
	for _, step := range []struct {
		args    []string
		refused string
	}{
		{args: []string{"branches", "create", "work", "-p", "keep"}},
		{args: []string{"sandbox", "discard", "-p", "keep", "-b", "work"}, refused: "branch work is not a sandbox"},
		{args: []string{"branches", "delete", "work", "-p", "keep"}},
		{args: []string{"sandbox", "create", "-p", "keep", "--name", "box"}},
		{args: []string{"sandbox", "discard", "-p", "keep", "-b", "box"}},
		{args: []string{"sandbox", "create", "-p", "keep", "--name", "kept"}},
		{args: []string{"sandbox", "keep", "-p", "keep", "-b", "kept"}},
		{args: []string{"sandbox", "discard", "-p", "keep", "-b", "kept"}},
	} {
		_, stderr, err := invokeCLI(t, uri, step.args...)
		if (err != nil) != (step.refused != "") || !strings.Contains(stderr, step.refused) {
			t.Fatalf("%v: %v %s", step.args, err, stderr)
		}
	}

	stdout, stderr, err := invokeCLI(t, uri, "release", "-p", "keep", "-b", "main")
	if err != nil || !strings.Contains(stdout, "branch main is not checked out; nothing to release") {
		t.Fatalf("release of a branch not checked out: %v %q %s", err, stdout, stderr)
	}
	stdout, stderr, err = invokeCLI(t, uri, "release", "-p", "keep", "-b", "main", "--output", "json")
	if err != nil {
		t.Fatalf("release --output json: %v %s", err, stderr)
	}
	var got struct {
		Released *bool  `json:"released"`
		Message  string `json:"message"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("invalid release JSON: %v %s", err, stdout)
	}
	if got.Released == nil || *got.Released || got.Message != "branch main is not checked out; nothing to release" {
		t.Fatalf("release JSON: %s", stdout)
	}
}
