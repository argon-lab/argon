package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

type historyReply struct {
	Entries []struct {
		LSN        int64     `json:"lsn"`
		Actor      string    `json:"actor"`
		Collection string    `json:"collection"`
		Operation  string    `json:"operation"`
		DocumentID string    `json:"document_id"`
		Timestamp  time.Time `json:"timestamp"`
	} `json:"entries"`
	HasMore bool `json:"has_more"`
}

// An agent that wrote through a sandbox lists the LSNs, newest first, and
// hands the oldest to argon_undo.
func TestHistoryFeedsUndo(t *testing.T) {
	tool := listedTools(t, newBareServer())["argon_history"]
	require.NotNil(t, tool, "argon_history is listed")
	assert.ElementsMatch(t, []any{"project", "branch"}, tool["inputSchema"].(map[string]any)["required"])
	assert.Equal(t, true, tool["annotations"].(map[string]any)["readOnlyHint"])
	assert.NotNil(t, listedTools(t, newBareServer(ReadOnly()))["argon_history"], "it is read-only")
	assert.Contains(t, listedTools(t, newBareServer())["argon_undo"]["description"], "argon_history")

	e := newEngine(t)
	t.Setenv("MONGODB_URI", replicaSet)
	c := serve(t, func(in io.Reader, out io.Writer) *Server { return NewLazy(e.connect, in, out) })
	text, failed := c.tool("argon_project_list", map[string]any{})
	require.False(t, failed, text)
	services := e.services.Load()
	require.NotNil(t, services)
	project, err := services.Projects.CreateProject("shop")
	require.NoError(t, err)
	text, failed = c.tool("argon_sandbox_create", map[string]any{"project": "shop", "name": "run-1"})
	require.False(t, failed, text)
	branch, err := services.Branches.GetBranch(project.ID, "run-1")
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	orders := services.Client.Database(branch.PhysicalDB).Collection("orders")
	for _, id := range []string{"a", "b", "c"} {
		_, err = orders.InsertOne(ctx, bson.M{"_id": id, "status": "new"})
		require.NoError(t, err)
	}

	history := func(args map[string]any) (historyReply, string, bool) {
		t.Helper()
		args["project"], args["branch"] = "shop", "run-1"
		text, failed := c.tool("argon_history", args)
		var reply historyReply
		if !failed {
			require.NoError(t, json.Unmarshal([]byte(text), &reply), text)
		}
		return reply, text, failed
	}
	var reply historyReply
	require.Eventually(t, func() bool {
		var failed bool
		reply, _, failed = history(map[string]any{"collection": "orders"})
		return !failed && len(reply.Entries) == 3
	}, 15*time.Second, 20*time.Millisecond, "the three writes are captured")
	require.False(t, reply.HasMore)
	assert.Greater(t, reply.Entries[0].LSN, reply.Entries[1].LSN, "newest first")
	assert.Greater(t, reply.Entries[1].LSN, reply.Entries[2].LSN)
	for _, entry := range reply.Entries {
		assert.Equal(t, "orders", entry.Collection)
		assert.NotEmpty(t, entry.Operation)
		assert.NotEmpty(t, entry.DocumentID)
		assert.False(t, entry.Timestamp.IsZero())
	}
	oldest := reply.Entries[2].LSN

	page, _, failed := history(map[string]any{"limit": 2})
	require.False(t, failed)
	assert.Len(t, page.Entries, 2)
	assert.True(t, page.HasMore)
	ranged, _, failed := history(map[string]any{"from_lsn": oldest + 1, "to_lsn": reply.Entries[0].LSN - 1})
	require.False(t, failed)
	assert.Len(t, ranged.Entries, 1)
	other, _, failed := history(map[string]any{"collection": "nothing"})
	require.False(t, failed)
	assert.Empty(t, other.Entries)
	actorName := reply.Entries[0].Actor
	byActor, _, failed := history(map[string]any{"actor": actorName})
	require.False(t, failed)
	assert.Len(t, byActor.Entries, 3, "the real actor owns all three writes")
	noActor, _, failed := history(map[string]any{"actor": "nobody-" + actorName})
	require.False(t, failed)
	assert.Empty(t, noActor.Entries)

	for name, args := range map[string]map[string]any{
		"limit string":   {"limit": "ten"},
		"limit zero":     {"limit": 0},
		"limit negative": {"limit": -3},
		"from negative":  {"from_lsn": -1},
		"to negative":    {"to_lsn": -1},
		"from after to":  {"from_lsn": 10, "to_lsn": 5},
		"actor number":   {"actor": 7},
	} {
		_, text, failed = history(args)
		assert.True(t, failed, name+": "+text)
	}
	_, text, _ = history(map[string]any{"limit": 0})
	assert.Contains(t, text, "limit must be at least 1")
	_, text, _ = history(map[string]any{"from_lsn": 10, "to_lsn": 5})
	assert.Contains(t, text, "from_lsn must not be greater than to_lsn")
	text, failed = c.tool("argon_history", map[string]any{"project": "shop", "branch": "missing"})
	assert.True(t, failed, text)
	assert.Contains(t, text, "not found")

	text, failed = c.tool("argon_undo", map[string]any{
		"project": "shop", "branch": "run-1", "from_lsn": float64(oldest), "dry_run": true,
	})
	require.False(t, failed, text)
	assert.Contains(t, text, "3 document(s) to revert", text)
}
