package wal_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"testing"

	"cloud.google.com/go/storage"
	"github.com/argon-lab/argon/v2/internal/snapshot"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/googleapi"
)

func testGCSStore(t *testing.T) snapshot.ChunkStore {
	t.Helper()
	endpoint := os.Getenv("ARGON_TEST_GCS_ENDPOINT")
	if endpoint == "" {
		t.Skip("ARGON_TEST_GCS_ENDPOINT not set")
	}
	bucket := os.Getenv("ARGON_TEST_GCS_BUCKET")
	if bucket == "" {
		bucket = "argon-test"
	}
	t.Setenv("STORAGE_EMULATOR_HOST", endpoint)
	t.Setenv("ARGON_SNAPSHOT_STORE", "gcs")
	t.Setenv("ARGON_GCS_BUCKET", bucket)
	t.Setenv("ARGON_GCS_PREFIX", fmt.Sprintf("test-%d", os.Getpid()))
	store, desc, err := snapshot.NewChunkStoreFromEnv(t.Context(), nil)
	require.NoError(t, err)
	require.Equal(t, "gs://"+bucket, desc)
	return store
}

func TestChunkStore_GCSConditionalCreate(t *testing.T) {
	store := testGCSStore(t)
	ctx := t.Context()
	client, err := storage.NewClient(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	data := []byte("concurrent chunk")
	id := fmt.Sprintf("%x", sha256.Sum256(data))
	object := client.Bucket(os.Getenv("ARGON_GCS_BUCKET")).Object(os.Getenv("ARGON_GCS_PREFIX") + "/" + id[:2] + "/" + id)
	t.Cleanup(func() { _ = store.Delete(context.Background(), []string{id}) })

	type result struct {
		id  string
		err error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			got, err := store.Put(ctx, data)
			results <- result{got, err}
		}()
	}
	for range 2 {
		r := <-results
		require.NoError(t, r.err)
		require.Equal(t, id, r.id)
	}
	before, err := object.Attrs(ctx)
	require.NoError(t, err)

	// Check the fixture itself rejects a conditional overwrite.
	writer := object.If(storage.Conditions{DoesNotExist: true}).NewWriter(ctx)
	_, err = writer.Write([]byte("replacement"))
	require.NoError(t, err)
	var apiErr *googleapi.Error
	require.ErrorAs(t, writer.Close(), &apiErr)
	require.Equal(t, http.StatusPreconditionFailed, apiErr.Code)

	_, err = store.Put(ctx, data)
	require.NoError(t, err)
	after, err := object.Attrs(ctx)
	require.NoError(t, err)
	require.Equal(t, before.Generation, after.Generation)
	got, err := store.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, data, got)
}
