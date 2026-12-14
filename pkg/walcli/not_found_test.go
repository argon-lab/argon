package walcli

import (
	"context"
	"testing"

	branchwal "github.com/argon-lab/argon/v2/internal/branch/wal"
	"github.com/argon-lab/argon/v2/internal/merge"
	projectwal "github.com/argon-lab/argon/v2/internal/project/wal"
	"github.com/argon-lab/argon/v2/internal/wal"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

// The lookups behind "argon checkout" and "argon merge apply" (#288): a
// missing branch, project or merge plan reads as one sentence, without the
// driver's "no documents" or "not found" twice, and errors.Is still matches.
func TestLookupsThatFindNothingReadAsOneSentence(t *testing.T) {
	ctx := context.Background()
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock).ShareClient(true))
	db := mt.Client.Database("metadata")
	// Branch index creation, then an index list without the legacy index.
	mt.AddMockResponses(
		mtest.CreateSuccessResponse(),
		mtest.CreateCursorResponse(0, "metadata.wal_branches", mtest.FirstBatch),
	)
	branches, err := branchwal.NewBranchService(db, nil)
	require.NoError(t, err)
	mt.AddMockResponses(mtest.CreateSuccessResponse()) // project index creation
	projects, err := projectwal.NewProjectService(db, nil, branches)
	require.NoError(t, err)
	s := &Services{Projects: projects, Branches: branches, Merge: merge.NewService(db, nil, nil, nil, mt.Client)}

	demo := mtest.CreateCursorResponse(0, "metadata.wal_projects", mtest.FirstBatch,
		bson.D{{Key: "_id", Value: "p1"}, {Key: "name", Value: "demo"}})
	noBranch := mtest.CreateCursorResponse(0, "metadata.wal_branches", mtest.FirstBatch)
	mt.AddMockResponses(demo, noBranch)
	_, err = s.ResolveBranch("demo", "nosuch")
	require.EqualError(t, err, `branch "nosuch" not found`)
	require.ErrorIs(t, err, wal.ErrBranchNotFound)

	mt.AddMockResponses(mtest.CreateCursorResponse(0, "metadata.wal_projects", mtest.FirstBatch))
	_, err = s.ResolveBranch("nosuch", "main")
	require.EqualError(t, err, `project "nosuch" not found`)
	require.ErrorIs(t, err, wal.ErrProjectNotFound)

	noPlan := mtest.CreateCursorResponse(0, "metadata.wal_merge_plans", mtest.FirstBatch)
	mt.AddMockResponses(noPlan, noPlan)
	_, err = s.Merge.GetPlan(ctx, primitive.NilObjectID)
	require.EqualError(t, err, "merge plan 000000000000000000000000 not found")
	require.ErrorIs(t, err, mongo.ErrNoDocuments)
	// REST answers 404 for an undo by this plan through ErrMergePlanNotFound.
	_, err = s.MergePlanTarget(ctx, primitive.NilObjectID.Hex())
	require.ErrorIs(t, err, ErrMergePlanNotFound)
}
