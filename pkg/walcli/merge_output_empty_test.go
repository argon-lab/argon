package walcli

import (
	"encoding/json"
	"testing"

	"github.com/argon-lab/argon/v2/internal/merge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMergePlanViewMarshalJSONEmptySlices(t *testing.T) {
	view := ViewMergePlan(&merge.Plan{
		SourceBranch: "sb1",
		TargetBranch: "main",
	}, "demo", false)

	data, err := json.Marshal(view)
	require.NoError(t, err)

	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &raw))
	assert.Equal(t, "[]", string(raw["changes"]))
	assert.Equal(t, "[]", string(raw["conflicts"]))
}
