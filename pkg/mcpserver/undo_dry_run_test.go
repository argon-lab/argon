package mcpserver

import (
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func TestUndoDryRunListsTheDocuments(t *testing.T) {
	e := newEngine(t)
	t.Setenv("MONGODB_URI", replicaSet)
	c := serve(t, func(in io.Reader, out io.Writer) *Server { return NewLazy(e.connect, in, out) })
	_, failed := c.tool("argon_branch_list", map[string]any{"project": "undo-list"})
	require.True(t, failed, "the fixture project does not exist yet")
	services := e.services.Load()
	require.NotNil(t, services)
	_, err := services.Projects.CreateProject("undo-list")
	require.NoError(t, err)
	writer, err := services.WriterFor("undo-list", "main")
	require.NoError(t, err)
	put := func(id string, v int) int64 {
		lsn, err := writer.Put(t.Context(), "q", bson.M{"_id": id, "v": v})
		require.NoError(t, err)
		return lsn
	}
	put("old", 1)
	from := put("old", 2)
	put("both", 1)
	to := put("new", 1)
	later := put("both", 2)
	dryRun := func(from, to int64) string {
		out, failed := c.tool("argon_undo", map[string]any{"project": "undo-list", "branch": "main", "from_lsn": from, "to_lsn": to, "dry_run": true})
		require.False(t, failed, out)
		return out
	}

	out := dryRun(from, to)
	require.Contains(t, out, "2 document(s) to revert, 1 conflict(s), 0 unrecoverable.\n")
	require.Contains(t, out, "  restore q/old\n")
	require.Contains(t, out, "  delete  q/new\n")
	require.Regexp(t, fmt.Sprintf(`  CONFLICT q/both: modified by ".*" at LSN %d — skipped\n`, later), out)
	require.True(t, strings.HasSuffix(out, "Dry run: nothing applied."), out)

	docs := make([]bson.M, undoPreviewLimit+3)
	for i := range docs {
		docs[i] = bson.M{"_id": fmt.Sprintf("many-%03d", i)}
	}
	_, err = writer.PutMany(t.Context(), "q", docs)
	require.NoError(t, err)
	out = dryRun(from, later+int64(len(docs)))
	require.Equal(t, undoPreviewLimit, strings.Count(out, "\n  delete  ")+strings.Count(out, "\n  restore "), out)
	require.Contains(t, out, "\n  … and 6 more to revert\n")
}
