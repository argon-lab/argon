package mcpserver

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

// refusal calls a tool on a server without an engine and returns the error
// text. A call that gets past the argument check fails for lack of an engine,
// so any other text shows that the check answered first.
func refusal(t *testing.T, tool string, args map[string]any) string {
	t.Helper()
	result := exchange(t, newBareServer(), "tools/call", map[string]any{"name": tool, "arguments": args})["result"].(map[string]any)
	require.Equal(t, true, result["isError"], "%s %v", tool, args)
	return result["content"].([]any)[0].(map[string]any)["text"].(string)
}

const engineMissing = "no engine was configured"

// Every tool, including ones added later, refuses arguments its schema does
// not allow before it touches the engine.
func TestToolsRefuseArgumentsOutsideTheirSchema(t *testing.T) {
	for name, tool := range listedTools(t, newBareServer()) {
		t.Run(name, func(t *testing.T) {
			inputSchema := tool["inputSchema"].(map[string]any)
			props := inputSchema["properties"].(map[string]any)
			if len(props) == 0 {
				// Some clients send a placeholder to tools without arguments.
				assert.Contains(t, refusal(t, name, map[string]any{"placeholder": "x"}), engineMissing)
				return
			}
			assert.Equal(t, false, inputSchema["additionalProperties"])

			valid := func() map[string]any {
				args := map[string]any{}
				for prop, raw := range props {
					switch kind := raw.(map[string]any)["type"]; kind {
					case "string":
						args[prop] = "theirs" // also a valid merge strategy
					case "number":
						args[prop] = 5
					case "boolean":
						args[prop] = true
					default:
						t.Fatalf("checkArguments does not know type %v of %s", kind, prop)
					}
				}
				return args
			}
			assert.Contains(t, refusal(t, name, valid()), engineMissing, "valid arguments pass")

			args := valid()
			args["brnach"] = "x"
			text := refusal(t, name, args)
			assert.Contains(t, text, `unknown argument "brnach"`)
			for prop := range props {
				assert.Contains(t, text, prop, "the error lists the known arguments")
			}

			required, _ := inputSchema["required"].([]any)
			for _, raw := range required {
				prop := raw.(string)
				args := valid()
				delete(args, prop)
				assert.Equal(t, prop+" is required", refusal(t, name, args))
				args[prop] = nil
				assert.Equal(t, prop+" is required", refusal(t, name, args))
				if props[prop].(map[string]any)["type"] == "string" {
					args[prop] = " "
					assert.Equal(t, prop+" is required", refusal(t, name, args))
				}
			}

			for prop, raw := range props {
				kind := raw.(map[string]any)["type"]
				if kind == "number" {
					continue // the handlers check these
				}
				args := valid()
				args[prop] = 7
				assert.Contains(t, refusal(t, name, args), prop+" must be a "+kind.(string))
			}
		})
	}
}

// Left-out and misspelled arguments used to be read as defaults: undo ran on
// main, and a preview was applied.
func TestMistakenArgumentsChangeNothing(t *testing.T) {
	e := newEngine(t)
	t.Setenv("MONGODB_URI", replicaSet)
	c := serve(t, func(in io.Reader, out io.Writer) *Server { return NewLazy(e.connect, in, out) })
	_, failed := c.tool("argon_project_list", map[string]any{})
	require.False(t, failed)
	services := e.services.Load()
	require.NotNil(t, services)

	project, err := services.Projects.CreateProject("shop")
	require.NoError(t, err)
	writer, err := services.WriterFor("shop", "main")
	require.NoError(t, err)
	for _, id := range []string{"a", "b"} {
		_, err := writer.Put(t.Context(), "docs", bson.M{"_id": id})
		require.NoError(t, err)
	}
	before, err := services.Branches.GetBranch(project.ID, "main")
	require.NoError(t, err)

	for _, tc := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"argon_undo", map[string]any{"from_lsn": 1}, "branch is required"},
		{"argon_undo", map[string]any{"branch": "main", "from_lsn": 1, "dryrun": true}, `unknown argument "dryrun"`},
		{"argon_undo", map[string]any{"branch": "main", "from_lsn": 1, "actr": "agent"}, `unknown argument "actr"`},
		{"argon_connect", map[string]any{}, "branch is required"},
		{"argon_snapshot_create", map[string]any{}, "branch is required"},
		{"argon_sandbox_create", map[string]any{"credentials": true}, `unknown argument "credentials"`},
		{"argon_sandbox_create", map[string]any{"ttl": 5}, `unknown argument "ttl"`},
		{"argon_pin_create", map[string]any{"name": "v1", "lsn": "3"}, "invalid lsn 3"},
	} {
		tc.args["project"] = "shop"
		text, failed := c.tool(tc.tool, tc.args)
		assert.True(t, failed, "%s %v: %s", tc.tool, tc.args, text)
		assert.Contains(t, text, tc.want)
	}

	branches, err := services.Branches.ListBranches(project.ID)
	require.NoError(t, err)
	require.Len(t, branches, 1, "no sandbox was created")
	assert.Equal(t, before.HeadLSN, branches[0].HeadLSN, "main was not changed")
	assert.False(t, branches[0].IsLive(), "main was not checked out")
	pins, err := services.Pins.List(project.ID)
	require.NoError(t, err)
	assert.Empty(t, pins)
	docs, err := services.TimeTravel.MaterializeAtLSN(branches[0], "docs", branches[0].HeadLSN)
	require.NoError(t, err)
	assert.Len(t, docs, 2, "both documents are still there")
}
