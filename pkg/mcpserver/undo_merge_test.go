package mcpserver

import (
	"io"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

// An agent that just applied a merge backs it out by the plan's ID, without
// working out the merge's LSN range. The rules match REST and the CLI.
func TestUndoByMergePlanID(t *testing.T) {
	tool := listedTools(t, newBareServer())["argon_undo"]
	require.NotNil(t, tool)
	assert.ElementsMatch(t, []interface{}{"project", "branch"}, tool["inputSchema"].(map[string]any)["required"])
	assert.Contains(t, tool["inputSchema"].(map[string]any)["properties"], "merge_plan_id")

	e := newEngine(t)
	t.Setenv("MONGODB_URI", replicaSet)
	c := serve(t, func(in io.Reader, out io.Writer) *Server { return NewLazy(e.connect, in, out) })
	// The first call connects (MONGODB_URI is set) and fails because project
	// "shop" does not exist yet.
	_, failed := c.tool("argon_branch_list", map[string]any{"project": "shop"})
	require.True(t, failed)
	services := e.services.Load()
	require.NotNil(t, services)
	project, err := services.Projects.CreateProject("shop")
	require.NoError(t, err)

	mainWriter, err := services.WriterFor("shop", "main")
	require.NoError(t, err)
	_, err = mainWriter.Put(t.Context(), "docs", bson.M{"_id": "keep", "v": int32(1)})
	require.NoError(t, err)

	main, err := services.Branches.GetBranch(project.ID, "main")
	require.NoError(t, err)
	_, err = services.Branches.CreateBranch(project.ID, "run-1", main.ID)
	require.NoError(t, err)
	sandboxWriter, err := services.WriterFor("shop", "run-1")
	require.NoError(t, err)
	_, err = sandboxWriter.Put(t.Context(), "docs", bson.M{"_id": "keep", "v": int32(2)})
	require.NoError(t, err)
	_, err = sandboxWriter.Put(t.Context(), "docs", bson.M{"_id": "added", "v": int32(3)})
	require.NoError(t, err)

	materialize := func() map[string]bson.M {
		main, err := services.Branches.GetBranch(project.ID, "main")
		require.NoError(t, err)
		state, err := services.Materializer.MaterializeCollection(main, "docs")
		require.NoError(t, err)
		out := map[string]bson.M{}
		for id, doc := range state {
			out[id] = doc
		}
		return out
	}
	before := materialize()
	require.Len(t, before, 1)

	text, failed := c.tool("argon_merge_preview", map[string]any{"project": "shop", "branch": "run-1"})
	require.False(t, failed, text)
	// argon_merge_preview prints "Merge plan <id> (<source> into <target>): ...".
	match := regexp.MustCompile(`Merge plan ([0-9a-f]{24}) \(`).FindStringSubmatch(text)
	require.Len(t, match, 2, text)
	planID := match[1]
	text, failed = c.tool("argon_merge_apply", map[string]any{"plan_id": planID})
	require.False(t, failed, text)
	require.Len(t, materialize(), 2, "the merge landed on main")

	// A write to main after the merge, to a document the merge did not touch.
	_, err = mainWriter.Put(t.Context(), "docs", bson.M{"_id": "later", "v": int32(4)})
	require.NoError(t, err)
	afterMerge := materialize()
	require.Len(t, afterMerge, 3)

	// Dry run previews without changing main.
	text, failed = c.tool("argon_undo", map[string]any{"project": "shop", "branch": "main", "merge_plan_id": planID, "dry_run": true})
	require.False(t, failed, text)
	assert.Contains(t, text, "2 document(s) to revert")
	assert.Contains(t, text, "Dry run")
	assert.Equal(t, afterMerge, materialize())

	// The combinations REST refuses are refused with the same text.
	const combined = "merge_plan_id selects the merge's own changes; it cannot be combined with from_lsn, to_lsn or actor"
	for _, extra := range []map[string]any{{"from_lsn": 1}, {"to_lsn": 5}, {"actor": "a"}} {
		args := map[string]any{"project": "shop", "branch": "main", "merge_plan_id": planID}
		for k, v := range extra {
			args[k] = v
		}
		text, failed = c.tool("argon_undo", args)
		assert.True(t, failed)
		assert.Contains(t, text, combined)
	}
	text, failed = c.tool("argon_undo", map[string]any{"project": "shop", "branch": "main"})
	assert.True(t, failed)
	assert.Contains(t, text, "from_lsn (or merge_plan_id) is required")

	// A wrongly typed argument is an error, never an undo of something else.
	assertRefused(t, c, materialize, map[string]any{"project": "shop", "branch": "main", "merge_plan_id": planID}, afterMerge)

	// A plan that does not exist is refused.
	text, failed = c.tool("argon_undo", map[string]any{"project": "shop", "branch": "main", "merge_plan_id": "000000000000000000000000"})
	assert.True(t, failed, text)
	assert.Contains(t, text, "not found")
	assert.Equal(t, afterMerge, materialize(), "refused calls change nothing")

	text, failed = c.tool("argon_undo", map[string]any{"project": "shop", "branch": "main", "merge_plan_id": planID})
	require.False(t, failed, text)
	assert.Contains(t, text, "Done:")
	want := map[string]bson.M{"keep": before["keep"], "later": afterMerge["later"]}
	assert.Equal(t, want, materialize(), "the merge is reverted and the write made after it stays")
}

// The plain LSN-range form of argon_undo keeps working alongside merge_plan_id.
func TestUndoByLSNRange(t *testing.T) {
	e := newEngine(t)
	t.Setenv("MONGODB_URI", replicaSet)
	c := serve(t, func(in io.Reader, out io.Writer) *Server { return NewLazy(e.connect, in, out) })
	_, failed := c.tool("argon_branch_list", map[string]any{"project": "shop"})
	require.True(t, failed)
	services := e.services.Load()
	require.NotNil(t, services)
	project, err := services.Projects.CreateProject("shop")
	require.NoError(t, err)

	w, err := services.WriterFor("shop", "main")
	require.NoError(t, err)
	_, err = w.Put(t.Context(), "docs", bson.M{"_id": "keep", "v": int32(1)})
	require.NoError(t, err)
	fromLSN, err := w.Put(t.Context(), "docs", bson.M{"_id": "keep", "v": int32(2)})
	require.NoError(t, err)
	_, err = w.Put(t.Context(), "docs", bson.M{"_id": "added", "v": int32(3)})
	require.NoError(t, err)

	materialize := func() map[string]bson.M {
		main, err := services.Branches.GetBranch(project.ID, "main")
		require.NoError(t, err)
		state, err := services.Materializer.MaterializeCollection(main, "docs")
		require.NoError(t, err)
		out := map[string]bson.M{}
		for id, doc := range state {
			out[id] = doc
		}
		return out
	}
	after := materialize()
	require.Len(t, after, 2)

	args := map[string]any{"project": "shop", "branch": "main", "from_lsn": fromLSN}
	args["dry_run"] = true
	text, failed := c.tool("argon_undo", args)
	require.False(t, failed, text)
	assert.Contains(t, text, "Dry run")
	assert.Equal(t, after, materialize())

	// Malformed arguments fail the call and change nothing.
	delete(args, "dry_run")
	assertRefused(t, c, materialize, args, after)

	args["dry_run"] = false
	text, failed = c.tool("argon_undo", args)
	require.False(t, failed, text)
	assert.Contains(t, text, "Done:")
	state := materialize()
	require.Len(t, state, 1)
	assert.EqualValues(t, 1, state["keep"]["v"])
}

// assertRefused calls argon_undo with each malformed variant of valid args and
// checks that every one is an error that leaves the data as it was.
func assertRefused(t *testing.T, c *session, materialize func() map[string]bson.M, valid map[string]any, want map[string]bson.M) {
	t.Helper()
	bad := []map[string]any{
		{"dry_run": "true"}, {"dry_run": 1},
		{"from_lsn": "1"}, {"from_lsn": 1.5}, {"from_lsn": 0.5},
		{"to_lsn": "9"}, {"to_lsn": 2.5}, {"to_lsn": true},
		{"actor": 7}, {"merge_plan_id": 123}, {"merge_plan_id": ""},
		{"project": 1}, {"branch": 1},
	}
	for _, extra := range bad {
		args := map[string]any{}
		for k, v := range valid {
			args[k] = v
		}
		for k, v := range extra {
			args[k] = v
		}
		text, failed := c.tool("argon_undo", args)
		assert.True(t, failed, "%v: %s", extra, text)
		assert.Equal(t, want, materialize(), "%v changed data", extra)
	}
}

// Some MCP clients send null for every optional property; null means "not
// given", as it does for every other tool and for REST.
func TestUndoReadsNullAsAbsent(t *testing.T) {
	e := newEngine(t)
	t.Setenv("MONGODB_URI", replicaSet)
	c := serve(t, func(in io.Reader, out io.Writer) *Server { return NewLazy(e.connect, in, out) })
	_, failed := c.tool("argon_branch_list", map[string]any{"project": "shop"})
	require.True(t, failed)
	services := e.services.Load()
	require.NotNil(t, services)
	_, err := services.Projects.CreateProject("shop")
	require.NoError(t, err)
	w, err := services.WriterFor("shop", "main")
	require.NoError(t, err)
	_, err = w.Put(t.Context(), "docs", bson.M{"_id": "keep", "v": int32(1)})
	require.NoError(t, err)
	fromLSN, err := w.Put(t.Context(), "docs", bson.M{"_id": "keep", "v": int32(2)})
	require.NoError(t, err)

	text, failed := c.tool("argon_undo", map[string]any{
		"project": "shop", "branch": "main", "from_lsn": fromLSN,
		"to_lsn": nil, "actor": nil, "dry_run": nil,
	})
	require.False(t, failed, text)
	require.Contains(t, text, "Done:")
}
