package cmd

import (
	"context"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestGCSummaryLine(t *testing.T) {
	tests := []struct {
		name           string
		dryRun         bool
		hasCutoffs     bool
		entriesRemoved int64
		want           string
	}{
		{
			name:       "a dry run with no cutoffs says there is nothing to reclaim",
			dryRun:     true,
			hasCutoffs: false,
			want:       "Nothing to reclaim.\n",
		},
		{
			name:           "a real run with no cutoffs says the same",
			hasCutoffs:     false,
			entriesRemoved: 0,
			want:           "Nothing to reclaim.\n",
		},
		{
			name:       "a dry run with cutoffs keeps the old line",
			dryRun:     true,
			hasCutoffs: true,
			want:       "Would remove entries below the cutoffs above (dry run).\n",
		},
		{
			name:           "a real run with cutoffs reports the count",
			hasCutoffs:     true,
			entriesRemoved: 42,
			want:           "Removed 42 entries.\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := gcSummaryLine(tt.dryRun, tt.hasCutoffs, tt.entriesRemoved); got != tt.want {
				t.Fatalf("gcSummaryLine(%v, %v, %d) = %q, want %q", tt.dryRun, tt.hasCutoffs, tt.entriesRemoved, got, tt.want)
			}
		})
	}
}

func TestCLIGCOnFreshProjectHasNothingToReclaim(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run the MongoDB integration workflow")
	}
	t.Setenv("ARGON_METADATA_DB", "argon_cli_gc_"+primitive.NewObjectID().Hex())
	project := "gc" + primitive.NewObjectID().Hex()[16:]
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
		if err != nil {
			return
		}
		defer func() { _ = client.Disconnect(context.Background()) }()
		_ = client.Database(metadataDatabase()).Drop(ctx)
	})
	if _, stderr, err := invokeCLI(t, uri, "projects", "create", project); err != nil {
		t.Fatalf("projects create: %v %s", err, stderr)
	}
	for _, args := range [][]string{{"gc", "-p", project, "--dry-run"}, {"gc", "-p", project}} {
		out, stderr, err := invokeCLI(t, uri, args...)
		if err != nil || out != "Nothing to reclaim.\n" {
			t.Errorf("%v: out=%q err=%v stderr=%q", args, out, err, stderr)
		}
	}
}
