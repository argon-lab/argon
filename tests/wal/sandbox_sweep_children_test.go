package wal_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

// sweepExpiredWithChild builds the state of issue #274: a TTL sandbox with a
// pin, a branch forked from the pin (a child of the sandbox), the pin deleted
// and the sandbox expired. It sweeps twice and checks what the TTL promises.
func sweepExpiredWithChild(t *testing.T, svc *walcli.Services, projectID, mainID string, credential bool) {
	t.Helper()
	ctx := t.Context()

	var physicalDB, branchID, credentialURI string
	if credential {
		info, err := svc.Sandbox.CreateWithCredential(ctx, projectID, mainID, "sb1", time.Hour, svc.MongoURI)
		require.NoError(t, err)
		physicalDB, branchID, credentialURI = info.PhysicalDB, info.BranchID, info.CredentialURI
	} else {
		info, err := svc.Sandbox.Create(ctx, projectID, mainID, "sb1", time.Hour)
		require.NoError(t, err)
		physicalDB, branchID = info.PhysicalDB, info.BranchID
	}
	t.Cleanup(func() { _ = svc.Client.Database(physicalDB).Drop(ctx) })

	sb, err := svc.Branches.GetBranchByID(branchID)
	require.NoError(t, err)
	_, err = svc.Pins.Create(projectID, branchID, "v1", sb.HeadLSN, "")
	require.NoError(t, err)
	child, err := svc.Restore.CreateBranchFromPin(projectID, branchID, "fromv1", sb.HeadLSN)
	require.NoError(t, err)
	require.NoError(t, svc.Pins.Delete(projectID, "v1"))
	past := time.Now().Add(-time.Minute)
	require.NoError(t, svc.Branches.SetExpiry(branchID, &past))

	for pass := 1; pass <= 2; pass++ {
		report, err := svc.Sandbox.Sweep(ctx, projectID)
		require.NoError(t, err, "sweep %d", pass)
		require.Empty(t, report.Reaped, "sweep %d", pass)
		require.Len(t, report.Skipped, 1, "sweep %d", pass)
		require.Equal(t, "sb1", report.Skipped[0].Branch)
		require.Equal(t, []string{"fromv1"}, report.Skipped[0].Children)
		require.Contains(t, report.Skipped[0].Reason, "child branches: fromv1")

		names, err := svc.Client.ListDatabaseNames(ctx, bson.M{"name": physicalDB})
		require.NoError(t, err)
		require.Empty(t, names, "physical database is released after sweep %d", pass)
		kept, err := svc.Branches.GetBranchByID(branchID)
		require.NoError(t, err, "the branch record stays for its child")
		require.False(t, kept.IsLive())
	}

	if credential {
		client := credentialClient(t, credentialURI)
		err := client.Database(physicalDB).Collection("tickets").FindOne(ctx, bson.M{"_id": "seed"}).Err()
		require.Error(t, err, "the revoked credential must not authenticate")
		require.ErrorContains(t, err, "uthentication", "the revoked credential must not authenticate")
	}

	child, err = svc.Branches.GetBranchByID(child.ID)
	require.NoError(t, err)
	state, err := svc.Materializer.MaterializeCollection(child, "docs")
	if credential {
		state, err = svc.Materializer.MaterializeCollection(child, "tickets")
	}
	require.NoError(t, err)
	require.Len(t, state, 1, "the child still reads the data it inherited")

	// Once the child is gone the next sweep deletes the sandbox record.
	require.NoError(t, svc.Branches.DeleteBranchByID(child.ID))
	report, err := svc.Sandbox.Sweep(ctx, projectID)
	require.NoError(t, err)
	require.Equal(t, []string{"sb1"}, report.Reaped)
	require.Empty(t, report.Skipped)
	_, err = svc.Branches.GetBranchByID(branchID)
	require.Error(t, err, "the sandbox record is deleted")
}

// A pinned sandbox is never reclaimed, even when it also has a child.
func TestSandbox_SweepKeepsPinnedSandboxWithChildren(t *testing.T) {
	db := setupTestDB(t)
	svc, err := walcli.NewServicesAt("mongodb://localhost:27017", db.Name())
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Client.Disconnect(t.Context()) })
	project, err := svc.Projects.CreateProject(fmt.Sprintf("sweep-pinned-%d", time.Now().UnixNano()))
	require.NoError(t, err)
	writer, err := svc.WriterFor(project.Name, "main")
	require.NoError(t, err)
	_, err = writer.Put(t.Context(), "docs", bson.M{"_id": "seed", "v": int32(1)})
	require.NoError(t, err)
	main, err := svc.Branches.GetBranch(project.ID, "main")
	require.NoError(t, err)

	ctx := t.Context()
	info, err := svc.Sandbox.Create(ctx, project.ID, main.ID, "sb1", time.Hour)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Client.Database(info.PhysicalDB).Drop(ctx) })
	sb, err := svc.Branches.GetBranchByID(info.BranchID)
	require.NoError(t, err)
	_, err = svc.Pins.Create(project.ID, info.BranchID, "v1", sb.HeadLSN, "")
	require.NoError(t, err)
	_, err = svc.Restore.CreateBranchFromPin(project.ID, info.BranchID, "fromv1", sb.HeadLSN)
	require.NoError(t, err)
	past := time.Now().Add(-time.Minute)
	require.NoError(t, svc.Branches.SetExpiry(info.BranchID, &past))

	report, err := svc.Sandbox.Sweep(ctx, project.ID)
	require.NoError(t, err)
	require.Empty(t, report.Reaped)
	require.Len(t, report.Skipped, 1)
	require.NotContains(t, report.Skipped[0].Reason, "released")
	names, err := svc.Client.ListDatabaseNames(ctx, bson.M{"name": info.PhysicalDB})
	require.NoError(t, err)
	require.NotEmpty(t, names, "a pinned sandbox keeps its database")
}

func TestSandbox_SweepReclaimsExpiredSandboxWithChildren(t *testing.T) {
	db := setupTestDB(t)
	svc, err := walcli.NewServicesAt("mongodb://localhost:27017", db.Name())
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Client.Disconnect(t.Context()) })
	project, err := svc.Projects.CreateProject(fmt.Sprintf("sweep-children-%d", time.Now().UnixNano()))
	require.NoError(t, err)
	writer, err := svc.WriterFor(project.Name, "main")
	require.NoError(t, err)
	_, err = writer.Put(t.Context(), "docs", bson.M{"_id": "seed", "v": int32(1)})
	require.NoError(t, err)
	main, err := svc.Branches.GetBranch(project.ID, "main")
	require.NoError(t, err)

	sweepExpiredWithChild(t, svc, project.ID, main.ID, false)
}

func TestSandboxCredential_SweepReclaimsExpiredSandboxWithChildren(t *testing.T) {
	svc, _, main := credentialProject(t)
	sweepExpiredWithChild(t, svc, main.ProjectID, main.ID, true)
}
