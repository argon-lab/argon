package mcpserver

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestMCPDiffAndPreviewShowDocumentIDs(t *testing.T) {
	e := newEngine(t)
	t.Setenv("MONGODB_URI", replicaSet)
	c := serve(t, func(in io.Reader, out io.Writer) *Server { return NewLazy(e.connect, in, out) })
	_, failed := c.tool("argon_branch_list", map[string]any{"project": "diff-ids"})
	require.True(t, failed, "the fixture project does not exist yet")
	services := e.services.Load()
	require.NotNil(t, services)

	project, err := services.Projects.CreateProject("diff-ids")
	require.NoError(t, err)
	main, err := services.Branches.GetBranch(project.ID, "main")
	require.NoError(t, err)
	_, err = services.Branches.CreateBranch(project.ID, "changes", main.ID)
	require.NoError(t, err)
	writer, err := services.WriterFor("diff-ids", "changes")
	require.NoError(t, err)
	oid := primitive.NewObjectID()
	for _, id := range []any{int32(7), oid, "plain"} {
		_, err := writer.Put(t.Context(), "users", bson.M{"_id": id, "v": 1})
		require.NoError(t, err)
	}

	for _, tool := range []string{"argon_diff", "argon_merge_preview"} {
		t.Run(tool, func(t *testing.T) {
			out, failed := c.tool(tool, map[string]any{"project": "diff-ids", "branch": "changes"})
			require.False(t, failed, out)
			require.Contains(t, out, "users/7\n")
			require.Contains(t, out, "users/{\"$oid\":\""+oid.Hex()+"\"}\n")
			require.Contains(t, out, "users/plain\n")
			require.NotContains(t, out, "~argon:bson:")
		})
	}
}
