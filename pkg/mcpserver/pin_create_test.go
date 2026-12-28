package mcpserver

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func TestPinCreateTakesLSNZeroLiterally(t *testing.T) {
	e := newEngine(t)
	t.Setenv("MONGODB_URI", replicaSet)
	c := serve(t, func(in io.Reader, out io.Writer) *Server { return NewLazy(e.connect, in, out) })
	text, failed := c.tool("argon_project_list", map[string]any{})
	require.False(t, failed, text)
	services := e.services.Load()
	require.NotNil(t, services)
	project, err := services.Projects.CreateProject("shop")
	require.NoError(t, err)
	writer, err := services.WriterFor("shop", "main")
	require.NoError(t, err)
	head, err := writer.Put(t.Context(), "docs", bson.M{"_id": "d"})
	require.NoError(t, err)
	_, err = services.Branches.CreateBranch(project.ID, "fork", project.MainBranchID)
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		args map[string]any
		want int64
	}{
		"omitted": {map[string]any{}, head},
		"zero":    {map[string]any{"lsn": 0}, 0},
	} {
		tc.args["project"], tc.args["name"] = "shop", name
		text, failed := c.tool("argon_pin_create", tc.args)
		require.False(t, failed, text)
		pin, err := services.Pins.Get(project.ID, name)
		require.NoError(t, err)
		assert.Equal(t, tc.want, pin.LSN, name)
	}
	text, failed = c.tool("argon_pin_create", map[string]any{"project": "shop", "branch": "fork", "name": "fork-zero", "lsn": 0})
	assert.True(t, failed, text)
	assert.Contains(t, text, "outside branch range")
}
