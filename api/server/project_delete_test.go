package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func TestAPI_ProjectDelete(t *testing.T) {
	ctx := context.Background()
	dbName := fmt.Sprintf("argon_api_project_delete_%d", time.Now().UnixNano())
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", dbName)
	require.NoError(t, err)
	db := services.Client.Database(dbName)
	t.Cleanup(func() {
		_ = db.Drop(ctx)
		_ = services.Client.Disconnect(ctx)
	})
	router := NewRouter(services)
	t.Cleanup(router.Shutdown)

	for _, tc := range []struct {
		name string
		add  func(projectID, branchID string)
		want string
	}{
		{"checkout", func(_, id string) {
			require.NoError(t, services.Branches.SetCheckoutState(id, "argon_br_"+id, "live", 0))
		}, `release checked-out branch "blocked"`},
		{"sandbox", func(_, id string) {
			_, err := db.Collection("wal_branches").UpdateByID(ctx, id, bson.M{"$set": bson.M{"sandbox_username": "sandbox_" + id}})
			require.NoError(t, err)
		}, `discard sandbox "blocked"`},
		{"source", func(_, id string) {
			require.NoError(t, services.Branches.SetFollows(ctx, id, "external"))
		}, `source "external"`},
		{"pin", func(projectID, id string) {
			_, err := db.Collection("wal_pins").InsertOne(ctx, bson.M{"_id": "test-pin", "project_id": projectID, "branch_id": id, "name": "keep"})
			require.NoError(t, err)
		}, `delete pin "keep"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project, err := services.Projects.CreateProject(tc.name)
			require.NoError(t, err)
			for _, name := range []string{"ordinary", "blocked"} {
				status, body := do(t, router, http.MethodPost, "/api/v1/projects/"+tc.name+"/branches", map[string]string{"name": name, "from": "main"})
				require.Equal(t, http.StatusCreated, status, "%v", body)
			}
			blocked, err := services.Branches.GetBranch(project.ID, "blocked")
			require.NoError(t, err)
			tc.add(project.ID, blocked.ID)
			status, body := do(t, router, http.MethodDelete, "/api/v1/projects/"+tc.name, nil)
			require.Equal(t, http.StatusConflict, status, "%v", body)
			require.Contains(t, body["error"], tc.want)
			_, err = services.Projects.GetProject(project.ID)
			require.NoError(t, err)
			for _, name := range []string{"main", "ordinary", "blocked"} {
				_, err := services.Branches.GetBranch(project.ID, name)
				require.NoError(t, err, name)
			}
		})
	}

	for _, name := range []string{"empty", "nested"} {
		t.Run(name, func(t *testing.T) {
			const base = "/api/v1/projects"
			project, err := services.Projects.CreateProject(name)
			require.NoError(t, err)
			path := base + "/" + name
			if name == "nested" {
				for _, edge := range [][2]string{{"main", "parent"}, {"parent", "child"}} {
					status, body := do(t, router, http.MethodPost, path+"/branches", map[string]string{"from": edge[0], "name": edge[1]})
					require.Equal(t, http.StatusCreated, status, "%v", body)
				}
			}
			status, body := do(t, router, http.MethodDelete, path, nil)
			require.Equal(t, http.StatusNoContent, status, "%v", body)
			require.Empty(t, body)
			branches, err := services.Branches.ListBranches(project.ID)
			require.NoError(t, err)
			require.Empty(t, branches)
			status, _ = do(t, router, http.MethodDelete, path, nil)
			require.Equal(t, http.StatusNotFound, status)
			status, _ = do(t, router, http.MethodPost, base, map[string]string{"name": name})
			require.Equal(t, http.StatusCreated, status)
		})
	}
	t.Run("read-only refuses deletion before changing the project", func(t *testing.T) {
		project, err := services.Projects.CreateProject("read-only")
		require.NoError(t, err)
		readOnly := NewRouterWith(services, Options{ReadOnly: true})
		t.Cleanup(readOnly.Shutdown)
		status, body := do(t, readOnly, http.MethodDelete, "/api/v1/projects/read-only", nil)
		require.Equal(t, http.StatusForbidden, status, "%v", body)
		_, err = services.Projects.GetProject(project.ID)
		require.NoError(t, err)
	})

	t.Run("branch failure is returned and the project name stays reserved", func(t *testing.T) {
		project, err := services.Projects.CreateProject("interrupted")
		require.NoError(t, err)
		status, _ := do(t, router, http.MethodPost, "/api/v1/projects/interrupted/branches",
			map[string]string{"name": "child", "from": "main"})
		require.Equal(t, http.StatusCreated, status)
		main, err := services.Branches.GetBranch(project.ID, "main")
		require.NoError(t, err)
		t.Cleanup(func() { services.Branches.SetDeleteGuard(services.Pins.RequireNoPins) })
		services.Branches.SetDeleteGuard(func(id string) error {
			if id == main.ID {
				return errors.New("test storage failure")
			}
			return services.Pins.RequireNoPins(id)
		})
		status, body := do(t, router, http.MethodDelete, "/api/v1/projects/interrupted", nil)
		require.Equal(t, http.StatusInternalServerError, status, "%v", body)
		require.Contains(t, body["error"], "test storage failure")
		_, err = services.Projects.GetProjectByName("interrupted")
		require.NoError(t, err)
		services.Branches.SetDeleteGuard(services.Pins.RequireNoPins)
		status, _ = do(t, router, http.MethodDelete, "/api/v1/projects/interrupted", nil)
		require.Equal(t, http.StatusNoContent, status)
	})

	t.Run("pin created during deletion is refused and keeps the project name", func(t *testing.T) {
		project, err := services.Projects.CreateProject("pin-race")
		require.NoError(t, err)
		status, _ := do(t, router, http.MethodPost, "/api/v1/projects/pin-race/branches",
			map[string]string{"name": "child", "from": "main"})
		require.Equal(t, http.StatusCreated, status)
		child, err := services.Branches.GetBranch(project.ID, "child")
		require.NoError(t, err)
		t.Cleanup(func() { services.Branches.SetDeleteGuard(services.Pins.RequireNoPins) })
		// The pin passes its branch lookup and lands after the branch's pin
		// check, which is the window a concurrent pin create can hit.
		services.Branches.SetDeleteGuard(func(id string) error {
			if err := services.Pins.RequireNoPins(id); err != nil {
				return err
			}
			if id == child.ID {
				_, err := db.Collection("wal_pins").InsertOne(ctx, bson.M{"_id": "raced-pin", "project_id": project.ID, "branch_id": id, "name": "late"})
				return err
			}
			return nil
		})
		status, body := do(t, router, http.MethodDelete, "/api/v1/projects/pin-race", nil)
		require.Equal(t, http.StatusConflict, status, "%v", body)
		require.Contains(t, body["error"], `delete pin "late"`)
		_, err = services.Projects.GetProjectByName("pin-race")
		require.NoError(t, err, "the project name stays reserved while the pin exists")
		n, err := db.Collection("wal_pins").CountDocuments(ctx, bson.M{"project_id": project.ID})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)

		services.Branches.SetDeleteGuard(services.Pins.RequireNoPins)
		_, err = db.Collection("wal_pins").DeleteOne(ctx, bson.M{"_id": "raced-pin"})
		require.NoError(t, err)
		status, body = do(t, router, http.MethodDelete, "/api/v1/projects/pin-race", nil)
		require.Equal(t, http.StatusNoContent, status, "%v", body)
	})

	t.Run("a branch reports every blocker it has", func(t *testing.T) {
		project, err := services.Projects.CreateProject("combined")
		require.NoError(t, err)
		status, _ := do(t, router, http.MethodPost, "/api/v1/projects/combined/branches",
			map[string]string{"name": "both", "from": "main"})
		require.Equal(t, http.StatusCreated, status)
		both, err := services.Branches.GetBranch(project.ID, "both")
		require.NoError(t, err)
		require.NoError(t, services.Branches.SetFollows(ctx, both.ID, "external"))
		_, err = db.Collection("wal_branches").UpdateByID(ctx, both.ID, bson.M{"$set": bson.M{"sandbox_username": "sandbox_" + both.ID}})
		require.NoError(t, err)
		status, body := do(t, router, http.MethodDelete, "/api/v1/projects/combined", nil)
		require.Equal(t, http.StatusConflict, status, "%v", body)
		require.Contains(t, body["error"], `detach branch "both" from source "external"`)
		require.Contains(t, body["error"], `discard sandbox "both"`)
	})
}
