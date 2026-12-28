package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAPI_RejectUnknownRequestFields(t *testing.T) {
	ctx := context.Background()
	db := fmt.Sprintf("argon_api_fields_%d", time.Now().UnixNano())
	svc, err := walcli.NewServicesAt("mongodb://localhost:27017", db)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = svc.Client.Database(db).Drop(ctx)
		_ = svc.Client.Disconnect(ctx)
	})
	r := NewRouter(svc)
	t.Cleanup(r.Shutdown)
	const projects = "/api/v1/projects"
	const project = projects + "/fields"
	status, _ := do(t, r, http.MethodPost, projects, map[string]string{"name": "fields"})
	require.Equal(t, http.StatusCreated, status)
	status, _ = do(t, r, http.MethodPost, project+"/pins", map[string]string{"name": "base"})
	require.Equal(t, http.StatusCreated, status)

	for _, tc := range []struct {
		path, body, field string
	}{
		{projects, `{"name":"unused","owner":"private"}`, "owner"},
		{project + "/branches", `{"name":"branch","parent":"other"}`, "parent"},
		{project + "/branches/main/checkout", `{"actors":"writer"}`, "actors"},
		{project + "/sandboxes", `{"name":"unused","credentials":true}`, "credentials"},
		{project + "/sandboxes", `{"ttl_seconds":600}`, "ttl_seconds"},
		{project + "/sandboxes/main/extend", `{"ttl_minutes":10,"ttl_seconds":10}`, "ttl_seconds"},
		{project + "/pins", `{"name":"unused","time":"yesterday"}`, "time"},
		{project + "/pins/base/branches", `{"name":"fork","from":"main"}`, "from"},
		{project + "/pins/base/sandboxes", `{"credential":true}`, "credential"},
		{"/api/v1/merge-plans/invalid/apply", `{"strat":"ours"}`, "strat"},
		{project + "/branches/main/undo", `{"dryrun":true}`, "dryrun"},
	} {
		t.Run(strings.TrimPrefix(tc.path, "/api/v1/")+"/"+tc.field, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://localhost"+tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.JSONEq(t, fmt.Sprintf(`{"error":"unknown field \"%s\""}`, tc.field), rec.Body.String())
		})
	}

	status, _ = do(t, r, http.MethodPost, project+"/branches/main/checkout", map[string]int{"actor": 32})
	require.Equal(t, http.StatusBadRequest, status)

	// A rejected request must not materialize a checkout or create a sandbox.
	id := mustProjectID(t, svc, "fields")
	main, err := svc.Branches.GetBranch(id, "main")
	require.NoError(t, err)
	require.Empty(t, main.PhysicalDB)
	status, result := do(t, r, http.MethodGet, project+"/sandboxes", nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, []any{}, result["sandboxes"])
}

// Applying a plan accepts an empty body. An invalid ID lets us distinguish
// requests that pass binding without needing to create or apply a plan.
func TestMergeApplyOptionalJSON(t *testing.T) {
	r := &Router{Engine: gin.New()}
	r.POST("/merge-plans/:id/apply", r.mergeApply)
	for _, tc := range []struct{ body, want string }{
		{"", "invalid plan id"},
		{" \n", "invalid plan id"},
		{"{} \t", "invalid plan id"},
		{`{} {}`, "request body is not valid JSON"},
		{`{} null`, "request body is not valid JSON"},
		{`{} trailing`, "request body is not valid JSON"},
		{`{"bad\nfield":"secret"}`, `unknown field "bad\nfield"`},
	} {
		req := httptest.NewRequest(http.MethodPost, "http://localhost/merge-plans/invalid/apply", strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		var response map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		if response["error"] != tc.want {
			t.Errorf("body %q: got %q, want %q", tc.body, response["error"], tc.want)
		}
	}
}
