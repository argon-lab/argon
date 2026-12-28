package wal_test

import (
	"testing"

	"github.com/argon-lab/argon/v2/internal/ingest"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// A view holds no documents, so creating, changing or dropping one leaves
// nothing out of the branch's history.
func TestCapture_ViewsDoNotStopCapture(t *testing.T) {
	f := newIngestFixture(t, "capture-views")
	ctx := captureContext(t)
	users := f.physical.Collection("users")
	write := func(id string) {
		t.Helper()
		_, err := users.InsertOne(ctx, bson.M{"_id": id})
		require.NoError(t, err)
	}
	createView := func(name string) {
		t.Helper()
		require.NoError(t, f.physical.CreateView(ctx, name, "users", mongo.Pipeline{}))
	}

	// Created before anything watches: capture finds the view when it starts.
	createView("early")
	write("a")
	require.NoError(t, f.ingest.Start(ctx, f.branchID))
	require.NoError(t, f.ingest.Drain(ctx, f.branchID))

	// Created, changed and dropped while capture runs.
	createView("active")
	write("b")
	require.NoError(t, f.physical.RunCommand(ctx, bson.D{
		{Key: "collMod", Value: "active"}, {Key: "viewOn", Value: "users"},
		{Key: "pipeline", Value: bson.A{bson.M{"$match": bson.M{"n": 1}}}},
	}).Err())
	write("c")
	require.NoError(t, f.physical.Collection("active").Drop(ctx))
	write("d")
	require.NoError(t, f.ingest.Drain(ctx, f.branchID))
	require.NoError(t, f.ingest.Stop(ctx, f.branchID))

	// Dropped while nothing watches.
	require.NoError(t, f.physical.Collection("early").Drop(ctx))
	write("e")
	require.NoError(t, f.ingest.Start(ctx, f.branchID))
	require.NoError(t, f.ingest.Drain(ctx, f.branchID))

	branch, err := f.branches.GetBranchByID(f.branchID)
	require.NoError(t, err)
	state, err := f.matFull.MaterializeCollection(branch, "users")
	require.NoError(t, err)
	require.Len(t, state, 6, "the seed and all five writes")
	collections, err := f.matFull.CollectionsAtLSN(branch, branch.HeadLSN)
	require.NoError(t, err)
	require.Equal(t, []string{"users"}, collections, "views are not recorded")

	// A collection that takes a dropped view's name is a collection again.
	_, err = f.physical.Collection("active").InsertOne(ctx, bson.M{"_id": 1})
	require.NoError(t, err)
	require.NoError(t, f.ingest.Drain(ctx, f.branchID))
	require.NoError(t, f.physical.Collection("active").Drop(ctx))
	require.ErrorContains(t, f.ingest.Drain(ctx, f.branchID), "drop on active is not captured")
}

// Only views are exempt: a dropped collection is still reported, even one that
// never held a document.
func TestCapture_DroppedEmptyCollectionIsReported(t *testing.T) {
	f := newIngestFixture(t, "capture-empty-drop")
	ctx := captureContext(t)
	require.NoError(t, f.physical.CreateCollection(ctx, "empty"))
	require.NoError(t, f.physical.Collection("empty").Drop(ctx))
	require.ErrorContains(t, f.ingest.Drain(ctx, f.branchID), "drop on empty is not captured")
}

func TestCapture_TimeSeriesCollectionIsRefusedByName(t *testing.T) {
	const want = "time-series collection readings is not supported in a branch"
	create := func(t *testing.T, f *ingestFixture) {
		t.Helper()
		require.NoError(t, f.physical.CreateCollection(t.Context(), "readings",
			options.CreateCollection().SetTimeSeriesOptions(options.TimeSeries().SetTimeField("at"))))
	}
	t.Run("while capture runs", func(t *testing.T) {
		f := newIngestFixture(t, "capture-timeseries-live")
		ctx := captureContext(t)
		require.NoError(t, f.ingest.Start(ctx, f.branchID))
		create(t, f)
		err := f.ingest.Drain(ctx, f.branchID)
		require.ErrorContains(t, err, want)
		var gap *ingest.CaptureError
		require.ErrorAs(t, err, &gap)
	})
	t.Run("before capture starts", func(t *testing.T) {
		f := newIngestFixture(t, "capture-timeseries-early")
		create(t, f)
		require.ErrorContains(t, f.ingest.Drain(captureContext(t), f.branchID), want)
	})
}
