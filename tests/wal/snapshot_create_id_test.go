package wal_test

import (
	"context"
	"testing"

	"github.com/argon-lab/argon/v2/internal/walwriter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

// The IDs returned by CreateSnapshot must be the IDs stored in the manifests,
// so a caller can find what it created in ListSnapshots.
func TestSnapshot_CreateReturnsStoredIDs(t *testing.T) {
	db := setupTestDB(t)
	f := newSnapshotFixture(t, db)
	ctx := context.Background()

	main, err := f.branches.CreateBranch("snap-create-ids", "main", "")
	require.NoError(t, err)
	writer := walwriter.New(f.wal, f.branches, f.mat, main)
	_, err = writer.Put(ctx, "docs", bson.M{"_id": "d1", "n": int32(1)})
	require.NoError(t, err)
	_, err = writer.Put(ctx, "users", bson.M{"_id": "u1", "n": int32(2)})
	require.NoError(t, err)
	main, err = f.branches.GetBranchByID(main.ID)
	require.NoError(t, err)

	snaps, err := f.snapshots.CreateSnapshot(ctx, main.ID, main.HeadLSN)
	require.NoError(t, err)
	require.Len(t, snaps, 2)

	created := make([]string, 0, len(snaps))
	for _, snap := range snaps {
		created = append(created, snap.ID.Hex())
	}

	listed, err := f.snapshots.ListSnapshots(ctx, main.ID)
	require.NoError(t, err)
	listedIDs := make([]string, 0, len(listed))
	for _, snap := range listed {
		listedIDs = append(listedIDs, snap.ID.Hex())
	}

	assert.ElementsMatch(t, listedIDs, created)
}
