package snapshot

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGCSChunkStoreRequiresBucket(t *testing.T) {
	t.Setenv("ARGON_SNAPSHOT_STORE", "gcs")
	t.Setenv("ARGON_GCS_BUCKET", "")
	_, _, err := NewChunkStoreFromEnv(t.Context(), nil)
	require.ErrorContains(t, err, "requires ARGON_GCS_BUCKET")
}
