package mcpserver

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func TestSandboxDiscardRefusesAnOrdinaryBranch(t *testing.T) {
	e := newEngine(t)
	t.Setenv("MONGODB_URI", replicaSet)
	c := serve(t, func(in io.Reader, out io.Writer) *Server { return NewLazy(e.connect, in, out) })
	_, failed := c.tool("argon_branch_list", map[string]any{"project": "shop"})
	require.True(t, failed, "the project does not exist yet")
	services := e.services.Load()
	require.NotNil(t, services)
	project, err := services.Projects.CreateProject("shop")
	require.NoError(t, err)
	main, err := services.Branches.GetBranch(project.ID, "main")
	require.NoError(t, err)
	_, err = services.Branches.CreateBranch(project.ID, "work", main.ID)
	require.NoError(t, err)

	text, failed := c.tool("argon_sandbox_discard", map[string]any{"project": "shop", "branch": "work"})
	require.True(t, failed, text)
	require.Contains(t, text, "branch work is not a sandbox")
	_, err = services.Branches.GetBranch(project.ID, "work")
	require.NoError(t, err, "the branch still exists")

	text, failed = c.tool("argon_pin_create", map[string]any{"project": "shop", "branch": "main", "name": "base"})
	require.False(t, failed, text)
	for _, name := range []string{"box", "kept", "pinned", "old"} {
		tool, args := "argon_sandbox_create", map[string]any{"project": "shop", "name": name, "ttl_minutes": 5}
		if name == "pinned" {
			tool, args["pin"] = "argon_pin_sandbox", "base"
		}
		text, failed = c.tool(tool, args)
		require.False(t, failed, text)
		if name != "box" {
			text, failed = c.tool("argon_sandbox_keep", map[string]any{"project": "shop", "branch": name})
			require.False(t, failed, text)
		}
		if name == "old" {
			// As an earlier release left a kept sandbox: without the mark.
			_, err = services.Client.Database(e.metadataDB).Collection("wal_branches").UpdateOne(t.Context(),
				bson.M{"name": name}, bson.M{"$unset": bson.M{"sandbox": ""}})
			require.NoError(t, err)
		}
		text, failed = c.tool("argon_sandbox_discard", map[string]any{"project": "shop", "branch": name})
		require.Equal(t, name == "old", failed, "%s: %s", name, text)
	}
	old, err := services.Branches.GetBranch(project.ID, "old")
	require.NoError(t, err)
	require.NoError(t, services.Sandbox.DeleteBranch(t.Context(), old.ID))
}
