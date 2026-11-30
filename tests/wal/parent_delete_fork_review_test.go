package wal_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	branchwal "github.com/argon-lab/argon/v2/internal/branch/wal"
	"github.com/argon-lab/argon/v2/internal/wal"
	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

// Review, completeness pass (case A11 of the case table): createBranch looks
// its parent up before the transaction and never looks at it again, and
// DeleteBranch counts the parent's live children before it marks the parent
// deleted. Neither write fences the other, so a child created while its parent
// is being deleted (one agent forks "run-1" while another discards it) can
// pass both checks: the create answers with a live branch, the delete answers
// "deleted", and the delete hook then reclaims the parent's WAL entries, which
// is only safe "because regular deletion refuses branches with children".
//
// The transaction this change adds covers the create record and the branch
// document, not the parent the branch hangs from, and the child stays
// invisible to the delete's child count until the commit.
//
// Each round must end in one of two ways: the create is refused (parent not
// found) or the delete is refused (active children). Both succeeding leaves a
// live branch on a deleted, reclaimed parent; the test then reads that branch
// and reports what is left of the state it was forked from.
func TestReview_ChildCreatedWhileParentIsDeletedIsNotLeftOnAReclaimedParent(t *testing.T) {
	ctx := context.Background()
	id := fmt.Sprintf("%d_%d", time.Now().UnixNano(), testDatabaseSeq.Add(1))
	metadataName := "argon_review_parent_delete_" + id
	services, err := walcli.NewServicesAt(metadataDeploymentURI, metadataName)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_ = services.Client.Database(metadataName).Drop(cleanup)
		_ = services.Client.Disconnect(cleanup)
	})

	const projectName = "review-parent-delete"
	project, err := services.Projects.CreateProject(projectName)
	require.NoError(t, err)
	main, err := services.Branches.GetBranch(project.ID, "main")
	require.NoError(t, err)

	const rounds = 80
	const forkedDocuments = 3
	var bothSucceeded, createRefused, deleteRefused int
	var findings []string
	for round := 0; round < rounds; round++ {
		parentName := fmt.Sprintf("run-%d", round)
		childName := fmt.Sprintf("run-%d-fork", round)
		parent, err := services.Branches.CreateBranch(project.ID, parentName, main.ID)
		require.NoError(t, err)
		// The parent's own work: what a fork of it must contain.
		writer, err := services.WriterFor(projectName, parentName)
		require.NoError(t, err)
		for i := 0; i < forkedDocuments; i++ {
			_, err = writer.Put(ctx, "tickets", bson.M{"_id": fmt.Sprintf("T-%d", i), "round": round})
			require.NoError(t, err)
		}

		var (
			wg                   sync.WaitGroup
			child                *wal.Branch
			createErr, deleteErr error
		)
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			child, createErr = services.Branches.CreateBranch(project.ID, childName, parent.ID)
		}()
		go func() {
			defer wg.Done()
			<-start
			deleteErr = services.Branches.DeleteBranch(project.ID, parentName)
		}()
		close(start)
		wg.Wait()

		switch {
		case createErr != nil && deleteErr != nil:
			t.Fatalf("round %d: both were refused: create: %v; delete: %v", round, createErr, deleteErr)
		case createErr != nil:
			createRefused++
			continue
		case deleteErr != nil:
			deleteRefused++
			state, readErr := services.Materializer.MaterializeBranch(child)
			require.NoError(t, readErr)
			require.Len(t, state["tickets"], forkedDocuments, "a successful fork keeps the parent's state")
			continue
		}
		bothSucceeded++

		// Both answered success. The child is live and its parent is gone.
		live, err := services.Branches.GetBranchByID(child.ID)
		require.NoError(t, err, "round %d: the created child is a live branch", round)
		gone, err := services.Branches.GetBranchByIDAny(parent.ID)
		require.NoError(t, err)
		require.True(t, gone.IsDeleted, "round %d: the parent was deleted", round)
		state, readErr := services.Materializer.MaterializeBranch(live)
		require.NoError(t, readErr)
		findings = append(findings, fmt.Sprintf(
			"round %d: %s is live (base LSN %d) on deleted parent %s (head LSN %d); it reads %d of the %d documents it was forked with (read error: %v)",
			round, live.Name, live.BaseLSN, gone.Name, gone.HeadLSN, len(state["tickets"]), forkedDocuments, readErr))
	}

	t.Logf("%d rounds: create refused %d, delete refused %d, both succeeded %d", rounds, createRefused, deleteRefused, bothSucceeded)
	if bothSucceeded > 0 {
		t.Errorf("in %d of %d rounds the create and the delete both succeeded, leaving a live branch on a deleted parent", bothSucceeded, rounds)
	}
	for i, finding := range findings {
		if i == 3 {
			t.Logf("... and %d more rounds like these", len(findings)-i)
			break
		}
		t.Error(finding)
	}
}

func TestBranch_CreateWithDataRefusesADeletedParent(t *testing.T) {
	db := setupTestDB(t)
	f := newSnapshotFixture(t, db)
	const project = "deleted-parent-supplied"
	main, err := f.branches.CreateBranch(project, "main", "")
	require.NoError(t, err)
	parent, err := f.branches.CreateBranch(project, "parent", main.ID)
	require.NoError(t, err)
	require.NoError(t, f.branches.DeleteBranchByID(parent.ID))

	child := &wal.Branch{ProjectID: project, Name: "child", ParentID: parent.ID, BaseLSN: parent.HeadLSN, HeadLSN: parent.HeadLSN}
	err = f.branches.CreateBranchWithData(child)
	require.Error(t, err, "a supplied child must not revive ancestry whose history may be reclaimed")
	require.Zero(t, createBranchEntries(t, db, project, child.Name), "a refused child has no creation record")
	_, err = f.branches.GetBranch(project, child.Name)
	require.Error(t, err)
}

func TestBranch_ParentStatesForBothCreateEntryPoints(t *testing.T) {
	ctx := context.Background()
	for _, supplied := range []bool{false, true} {
		for _, state := range []string{"parentless", "missing", "deleted", "live"} {
			t.Run(fmt.Sprintf("supplied=%t/%s", supplied, state), func(t *testing.T) {
				db := setupTestDB(t)
				f := newSnapshotFixture(t, db)
				const project = "parent-create-inputs"
				main, err := f.branches.CreateBranch(project, "main", "")
				require.NoError(t, err)
				parent := &wal.Branch{ID: "missing", ProjectID: project}
				if state == "parentless" {
					parent.ID = ""
				}
				if state != "missing" && state != "parentless" {
					parent, err = f.branches.CreateBranch(project, "parent", main.ID)
					require.NoError(t, err)
					if state == "deleted" {
						require.NoError(t, f.branches.DeleteBranchByID(parent.ID))
					} else {
						_, err = db.Collection("wal_branches").UpdateOne(ctx, bson.M{"_id": parent.ID}, bson.M{"$set": bson.M{"existing_note": "keep"}})
						require.NoError(t, err)
					}
				}
				child := &wal.Branch{ProjectID: project, Name: "child", ParentID: parent.ID, BaseLSN: parent.HeadLSN, HeadLSN: parent.HeadLSN}
				if supplied {
					err = f.branches.CreateBranchWithData(child)
				} else {
					child, err = f.branches.CreateBranch(project, "child", parent.ID)
				}
				if state == "parentless" {
					require.NoError(t, err)
					require.Empty(t, child.ParentID)
					_, err = f.branches.GetBranchByID(child.ID)
					require.NoError(t, err)
					return
				}
				if state != "live" {
					require.Error(t, err)
					require.Zero(t, createBranchEntries(t, db, project, "child"))
					_, err = f.branches.GetBranch(project, "child")
					require.ErrorIs(t, err, branchwal.ErrBranchNotFound)
					return
				}
				require.NoError(t, err)
				require.Equal(t, parent.HeadLSN, child.HeadLSN)
				require.Equal(t, parent.HeadLSN, child.BaseLSN)
				stored, err := f.branches.GetBranchByID(parent.ID)
				require.NoError(t, err)
				require.Equal(t, parent.HeadLSN, stored.HeadLSN)
				require.Equal(t, parent.MutationVersion, stored.MutationVersion)
				var metadata bson.M
				require.NoError(t, db.Collection("wal_branches").FindOne(ctx, bson.M{"_id": parent.ID}).Decode(&metadata))
				require.Equal(t, "keep", metadata["existing_note"])
				require.EqualValues(t, 1, metadata["child_fence"], "a legacy parent without the counter is accepted")
			})
		}
	}
}

func TestBranch_DeleteRechecksChildrenCreatedByItsGuard(t *testing.T) {
	for _, supplied := range []bool{false, true} {
		t.Run(fmt.Sprintf("supplied=%t", supplied), func(t *testing.T) {
			db := setupTestDB(t)
			f := newSnapshotFixture(t, db)
			const project = "guard-created-child"
			main, err := f.branches.CreateBranch(project, "main", "")
			require.NoError(t, err)
			parent, err := f.branches.CreateBranch(project, "parent", main.ID)
			require.NoError(t, err)
			guardCalls, hookCalls := 0, 0
			f.branches.SetDeleteHook(func(string) { hookCalls++ })
			f.branches.SetDeleteGuard(func(string) error {
				guardCalls++
				if supplied {
					return f.branches.CreateBranchWithData(&wal.Branch{ProjectID: project, Name: "child", ParentID: parent.ID, BaseLSN: parent.HeadLSN, HeadLSN: parent.HeadLSN})
				}
				_, err := f.branches.CreateBranch(project, "child", parent.ID)
				return err
			})
			err = f.branches.DeleteBranchByID(parent.ID)
			require.ErrorContains(t, err, "active children")
			require.Equal(t, 1, guardCalls, "callbacks run outside the retried deletion transaction")
			require.Zero(t, hookCalls, "refusal must not trigger reclamation")
			_, err = f.branches.GetBranchByID(parent.ID)
			require.NoError(t, err)
			deletes, err := db.Collection("wal_log").CountDocuments(context.Background(), bson.M{"operation": wal.OpDeleteBranch, "branch_id": parent.ID})
			require.NoError(t, err)
			require.Zero(t, deletes)
		})
	}
}

func TestBranch_DeleteWALFailureKeepsParentLive(t *testing.T) {
	db := setupTestDB(t)
	f := newSnapshotFixture(t, db)
	const project = "delete-append-failure"
	main, err := f.branches.CreateBranch(project, "main", "")
	require.NoError(t, err)
	parent, err := f.branches.CreateBranch(project, "parent", main.ID)
	require.NoError(t, err)
	hookCalls := 0
	f.branches.SetDeleteHook(func(string) { hookCalls++ })
	require.NoError(t, db.RunCommand(context.Background(), bson.D{
		{Key: "collMod", Value: "wal_log"},
		{Key: "validator", Value: bson.M{"operation": bson.M{"$ne": wal.OpDeleteBranch}}},
	}).Err())
	err = f.branches.DeleteBranchByID(parent.ID)
	require.ErrorContains(t, err, "failed to append WAL entry")
	_, err = f.branches.GetBranchByID(parent.ID)
	require.NoError(t, err, "an unsuccessful deletion keeps the parent live")
	require.Zero(t, hookCalls)
}
