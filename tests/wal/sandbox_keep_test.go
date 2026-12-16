package wal_test

import (
	"context"
	"testing"
	"time"

	"github.com/argon-lab/argon/v2/internal/checkout"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Keep is for sandboxes. A branch without a TTL is refused, as Extend
// refuses it, and that includes a sandbox that was already kept.
func TestSandbox_KeepRefusesABranchWithoutTTL(t *testing.T) {
	db := setupTestDB(t)
	f, svc, mainID := newSandboxFixture(t, db, "sbx-keep")
	ctx := context.Background()

	err := svc.Keep(ctx, mainID)
	require.ErrorContains(t, err, "branch main is not a sandbox (no TTL)")
	main, err := f.branches.GetBranchByID(mainID)
	require.NoError(t, err)
	assert.Nil(t, main.ExpiresAt)

	info, err := svc.Create(ctx, "sbx-keep", mainID, "", time.Hour)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Discard(context.Background(), info.BranchID) })

	require.NoError(t, svc.Keep(ctx, info.BranchID))
	kept, err := f.branches.GetBranchByID(info.BranchID)
	require.NoError(t, err)
	assert.Nil(t, kept.ExpiresAt)

	// The first keep made it an ordinary branch.
	require.ErrorContains(t, svc.Keep(ctx, info.BranchID), "is not a sandbox (no TTL)")
}

// Releasing a branch that is not checked out drops nothing and says so.
func TestCheckout_ReleaseCheckedReportsABranchNotCheckedOut(t *testing.T) {
	db := setupTestDB(t)
	f, _, mainID := newSandboxFixture(t, db, "rel-none")
	co := checkout.NewService(db.Client(), db, f.branches, f.mat)
	ctx := context.Background()

	released, err := co.ReleaseChecked(ctx, mainID)
	require.NoError(t, err)
	assert.False(t, released)

	info, err := co.Checkout(ctx, mainID)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Client().Database(info.PhysicalDB).Drop(context.Background()) })
	released, err = co.ReleaseChecked(ctx, mainID)
	require.NoError(t, err)
	assert.True(t, released)
	released, err = co.ReleaseChecked(ctx, mainID)
	require.NoError(t, err)
	assert.False(t, released, "the second release finds nothing to drop")
}
