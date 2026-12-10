package mcpserver

import (
	"encoding/json"
	"io"
	"sort"
	"testing"

	"github.com/argon-lab/argon/v2/internal/wal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every other tool needs a project name, so an agent that was not told one has
// to be able to ask. The tool returns what GET /api/v1/projects returns.
func TestProjectList(t *testing.T) {
	tool := listedTools(t, newBareServer())["argon_project_list"]
	require.NotNil(t, tool, "argon_project_list is listed")
	assert.Empty(t, tool["inputSchema"].(map[string]any)["required"], "it needs no input")
	assert.NotNil(t, listedTools(t, newBareServer(ReadOnly()))["argon_project_list"], "it is read-only")
	assert.Equal(t, true, tool["annotations"].(map[string]any)["readOnlyHint"])

	e := newEngine(t)
	t.Setenv("MONGODB_URI", replicaSet)
	c := serve(t, func(in io.Reader, out io.Writer) *Server { return NewLazy(e.connect, in, out) })

	list := func() []*wal.Project {
		t.Helper()
		text, failed := c.tool("argon_project_list", map[string]any{})
		require.False(t, failed, text)
		var reply struct {
			Projects []*wal.Project `json:"projects"`
		}
		require.NoError(t, json.Unmarshal([]byte(text), &reply), text)
		require.NotNil(t, reply.Projects, "an empty list is [], not null: %s", text)
		return reply.Projects
	}

	assert.Empty(t, list())

	services := e.services.Load()
	require.NotNil(t, services)
	created := map[string]*wal.Project{}
	for _, name := range []string{"shop", "blog"} {
		project, err := services.Projects.CreateProject(name)
		require.NoError(t, err)
		created[name] = project
	}

	projects := list()
	require.Len(t, projects, 2)
	sort.Slice(projects, func(i, j int) bool { return projects[i].Name < projects[j].Name })
	assert.Equal(t, "blog", projects[0].Name)
	assert.Equal(t, "shop", projects[1].Name)
	for _, project := range projects {
		assert.Equal(t, created[project.Name].ID, project.ID)
		assert.Equal(t, created[project.Name].MainBranchID, project.MainBranchID)
		assert.NotEmpty(t, project.MainBranchID)
	}

	// A name from the list is one the other tools accept.
	text, failed := c.tool("argon_branch_list", map[string]any{"project": projects[0].Name})
	require.False(t, failed, text)
	assert.Contains(t, text, "main")
}
