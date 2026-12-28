package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

type timeTravelReply struct {
	LSN        int64             `json:"lsn"`
	Collection string            `json:"collection"`
	Total      int               `json:"total"`
	Documents  []json.RawMessage `json:"documents"`
}

// An agent asking "what did this look like before my change" gets the old
// document back, through the services behind the REST time-travel query.
func TestTimeTravelQuery(t *testing.T) {
	tool := listedTools(t, newBareServer())["argon_time_travel_query"]
	require.NotNil(t, tool, "argon_time_travel_query is listed")
	assert.ElementsMatch(t, []any{"project", "collection"}, tool["inputSchema"].(map[string]any)["required"])
	assert.Equal(t, true, tool["annotations"].(map[string]any)["readOnlyHint"])
	assert.NotNil(t, listedTools(t, newBareServer(ReadOnly()))["argon_time_travel_query"], "it is read-only")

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
	oid := primitive.NewObjectID()
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	_, err = orders.InsertOne(ctx, bson.M{"_id": oid, "status": "new", "at": primitive.NewDateTimeFromTime(created)})
	require.NoError(t, err)

	query := func(args map[string]any) (timeTravelReply, string, bool) {
		t.Helper()
		for key, value := range map[string]string{"project": "shop", "branch": "run-1", "collection": "orders"} {
			if _, ok := args[key]; !ok {
				args[key] = value
			}
		}
		text, failed := c.tool("argon_time_travel_query", args)
		var reply timeTravelReply
		if !failed {
			require.NoError(t, json.Unmarshal([]byte(text), &reply), text)
		}
		return reply, text, failed
	}
	headLSN := func(captured int) int64 {
		t.Helper()
		var lsn int64
		require.Eventually(t, func() bool {
			reply, _, failed := query(map[string]any{})
			lsn = reply.LSN
			return !failed && reply.Total == captured
		}, 15*time.Second, 20*time.Millisecond)
		return lsn
	}
	before := headLSN(1)

	_, err = orders.UpdateOne(ctx, bson.M{"_id": oid}, bson.M{"$set": bson.M{"status": "shipped"}})
	require.NoError(t, err)
	var after int64
	require.Eventually(t, func() bool {
		reply, _, failed := query(map[string]any{})
		after = reply.LSN
		return !failed && after > before
	}, 15*time.Second, 20*time.Millisecond, "the update is captured")

	status := func(reply timeTravelReply) string {
		t.Helper()
		require.Len(t, reply.Documents, 1)
		var doc struct {
			Status string `json:"status"`
		}
		require.NoError(t, json.Unmarshal(reply.Documents[0], &doc))
		return doc.Status
	}
	old, text, failed := query(map[string]any{"lsn": before})
	require.False(t, failed, text)
	assert.Equal(t, "new", status(old), "at the LSN before the update")
	assert.Equal(t, before, old.LSN)
	head, text, failed := query(map[string]any{})
	require.False(t, failed, text)
	assert.Equal(t, "shipped", status(head), "at the head")
	assert.Equal(t, after, head.LSN)
	assert.Equal(t, "orders", head.Collection)
	assert.Equal(t, 1, head.Total)
	explicit, text, failed := query(map[string]any{"lsn": float64(after), "skip": nil, "limit": nil})
	require.False(t, failed, text)
	assert.Equal(t, "shipped", status(explicit), "null counts as absent")

	// ObjectIds and dates come back as relaxed Extended JSON.
	var doc map[string]any
	require.NoError(t, json.Unmarshal(head.Documents[0], &doc))
	assert.Equal(t, map[string]any{"$oid": oid.Hex()}, doc["_id"])
	assert.Equal(t, map[string]any{"$date": "2026-01-02T03:04:05Z"}, doc["at"])

	// Paging: a default of 50 and the bounds REST has.
	var docs []any
	for i := 0; i < 600; i++ {
		docs = append(docs, bson.M{"_id": fmt.Sprintf("d%04d", i)})
	}
	_, err = services.Client.Database(branch.PhysicalDB).Collection("items").InsertMany(ctx, docs)
	require.NoError(t, err)
	page := func(args map[string]any) timeTravelReply {
		t.Helper()
		args["project"], args["branch"], args["collection"] = "shop", "run-1", "items"
		var reply timeTravelReply
		require.Eventually(t, func() bool {
			text, failed := c.tool("argon_time_travel_query", args)
			if failed || json.Unmarshal([]byte(text), &reply) != nil {
				return false
			}
			return reply.Total == 600
		}, 20*time.Second, 50*time.Millisecond)
		return reply
	}
	assert.Len(t, page(map[string]any{}).Documents, 50, "default limit")
	assert.Len(t, page(map[string]any{"limit": 1}).Documents, 1)
	assert.Len(t, page(map[string]any{"limit": 500}).Documents, 500)
	for _, args := range []map[string]any{{"limit": 0}, {"limit": -1}, {"limit": 501}} {
		_, text, failed := query(args)
		assert.True(t, failed, "%v: %s", args, text)
		assert.Contains(t, text, "limit must be between 1 and 500")
	}
	_, text, failed = query(map[string]any{"skip": -1})
	assert.True(t, failed, text)
	assert.Contains(t, text, "skip must be at least 0")
	last := page(map[string]any{"skip": 590, "limit": 50})
	assert.Len(t, last.Documents, 10)
	assert.JSONEq(t, `{"_id":"d0599"}`, string(last.Documents[9]))
	assert.Empty(t, page(map[string]any{"skip": 9999}).Documents)

	// Invalid arguments and errors the REST endpoint also reports.
	for _, args := range []map[string]any{
		{"lsn": "5"}, {"lsn": 1.5}, {"skip": "x"}, {"limit": true},
	} {
		_, text, failed := query(args)
		assert.True(t, failed, "%v: %s", args, text)
		assert.Contains(t, text, "invalid ")
	}
	_, text, failed = query(map[string]any{"lsn": after + 1000})
	require.True(t, failed)
	assert.Contains(t, text, fmt.Sprintf("target LSN %d is beyond branch HEAD", after+1000))
	_, text, failed = query(map[string]any{"lsn": -1})
	require.True(t, failed)
	assert.Contains(t, text, "invalid LSN: -1")
	// Like REST, the LSN is checked before skip and limit.
	_, text, failed = query(map[string]any{"lsn": -1, "skip": "x", "limit": true})
	require.True(t, failed)
	assert.Contains(t, text, "invalid LSN: -1")
	_, text, failed = query(map[string]any{"lsn": after + 1000, "skip": "x"})
	require.True(t, failed)
	assert.Contains(t, text, "beyond branch HEAD")
	_, text, failed = query(map[string]any{"skip": "x", "limit": true})
	require.True(t, failed)
	assert.Contains(t, text, "invalid skip")

	// Omitting branch reads main.
	mainBranch, err := services.Branches.GetBranch(project.ID, "main")
	require.NoError(t, err)
	viaDefault, text, failed := query(map[string]any{"branch": nil})
	require.False(t, failed, text)
	viaMain, text, failed := query(map[string]any{"branch": "main"})
	require.False(t, failed, text)
	assert.Equal(t, mainBranch.HeadLSN, viaDefault.LSN, "the default branch is main")
	assert.Equal(t, viaMain, viaDefault)
	assert.Equal(t, 0, viaDefault.Total, "main does not see run-1's order")

	text, failed = c.tool("argon_time_travel_query", map[string]any{"project": "shop", "branch": "run-1"})
	require.True(t, failed)
	assert.Equal(t, "collection is required", text)
	text, failed = c.tool("argon_time_travel_query", map[string]any{"project": "shop", "branch": "nope", "collection": "orders"})
	require.True(t, failed)
	assert.Equal(t, `branch "nope" not found`, text, "the message REST gives for an unknown branch")
	text, failed = c.tool("argon_time_travel_query", map[string]any{"project": "nope", "collection": "orders"})
	require.True(t, failed)
	assert.Equal(t, `project "nope" not found`, text)
	empty, text, failed := query(map[string]any{"collection": "none"})
	require.False(t, failed, text)
	assert.Equal(t, "none", empty.Collection)
	assert.NotNil(t, empty.Documents)
	assert.Empty(t, empty.Documents)
	assert.Equal(t, 0, empty.Total)
}

// The tool runs the capture barrier before it reads, so a write through the
// sandbox is in the very next answer, with no retry.
func TestTimeTravelQueryReadsItsOwnWrites(t *testing.T) {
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
	orders := services.Client.Database(branch.PhysicalDB).Collection("orders")
	for i := 1; i <= 5; i++ {
		_, err = orders.InsertOne(t.Context(), bson.M{"_id": fmt.Sprintf("o%d", i)})
		require.NoError(t, err)
		text, failed := c.tool("argon_time_travel_query", map[string]any{"project": "shop", "branch": "run-1", "collection": "orders"})
		require.False(t, failed, text)
		var reply timeTravelReply
		require.NoError(t, json.Unmarshal([]byte(text), &reply), text)
		require.Equal(t, i, reply.Total, "insert %d is in the next read", i)
	}
}

// Documents come back with their keys sorted at every level, so the same read
// gives the same bytes, and an int64 above 2^53 keeps all its digits.
func TestTimeTravelQueryDocumentsAreDeterministic(t *testing.T) {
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
	orders := services.Client.Database(branch.PhysicalDB).Collection("orders")
	_, err = orders.InsertOne(t.Context(), bson.M{
		"_id": "o1", "zeta": "z", "alpha": "a", "mid": int32(3), "big": int64(9007199254740993),
		"note": "<b>&", "nested": bson.M{"y": 1, "x": 2, "b": bson.M{"q": 1, "p": 2}, "a": 3},
	})
	require.NoError(t, err)

	read := func() string {
		t.Helper()
		text, failed := c.tool("argon_time_travel_query", map[string]any{"project": "shop", "branch": "run-1", "collection": "orders"})
		require.False(t, failed, text)
		var reply timeTravelReply
		require.NoError(t, json.Unmarshal([]byte(text), &reply), text)
		require.Len(t, reply.Documents, 1)
		return string(reply.Documents[0])
	}
	first := read()
	for i := 0; i < 10; i++ {
		require.Equal(t, first, read(), "read %d", i)
	}
	require.Contains(t, first, `9007199254740993`)
	want := `{"_id":"o1","alpha":"a","big":9007199254740993,"mid":3,` +
		`"nested":{"a":3,"b":{"p":2,"q":1},"x":2,"y":1},"note":"\u003cb\u003e\u0026","zeta":"z"}`
	require.Equal(t, want, first)
	// Keys appear in sorted order in the text itself.
	last := -1
	for _, k := range []string{`"_id"`, `"alpha"`, `"big"`, `"mid"`, `"nested"`, `"note"`, `"zeta"`} {
		idx := strings.Index(first, k)
		require.Greater(t, idx, last, "%s in order in %s", k, first)
		last = idx
	}
}
