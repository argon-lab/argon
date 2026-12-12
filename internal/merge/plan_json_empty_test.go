package merge

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPlanCLIJSONEmptySlices(t *testing.T) {
	plan := &Plan{
		SourceBranch: "sb1",
		TargetBranch: "main",
	}

	data, err := plan.CLIJSON(false)
	require.NoError(t, err)

	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &raw))
	assert.Equal(t, "[]", string(raw["changes"]))
	assert.Equal(t, "[]", string(raw["conflicts"]))
}
