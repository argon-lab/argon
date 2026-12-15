package server

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestAPI_ListSnapshots(t *testing.T) {
	dbName := fmt.Sprintf("argon_snapshots_test_%d", time.Now().UnixNano())
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", dbName)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = services.Client.Database(dbName).Drop(context.Background())
	})

	router := NewRouter(services)
	t.Cleanup(router.Shutdown)

	code, _ := do(t, router, "POST", "/api/v1/projects", map[string]string{"name": "snap-test"})
	require.Equal(t, http.StatusCreated, code)

	// Unknown project or branch returns 404.
	code, _ = do(t, router, "GET", "/api/v1/projects/no-such-project/branches/main/snapshots", nil)
	require.Equal(t, http.StatusNotFound, code)
	code, _ = do(t, router, "GET", "/api/v1/projects/snap-test/branches/no-such-branch/snapshots", nil)
	require.Equal(t, http.StatusNotFound, code)

	// Branch with no snapshots returns empty snapshots list.
	code, resp := do(t, router, "GET", "/api/v1/projects/snap-test/branches/main/snapshots", nil)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, []interface{}{}, resp["snapshots"])

	// Create a sandbox, insert a document, wait for capture, and create a snapshot via POST.
	code, resp = do(t, router, "POST", "/api/v1/projects/snap-test/sandboxes",
		map[string]interface{}{"name": "sbx-1", "ttl_minutes": 30})
	require.Equal(t, http.StatusCreated, code, "%v", resp)
	connStr := resp["connection_string"].(string)
	require.NotEmpty(t, connStr)
	t.Cleanup(func() {
		branch, err := services.Branches.GetBranch(mustProjectID(t, services, "snap-test"), "sbx-1")
		if err == nil && branch.PhysicalDB != "" {
			_ = services.Client.Database(branch.PhysicalDB).Drop(context.Background())
		}
	})

	client, err := mongo.Connect(context.Background(), options.Client().ApplyURI(connStr))
	require.NoError(t, err)
	defer func() { _ = client.Disconnect(context.Background()) }()
	agentDB := client.Database(dbFromURI(connStr))
	_, err = agentDB.Collection("items").InsertOne(context.Background(), bson.M{"_id": "item-1", "val": 42})
	require.NoError(t, err)

	projectID := mustProjectID(t, services, "snap-test")
	sbx, err := services.Branches.GetBranch(projectID, "sbx-1")
	require.NoError(t, err)
	deadline := time.Now().Add(20 * time.Second)
	for {
		b, err := services.Branches.GetBranchByID(sbx.ID)
		require.NoError(t, err)
		entries, err := services.WAL.GetBranchEntries(sbx.ID, "items", 0, b.HeadLSN)
		require.NoError(t, err)
		if len(entries) >= 1 {
			break
		}
		require.True(t, time.Now().Before(deadline), "ingester never captured the driver write")
		time.Sleep(100 * time.Millisecond)
	}

	code, createResp := do(t, router, "POST", "/api/v1/projects/snap-test/branches/sbx-1/snapshots", nil)
	require.Equal(t, http.StatusCreated, code, "%v", createResp)
	createdLSN := createResp["lsn"].(float64)

	code, listResp := do(t, router, "GET", "/api/v1/projects/snap-test/branches/sbx-1/snapshots", nil)
	require.Equal(t, http.StatusOK, code, "%v", listResp)
	snaps, ok := listResp["snapshots"].([]interface{})
	require.True(t, ok, "expected snapshots array, got %T", listResp["snapshots"])
	require.NotEmpty(t, snaps)

	snap := snaps[0].(map[string]interface{})
	require.Equal(t, createdLSN, snap["lsn"])
	require.Equal(t, "items", snap["collection"])
}
