package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

// After capture degrades, argon_time_travel_query still reads an explicit lsn
// at or below the recorded head, and still refuses a read without lsn (#334).
func TestTimeTravelQueryReadsRecordedLSNAfterCaptureDegrades(t *testing.T) {
	e := newEngine(t)
	t.Setenv("MONGODB_URI", replicaSet)
	c := serve(t, func(in io.Reader, out io.Writer) *Server { return NewLazy(e.connect, in, out) })
	text, failed := c.tool("argon_project_list", map[string]any{})
	require.False(t, failed, text)
	services := e.services.Load()
	require.NotNil(t, services)
	project, err := services.Projects.CreateProject("shop334")
	require.NoError(t, err)
	text, failed = c.tool("argon_sandbox_create", map[string]any{"project": "shop334", "name": "run-1"})
	require.False(t, failed, text)
	branch, err := services.Branches.GetBranch(project.ID, "run-1")
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	physical := services.Client.Database(branch.PhysicalDB)
	for _, collection := range []string{"users", "tmp"} {
		require.NoError(t, physical.CreateCollection(ctx, collection))
		require.NoError(t, physical.RunCommand(ctx, bson.D{
			{Key: "collMod", Value: collection},
			{Key: "changeStreamPreAndPostImages", Value: bson.M{"enabled": true}},
		}).Err())
	}
	for i := 0; i < 5; i++ {
		_, err := physical.Collection("users").InsertOne(ctx, bson.M{"_id": i})
		require.NoError(t, err)
	}
	_, err = physical.Collection("tmp").InsertOne(ctx, bson.M{"_id": 1})
	require.NoError(t, err)

	query := func(args map[string]any) (timeTravelReply, string, bool) {
		t.Helper()
		args["project"] = "shop334"
		args["branch"] = "run-1"
		args["collection"] = "users"
		text, failed := c.tool("argon_time_travel_query", args)
		var reply timeTravelReply
		if !failed {
			require.NoError(t, json.Unmarshal([]byte(text), &reply), text)
		}
		return reply, text, failed
	}
	var before timeTravelReply
	require.Eventually(t, func() bool {
		reply, _, failed := query(map[string]any{})
		before = reply
		return !failed && reply.Total == 5
	}, 20*time.Second, 50*time.Millisecond)
	head := before.LSN

	require.NoError(t, physical.Collection("tmp").Drop(ctx))
	require.Eventually(t, func() bool {
		_, _, failed := query(map[string]any{})
		return failed
	}, 20*time.Second, 100*time.Millisecond, "capture should degrade after the drop")

	reply, text, failed := query(map[string]any{"lsn": head - 3})
	require.False(t, failed, text)
	require.Equal(t, 3, reply.Total, text)
	require.Equal(t, head-3, reply.LSN)

	reply, text, failed = query(map[string]any{"lsn": head})
	require.False(t, failed, text)
	require.Equal(t, 5, reply.Total, text)

	_, text, failed = query(map[string]any{})
	require.True(t, failed, text)
	require.Contains(t, text, "branch history is incomplete")
	require.True(t, strings.Contains(text, "can still be read and forked"), text)

	_, text, failed = query(map[string]any{"lsn": head + 1})
	require.True(t, failed, text)
	require.Contains(t, text, "can still be read and forked")
}
