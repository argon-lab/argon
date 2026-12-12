package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNonNilSliceEncodesAsEmptyArray(t *testing.T) {
	var nilStrings []string
	data, err := json.Marshal(map[string]any{"items": nonNilSlice(nilStrings)})
	require.NoError(t, err)
	assert.JSONEq(t, `{"items":[]}`, string(data))
}

func doRaw(t *testing.T, router *Router, method, path string, body any) (int, map[string]json.RawMessage) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, "http://localhost"+path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	router.Engine.ServeHTTP(rec, req)
	var out map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), "raw body: %s", rec.Body.String())
	return rec.Code, out
}

func TestAPI_EmptyListsReturnEmptyArrays(t *testing.T) {
	dbName := fmt.Sprintf("argon_api_empty_lists_%d", time.Now().UnixNano())
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", dbName)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = services.Client.Database(dbName).Drop(context.Background())
	})

	router := NewRouter(services)
	t.Cleanup(router.Shutdown)

	// Empty projects list before any project is created.
	code, raw := doRaw(t, router, "GET", "/api/v1/projects", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "[]", string(raw["projects"]))

	// Create an empty project.
	code, _ = do(t, router, "POST", "/api/v1/projects", map[string]any{"name": "empty1"})
	require.Equal(t, http.StatusCreated, code)

	// Entries with an empty LSN range.
	code, raw = doRaw(t, router, "GET", "/api/v1/projects/empty1/branches/main/entries?from_lsn=50&to_lsn=3", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "[]", string(raw["entries"]))

	// Merge plans on an empty project.
	code, raw = doRaw(t, router, "GET", "/api/v1/merge-plans?project=empty1", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "[]", string(raw["plans"]))

	// Snapshots on main.
	code, raw = doRaw(t, router, "GET", "/api/v1/projects/empty1/branches/main/snapshots", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "[]", string(raw["snapshots"]))

	// Pins and sandboxes on an empty project.
	code, raw = doRaw(t, router, "GET", "/api/v1/projects/empty1/pins", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "[]", string(raw["pins"]))

	code, raw = doRaw(t, router, "GET", "/api/v1/projects/empty1/sandboxes", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "[]", string(raw["sandboxes"]))

	// Creating a sandbox with no index notes returns [] for index_notes.
	code, raw = doRaw(t, router, "POST", "/api/v1/projects/empty1/sandboxes", map[string]any{"name": "sb1"})
	require.Equal(t, http.StatusCreated, code)
	assert.Equal(t, "[]", string(raw["index_notes"]))

	// Diff on an unmodified branch returns [] for both changes and conflicts.
	code, raw = doRaw(t, router, "GET", "/api/v1/projects/empty1/branches/sb1/diff", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "[]", string(raw["changes"]))
	assert.Equal(t, "[]", string(raw["conflicts"]))
}
