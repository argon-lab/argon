package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

// Clients resolve "." and ".." in a path before sending the request, so
// deleting a branch named ".." arrives as DELETE /projects/<project>/.
func TestAPI_DotNamesCannotReachTheProject(t *testing.T) {
	ctx := context.Background()
	dbName := fmt.Sprintf("argon_api_dot_names_%d", time.Now().UnixNano())
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", dbName)
	require.NoError(t, err)
	db := services.Client.Database(dbName)
	t.Cleanup(func() {
		_ = db.Drop(ctx)
		_ = services.Client.Disconnect(ctx)
	})
	router := NewRouter(services)
	t.Cleanup(router.Shutdown)

	const projects = "/api/v1/projects"
	create := func(path, name string, extra map[string]string) (int, map[string]interface{}) {
		body := map[string]string{"name": name}
		for key, value := range extra {
			body[key] = value
		}
		return do(t, router, http.MethodPost, path, body)
	}
	status, body := create(projects, "demo", nil)
	require.Equal(t, http.StatusCreated, status, "%v", body)
	status, body = create(projects+"/demo/pins", "base", nil)
	require.Equal(t, http.StatusCreated, status, "%v", body)

	creates := []struct {
		path string
		want string
	}{
		{projects, "project"},
		{projects + "/demo/branches", "branch"},
		{projects + "/demo/sandboxes", "branch"},
		{projects + "/demo/pins", "pin"},
		{projects + "/demo/pins/base/branches", "branch"},
		{projects + "/demo/pins/base/sandboxes", "branch"},
	}
	for _, tc := range creates {
		for _, name := range []string{".", ".."} {
			status, body := create(tc.path, name, nil)
			require.Equal(t, http.StatusBadRequest, status, "POST %s %q: %v", tc.path, name, body)
			require.Contains(t, body["error"], tc.want+` name must not be "." or ".."`)
		}
	}
	// Dots elsewhere in a name are fine.
	for i, tc := range creates {
		status, body := create(tc.path, fmt.Sprintf("v1..%d", i), nil)
		require.Equal(t, http.StatusCreated, status, "POST %s: %v", tc.path, body)
	}

	// A branch from before the check, in a project nothing else protects.
	status, body = create(projects, "legacy", nil)
	require.Equal(t, http.StatusCreated, status, "%v", body)
	status, body = create(projects+"/legacy/branches", "old", nil)
	require.Equal(t, http.StatusCreated, status, "%v", body)
	_, err = db.Collection("wal_branches").UpdateOne(ctx, bson.M{"name": "old"}, bson.M{"$set": bson.M{"name": ".."}})
	require.NoError(t, err)

	// A real client, because it follows the redirect the router used to send.
	server := httptest.NewServer(router)
	defer server.Close()
	request, err := http.NewRequest(http.MethodDelete, server.URL+projects+"/legacy/", nil)
	require.NoError(t, err)
	response, err := server.Client().Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusNotFound, response.StatusCode)

	legacy, err := services.Projects.GetProjectByName("legacy")
	require.NoError(t, err, "the project must survive")
	for _, name := range []string{"main", ".."} {
		_, err := services.Branches.GetBranch(legacy.ID, name)
		require.NoError(t, err, name)
	}

	// The project itself can still be deleted.
	status, body = do(t, router, http.MethodDelete, projects+"/legacy", nil)
	require.Equal(t, http.StatusNoContent, status, "%v", body)
}
