package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// do drives one JSON request through the router.
func do(t *testing.T, router http.Handler, method, path string, body interface{}) (int, map[string]interface{}) {
	t.Helper()
	payload := bytes.NewBuffer(nil)
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		payload = bytes.NewBuffer(raw)
	}
	// A local control plane only answers to loopback names, as a real
	// client reaching 127.0.0.1 would send.
	req := httptest.NewRequest(method, "http://localhost"+path, payload)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	var decoded map[string]interface{}
	if rec.Body.Len() > 0 {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &decoded), "body: %s", rec.Body.String())
	}
	return rec.Code, decoded
}

func TestMergeApplyValidatesStrategyBeforePlanID(t *testing.T) {
	r := &Router{Engine: gin.New()}
	r.POST("/merge-plans/:id/apply", r.mergeApply)
	status, body := do(t, r, http.MethodPost, "/merge-plans/invalid/apply", map[string]string{"strategy": "typo"})
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, body["error"], "unknown strategy")
}

func TestAPI_ControlPlaneFlow(t *testing.T) {
	dbName := fmt.Sprintf("argon_api_test_%d", time.Now().UnixNano())
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", dbName)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = services.Client.Database(dbName).Drop(context.Background())
	})

	router := NewRouter(services)
	t.Cleanup(router.Shutdown)

	// Project lifecycle.
	code, _ := do(t, router, "POST", "/api/v1/projects", map[string]string{"name": "api-test"})
	require.Equal(t, http.StatusCreated, code)
	code, resp := do(t, router, "GET", "/api/v1/projects", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Len(t, resp["projects"], 1)

	// Sandbox: fork + checkout + TTL + supervised ingester, one call.
	code, resp = do(t, router, "POST", "/api/v1/projects/api-test/sandboxes",
		map[string]interface{}{"name": "agent-1", "ttl_minutes": 30})
	require.Equal(t, http.StatusCreated, code, "%v", resp)
	connStr := resp["connection_string"].(string)
	require.NotEmpty(t, connStr)
	physicalDB := resp["connection_string"].(string)
	_ = physicalDB
	t.Cleanup(func() {
		branch, err := services.Branches.GetBranch(mustProjectID(t, services, "api-test"), "agent-1")
		if err == nil && branch.PhysicalDB != "" {
			_ = services.Client.Database(branch.PhysicalDB).Drop(context.Background())
		}
	})

	// The data plane: write through a plain driver at the returned URI.
	client, err := mongo.Connect(context.Background(), options.Client().ApplyURI(connStr))
	require.NoError(t, err)
	defer func() { _ = client.Disconnect(context.Background()) }()
	agentDB := client.Database(dbFromURI(connStr))
	decimal, err := primitive.ParseDecimal128("1.10")
	require.NoError(t, err)
	typed := bson.M{
		"_id": "n1", "text": "from-agent", "string_decimal": "1.10",
		"oid": primitive.NewObjectID(), "decimal": decimal,
		"long": int64(9007199254740993), "date": primitive.DateTime(1767225600000),
		"bin": primitive.Binary{Subtype: 0, Data: []byte{1, 2, 3}},
	}
	_, err = agentDB.Collection("notes").InsertOne(context.Background(), typed)
	require.NoError(t, err)

	// The supervised ingester captures it (poll the branch head).
	projectID := mustProjectID(t, services, "api-test")
	sbx, err := services.Branches.GetBranch(projectID, "agent-1")
	require.NoError(t, err)
	deadline := time.Now().Add(20 * time.Second)
	for {
		b, err := services.Branches.GetBranchByID(sbx.ID)
		require.NoError(t, err)
		entries, err := services.WAL.GetBranchEntries(sbx.ID, "notes", 0, b.HeadLSN)
		require.NoError(t, err)
		if len(entries) >= 1 {
			break
		}
		require.True(t, time.Now().Before(deadline), "ingester never captured the driver write")
		time.Sleep(100 * time.Millisecond)
	}

	// Diff and the data PR over REST.
	code, resp = do(t, router, "GET", "/api/v1/projects/api-test/branches/agent-1/diff", nil)
	require.Equal(t, http.StatusOK, code)
	changes := resp["changes"].([]interface{})
	require.Len(t, changes, 1)
	assert.Equal(t, "1.10", changes[0].(map[string]any)["document"].(map[string]any)["decimal"])

	prefix := "/api/v1/projects/api-test/branches/agent-1"
	for _, path := range []string{"/diff?format=ejson", "/time-travel/query?collection=notes&format=ejson"} {
		t.Run(path, func(t *testing.T) {
			code, raw := doRaw(t, router, http.MethodGet, prefix+path, nil)
			require.Equal(t, http.StatusOK, code)
			var docs []json.RawMessage
			if value := raw["changes"]; value != nil {
				var changes []struct{ Document json.RawMessage }
				require.NoError(t, json.Unmarshal(value, &changes))
				require.Len(t, changes, 1)
				docs = []json.RawMessage{changes[0].Document}
			} else {
				require.NoError(t, json.Unmarshal(raw["documents"], &docs))
			}
			require.Len(t, docs, 1)
			var decoded bson.M
			require.NoError(t, bson.UnmarshalExtJSON(docs[0], true, &decoded))
			assert.Equal(t, typed, decoded)
		})
	}
	code, raw := doRaw(t, router, http.MethodGet, prefix+"/time-travel/query?collection=notes&skip=1&format=ejson", nil)
	require.Equal(t, http.StatusOK, code)
	assert.JSONEq(t, "[]", string(raw["documents"]))
	code, _ = doRaw(t, router, http.MethodGet, prefix+"/diff?format=bogus", nil)
	assert.Equal(t, http.StatusBadRequest, code)

	code, resp = do(t, router, "POST", "/api/v1/projects/api-test/branches/agent-1/merge-preview", nil)
	require.Equal(t, http.StatusCreated, code)
	planID := resp["id"].(string)

	code, resp = do(t, router, "POST", "/api/v1/merge-plans/"+planID+"/apply", map[string]string{})
	require.Equal(t, http.StatusOK, code, "%v", resp)
	assert.EqualValues(t, 1, resp["applied"])

	// The merged doc is on main.
	main, err := services.Branches.GetBranch(projectID, "main")
	require.NoError(t, err)
	state, err := services.Materializer.MaterializeCollection(main, "notes")
	require.NoError(t, err)
	assert.Contains(t, state, "n1")

	// Undo over REST (dry run).
	code, resp = do(t, router, "POST", "/api/v1/projects/api-test/branches/main/undo",
		map[string]interface{}{"from_lsn": main.HeadLSN, "dry_run": true})
	require.Equal(t, http.StatusOK, code)
	assert.EqualValues(t, true, resp["dry_run"])

	// Undo by merge plan: exactly the merge, and only on the branch it went into.
	code, resp = do(t, router, "POST", "/api/v1/projects/api-test/branches/main/undo",
		map[string]interface{}{"merge_plan_id": planID, "dry_run": true})
	require.Equal(t, http.StatusOK, code, "%v", resp)
	assert.EqualValues(t, 1, resp["compensations"])
	code, resp = do(t, router, "POST", "/api/v1/projects/api-test/branches/main/undo",
		map[string]interface{}{"merge_plan_id": planID, "from_lsn": 1})
	require.Equal(t, http.StatusBadRequest, code, "%v", resp)
	code, resp = do(t, router, "POST", "/api/v1/projects/api-test/branches/main/undo", map[string]interface{}{"dry_run": true})
	require.Equal(t, http.StatusBadRequest, code, "%v", resp)
	assert.Contains(t, resp["error"], "from_lsn")
	code, resp = do(t, router, "POST", "/api/v1/projects/api-test/branches/main/undo",
		map[string]interface{}{"merge_plan_id": planID})
	require.Equal(t, http.StatusOK, code, "%v", resp)
	assert.EqualValues(t, 1, resp["restored"].(float64)+resp["deleted"].(float64))
	main, err = services.Branches.GetBranch(projectID, "main")
	require.NoError(t, err)
	state, err = services.Materializer.MaterializeCollection(main, "notes")
	require.NoError(t, err)
	assert.NotContains(t, state, "n1", "the merged document is gone again")

	// Time travel info + snapshot.
	code, resp = do(t, router, "GET", "/api/v1/projects/api-test/branches/main/time-travel", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, main.ID, resp["branch_id"])
	assert.Equal(t, main.Name, resp["branch_name"])
	for key, legacy := range map[string]string{
		"branch_id": "BranchID", "branch_name": "BranchName",
		"earliest_lsn": "EarliestLSN", "latest_lsn": "LatestLSN",
		"earliest_time": "EarliestTime", "latest_time": "LatestTime",
		"entry_count": "EntryCount",
	} {
		require.Contains(t, resp, key)
		require.Contains(t, resp, legacy)
		assert.Equal(t, resp[legacy], resp[key], "%s must match %s", key, legacy)
	}

	code, _ = do(t, router, "POST", "/api/v1/projects/api-test/branches/main/snapshots", nil)
	require.Equal(t, http.StatusCreated, code)

	// Delete the sandbox; errors surface as JSON.
	code, _ = do(t, router, "DELETE", "/api/v1/projects/api-test/branches/agent-1", nil)
	require.Equal(t, http.StatusOK, code)
	code, resp = do(t, router, "GET", "/api/v1/projects/api-test/branches/agent-1", nil)
	require.Equal(t, http.StatusNotFound, code)
	assert.Contains(t, resp["error"], "not found")

	// Refusing to delete a branch with active children returns 409 and names the children.
	code, _ = do(t, router, "POST", "/api/v1/projects/api-test/branches", map[string]any{"name": "parent-b", "from": "main"})
	require.Equal(t, http.StatusCreated, code)
	code, _ = do(t, router, "POST", "/api/v1/projects/api-test/branches", map[string]any{"name": "child-a", "from": "parent-b"})
	require.Equal(t, http.StatusCreated, code)
	code, _ = do(t, router, "POST", "/api/v1/projects/api-test/branches", map[string]any{"name": "child-b", "from": "parent-b"})
	require.Equal(t, http.StatusCreated, code)
	code, resp = do(t, router, "DELETE", "/api/v1/projects/api-test/branches/parent-b", nil)
	require.Equal(t, http.StatusConflict, code)
	assert.Contains(t, resp["error"], "child-a")
	assert.Contains(t, resp["error"], "child-b")
}

func TestAPI_PinFlow(t *testing.T) {
	dbName := fmt.Sprintf("argon_api_pin_test_%d", time.Now().UnixNano())
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", dbName)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = services.Client.Database(dbName).Drop(context.Background())
	})

	router := NewRouter(services)
	t.Cleanup(router.Shutdown)

	code, _ := do(t, router, "POST", "/api/v1/projects", map[string]string{"name": "pin-api"})
	require.Equal(t, http.StatusCreated, code)

	// Seed main through the public write surface.
	writer, err := services.WriterFor("pin-api", "main")
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		_, err := writer.Put(context.Background(), "docs", bson.M{"_id": fmt.Sprintf("d%d", i)})
		require.NoError(t, err)
	}

	// Pin the current head.
	code, resp := do(t, router, "POST", "/api/v1/projects/pin-api/pins",
		map[string]interface{}{"name": "dataset-v1", "note": "eval suite"})
	require.Equal(t, http.StatusCreated, code, "%v", resp)
	pinnedLSN := resp["lsn"].(float64)
	require.Positive(t, pinnedLSN)

	// Duplicate names conflict.
	code, _ = do(t, router, "POST", "/api/v1/projects/pin-api/pins",
		map[string]interface{}{"name": "dataset-v1"})
	require.Equal(t, http.StatusConflict, code)

	// The branch moves on; the pin does not.
	_, err = writer.Put(context.Background(), "docs", bson.M{"_id": "later"})
	require.NoError(t, err)

	code, resp = do(t, router, "GET", "/api/v1/projects/pin-api/pins", nil)
	require.Equal(t, http.StatusOK, code)
	require.Len(t, resp["pins"], 1)

	// A sandbox forked from the pin starts at exactly the pinned state.
	code, resp = do(t, router, "POST", "/api/v1/projects/pin-api/pins/dataset-v1/sandboxes",
		map[string]interface{}{"ttl_minutes": 15})
	require.Equal(t, http.StatusCreated, code, "%v", resp)
	assert.EqualValues(t, pinnedLSN, resp["fork_lsn"])
	sandboxName := resp["branch"].(string)
	connStr := resp["connection_string"].(string)
	t.Cleanup(func() {
		branch, err := services.Branches.GetBranch(mustProjectID(t, services, "pin-api"), sandboxName)
		if err == nil && branch.PhysicalDB != "" {
			_ = services.Client.Database(branch.PhysicalDB).Drop(context.Background())
		}
	})

	client, err := mongo.Connect(context.Background(), options.Client().ApplyURI(connStr))
	require.NoError(t, err)
	defer func() { _ = client.Disconnect(context.Background()) }()
	count, err := client.Database(dbFromURI(connStr)).Collection("docs").CountDocuments(context.Background(), bson.M{})
	require.NoError(t, err)
	assert.EqualValues(t, 3, count, "the sandbox sees the pinned state, not the later write")

	// A pinned branch refuses deletion until the pin is gone.
	code, resp = do(t, router, "DELETE", "/api/v1/projects/pin-api/pins/dataset-v1", nil)
	require.Equal(t, http.StatusOK, code, "%v", resp)
	code, _ = do(t, router, "DELETE", "/api/v1/projects/pin-api/pins/dataset-v1", nil)
	require.Equal(t, http.StatusNotFound, code)
}

func TestAPI_ConsoleReadSurface(t *testing.T) {
	dbName := fmt.Sprintf("argon_api_console_test_%d", time.Now().UnixNano())
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", dbName)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = services.Client.Database(dbName).Drop(context.Background())
	})

	router := NewRouter(services)
	t.Cleanup(router.Shutdown)

	// Meta and status come up before any data exists.
	code, resp := do(t, router, "GET", "/api/v1/meta", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, Version, resp["version"])
	assert.Equal(t, false, resp["read_only"])
	code, resp = do(t, router, "GET", "/api/v1/status/ingesters", nil)
	require.Equal(t, http.StatusOK, code)
	assert.EqualValues(t, 0, resp["count"])

	// Seed history from two actors through the public write surface.
	code, _ = do(t, router, "POST", "/api/v1/projects", map[string]string{"name": "console-api"})
	require.Equal(t, http.StatusCreated, code)
	writer, err := services.WriterFor("console-api", "main")
	require.NoError(t, err)
	writer.SetActor("agent:a")
	var secondLSN int64
	for i := 0; i < 3; i++ {
		lsn, err := writer.Put(context.Background(), "notes", bson.M{"_id": fmt.Sprintf("n%d", i)})
		require.NoError(t, err)
		if i == 1 {
			secondLSN = lsn
		}
	}
	writer.SetActor("agent:b")
	_, err = writer.Put(context.Background(), "notes", bson.M{"_id": "n3"})
	require.NoError(t, err)
	_, err = writer.Put(context.Background(), "orders", bson.M{"_id": "o1"})
	require.NoError(t, err)

	// The timeline reads newest-first and pages by limit.
	code, resp = do(t, router, "GET", "/api/v1/projects/console-api/branches/main/entries?limit=2", nil)
	require.Equal(t, http.StatusOK, code)
	entries := resp["entries"].([]interface{})
	require.Len(t, entries, 2)
	assert.Equal(t, true, resp["has_more"])
	first := entries[0].(map[string]interface{})
	second := entries[1].(map[string]interface{})
	assert.Greater(t, first["lsn"].(float64), second["lsn"].(float64))

	// Actor and collection filters.
	code, resp = do(t, router, "GET", "/api/v1/projects/console-api/branches/main/entries?actor=agent:b", nil)
	require.Equal(t, http.StatusOK, code)
	entries = resp["entries"].([]interface{})
	require.Len(t, entries, 2)
	for _, e := range entries {
		assert.Equal(t, "agent:b", e.(map[string]interface{})["actor"])
	}
	code, resp = do(t, router, "GET", "/api/v1/projects/console-api/branches/main/entries?collection=orders&order=asc", nil)
	require.Equal(t, http.StatusOK, code)
	require.Len(t, resp["entries"], 1)

	// Time-travel summary at head, then a collection at an earlier LSN.
	code, resp = do(t, router, "GET", "/api/v1/projects/console-api/branches/main/time-travel/query", nil)
	require.Equal(t, http.StatusOK, code)
	collections := resp["collections"].(map[string]interface{})
	assert.EqualValues(t, 4, collections["notes"])
	assert.EqualValues(t, 1, collections["orders"])

	path := fmt.Sprintf("/api/v1/projects/console-api/branches/main/time-travel/query?collection=notes&lsn=%d", secondLSN)
	code, resp = do(t, router, "GET", path, nil)
	require.Equal(t, http.StatusOK, code)
	assert.EqualValues(t, 2, resp["total"])
	code, resp = do(t, router, "GET", path+"&skip=1&limit=1", nil)
	require.Equal(t, http.StatusOK, code)
	require.Len(t, resp["documents"], 1)

	// A page size or start out of range is refused, not adjusted.
	for query, want := range map[string]string{
		"limit=0": "limit must be between 1 and 500", "limit=-1": "limit must be between 1 and 500",
		"limit=501": "limit must be between 1 and 500", "skip=-1": "skip must be at least 0",
	} {
		code, resp = do(t, router, "GET", path+"&"+query, nil)
		require.Equal(t, http.StatusBadRequest, code, query)
		assert.Contains(t, resp["error"], want, query)
	}
	for limit, want := range map[string]int{"1": 1, "500": 2} {
		code, resp = do(t, router, "GET", path+"&limit="+limit, nil)
		require.Equal(t, http.StatusOK, code, limit)
		require.Len(t, resp["documents"], want, limit)
	}

	// Beyond the head is an error, stated plainly.
	code, resp = do(t, router, "GET", "/api/v1/projects/console-api/branches/main/time-travel/query?lsn=99999", nil)
	require.Equal(t, http.StatusBadRequest, code)
	assert.Contains(t, resp["error"], "beyond")

	// Merge plans are listable and fetchable once previewed.
	code, _ = do(t, router, "POST", "/api/v1/projects/console-api/branches", map[string]string{"name": "exp", "from": "main"})
	require.Equal(t, http.StatusCreated, code)
	expWriter, err := services.WriterFor("console-api", "exp")
	require.NoError(t, err)
	_, err = expWriter.Put(context.Background(), "notes", bson.M{"_id": "exp1"})
	require.NoError(t, err)
	code, resp = do(t, router, "POST", "/api/v1/projects/console-api/branches/exp/merge-preview", nil)
	require.Equal(t, http.StatusCreated, code)
	planID := resp["id"].(string)

	code, resp = do(t, router, "GET", "/api/v1/merge-plans?project=console-api", nil)
	require.Equal(t, http.StatusOK, code)
	require.Len(t, resp["plans"], 1)
	code, resp = do(t, router, "GET", "/api/v1/merge-plans/"+planID, nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, planID, resp["id"])
	code, _ = do(t, router, "GET", "/api/v1/merge-plans", nil)
	require.Equal(t, http.StatusBadRequest, code)
	code, _ = do(t, router, "GET", "/api/v1/merge-plans/not-a-hex-id", nil)
	require.Equal(t, http.StatusBadRequest, code)

	// Sandbox lifecycle: list shows the TTL, extend moves it, keep clears
	// it, discard removes the branch.
	code, resp = do(t, router, "POST", "/api/v1/projects/console-api/sandboxes",
		map[string]interface{}{"name": "box", "ttl_minutes": 5})
	require.Equal(t, http.StatusCreated, code, "%v", resp)
	t.Cleanup(func() {
		branch, err := services.Branches.GetBranch(mustProjectID(t, services, "console-api"), "box")
		if err == nil && branch.PhysicalDB != "" {
			_ = services.Client.Database(branch.PhysicalDB).Drop(context.Background())
		}
	})

	code, resp = do(t, router, "GET", "/api/v1/projects/console-api/sandboxes", nil)
	require.Equal(t, http.StatusOK, code)
	boxes := resp["sandboxes"].([]interface{})
	require.Len(t, boxes, 1)
	box := boxes[0].(map[string]interface{})
	assert.NotEmpty(t, box["connection_string"])
	assert.NotNil(t, box["branch"].(map[string]interface{})["expires_at"])

	// The supervised ingester shows up in status.
	code, resp = do(t, router, "GET", "/api/v1/status/ingesters", nil)
	require.Equal(t, http.StatusOK, code)
	assert.EqualValues(t, 1, resp["count"])
	assertIngesterTimes(t, router)

	code, resp = do(t, router, "POST", "/api/v1/projects/console-api/sandboxes/box/extend",
		map[string]interface{}{"ttl_minutes": 60})
	require.Equal(t, http.StatusOK, code, "%v", resp)
	assert.NotEmpty(t, resp["expires_at"])
	for _, ttlMinutes := range []float64{0, -1} {
		code, _ = do(t, router, "POST", "/api/v1/projects/console-api/sandboxes/box/extend",
			map[string]interface{}{"ttl_minutes": ttlMinutes})
		require.Equal(t, http.StatusBadRequest, code, "ttl_minutes=%v", ttlMinutes)
	}

	code, _ = do(t, router, "POST", "/api/v1/projects/console-api/sandboxes/box/keep", nil)
	require.Equal(t, http.StatusOK, code)
	code, resp = do(t, router, "GET", "/api/v1/projects/console-api/sandboxes", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Len(t, resp["sandboxes"], 0, "keep converts the sandbox into an ordinary branch")

	code, _ = do(t, router, "DELETE", "/api/v1/projects/console-api/sandboxes/box", nil)
	require.Equal(t, http.StatusOK, code)
	code, _ = do(t, router, "GET", "/api/v1/projects/console-api/branches/box", nil)
	require.Equal(t, http.StatusNotFound, code)

	// An ordinary branch is refused there, and deleted as a branch.
	const work = "/api/v1/projects/console-api/branches/work"
	code, resp = do(t, router, "POST", "/api/v1/projects/console-api/branches", map[string]interface{}{"name": "work"})
	require.Equal(t, http.StatusCreated, code, "%v", resp)
	code, resp = do(t, router, "DELETE", "/api/v1/projects/console-api/sandboxes/work", nil)
	require.Equal(t, http.StatusConflict, code)
	assert.Contains(t, resp["error"], "branch work is not a sandbox")
	code, _ = do(t, router, "GET", work, nil)
	require.Equal(t, http.StatusOK, code, "the branch still exists")
	code, _ = do(t, router, "DELETE", work, nil)
	require.Equal(t, http.StatusOK, code)
}

// assertIngesterTimes checks the raw status body: a timestamp without a value
// is left out instead of reported as year 1, and every one present is UTC.
func assertIngesterTimes(t *testing.T, router http.Handler) {
	t.Helper()
	req := httptest.NewRequest("GET", "http://localhost/api/v1/status/ingesters", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	assert.NotContains(t, body, "0001-01-01", "unset timestamps must be omitted")
	times := regexp.MustCompile(`"(\w+_(?:at|since))":"([^"]*)"`).FindAllStringSubmatch(body, -1)
	require.NotEmpty(t, times, "body: %s", body)
	for _, field := range times {
		assert.True(t, strings.HasSuffix(field[2], "Z"), "%s = %s is not UTC", field[1], field[2])
	}
}

func TestAPI_TokenReadOnlyAndCORS(t *testing.T) {
	dbName := fmt.Sprintf("argon_api_guard_test_%d", time.Now().UnixNano())
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", dbName)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = services.Client.Database(dbName).Drop(context.Background())
	})

	router := NewRouterWith(services, Options{Token: "sesame", ReadOnly: true, Version: "test", CORSOrigins: "http://localhost:5173"})
	t.Cleanup(router.Shutdown)

	// Meta stays open so a client can discover it needs a token.
	code, resp := do(t, router, "GET", "/api/v1/meta", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, true, resp["read_only"])
	assert.Equal(t, "test", resp["version"])

	// Everything else requires the bearer token.
	code, _ = do(t, router, "GET", "/api/v1/projects", nil)
	require.Equal(t, http.StatusUnauthorized, code)

	req := httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer sesame")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	// Read-only rejects writes even with a valid token.
	req = httptest.NewRequest("POST", "/api/v1/projects", bytes.NewBufferString(`{"name":"nope"}`))
	req.Header.Set("Authorization", "Bearer sesame")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)

	// CORS preflight passes without a token and echoes the origin.
	req = httptest.NewRequest("OPTIONS", "/api/v1/projects", nil)
	req.Header.Set("Origin", "http://localhost:5173")
	req.Header.Set("Access-Control-Request-Method", "GET")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code)
	assert.Equal(t, "http://localhost:5173", rec.Header().Get("Access-Control-Allow-Origin"))
	assert.Contains(t, rec.Header().Get("Access-Control-Allow-Headers"), "Authorization")

	// The embedded UI serves without a token: assets are public, data is
	// not. Unknown non-API paths fall back to the SPA entry point.
	for _, path := range []string{"/", "/projects/whatever"} {
		req = httptest.NewRequest("GET", path, nil)
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, path)
		assert.Contains(t, rec.Header().Get("Content-Type"), "text/html", path)
	}

	// Unknown API paths stay JSON 404s, not HTML.
	req = httptest.NewRequest("GET", "/api/v1/nope", nil)
	req.Header.Set("Authorization", "Bearer sesame")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Header().Get("Content-Type"), "application/json")
}

func TestAPI_RestartReattachesIngesters(t *testing.T) {
	dbName := fmt.Sprintf("argon_api_restart_test_%d", time.Now().UnixNano())
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", dbName)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = services.Client.Database(dbName).Drop(context.Background())
	})

	router := NewRouter(services)
	code, _ := do(t, router, "POST", "/api/v1/projects", map[string]string{"name": "restart-test"})
	require.Equal(t, http.StatusCreated, code)
	code, resp := do(t, router, "POST", "/api/v1/projects/restart-test/branches/main/checkout", nil)
	require.Equal(t, http.StatusOK, code, "%v", resp)
	connStr := resp["connection_string"].(string)
	t.Cleanup(func() {
		branch, err := services.Branches.GetBranch(mustProjectID(t, services, "restart-test"), "main")
		if err == nil && branch.PhysicalDB != "" {
			_ = services.Client.Database(branch.PhysicalDB).Drop(context.Background())
		}
	})

	// Wait for the ingester to checkpoint its stream position, then the
	// process "dies": supervision is gone, the branch stays live.
	state := services.Client.Database(dbName).Collection("wal_ingest_state")
	deadlineToken := time.Now().Add(10 * time.Second)
	for {
		n, err := state.CountDocuments(context.Background(), bson.M{})
		require.NoError(t, err)
		if n > 0 {
			break
		}
		require.True(t, time.Now().Before(deadlineToken), "ingester never checkpointed")
		time.Sleep(100 * time.Millisecond)
	}
	router.Shutdown()

	// A write lands while nobody is watching.
	client, err := mongo.Connect(context.Background(), options.Client().ApplyURI(connStr))
	require.NoError(t, err)
	defer func() { _ = client.Disconnect(context.Background()) }()
	_, err = client.Database(dbFromURI(connStr)).Collection("notes").
		InsertOne(context.Background(), bson.M{"_id": "orphan", "text": "written while down"})
	require.NoError(t, err)

	// A new router re-attaches and catches up from the resume token.
	router2 := NewRouter(services)
	t.Cleanup(router2.Shutdown)
	projectID := mustProjectID(t, services, "restart-test")
	branch, err := services.Branches.GetBranch(projectID, "main")
	require.NoError(t, err)
	deadline := time.Now().Add(20 * time.Second)
	for {
		b, err := services.Branches.GetBranchByID(branch.ID)
		require.NoError(t, err)
		entries, err := services.WAL.GetBranchEntries(branch.ID, "notes", 0, b.HeadLSN)
		require.NoError(t, err)
		if len(entries) >= 1 {
			break
		}
		require.True(t, time.Now().Before(deadline),
			"restarted router never caught up on the unsupervised write")
		time.Sleep(100 * time.Millisecond)
	}
}

// One sandbox whose capture cannot run must not hide the others: the list
// answers, marks that sandbox with its capture error and withholds its
// connection string, and it can still be discarded from there.
func TestAPI_SandboxListKeepsADegradedSandbox(t *testing.T) {
	dbName := fmt.Sprintf("argon_api_degraded_test_%d", time.Now().UnixNano())
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", dbName)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = services.Client.Database(dbName).Drop(context.Background())
	})
	router := NewRouter(services)
	t.Cleanup(router.Shutdown)

	code, _ := do(t, router, "POST", "/api/v1/projects", map[string]string{"name": "degraded"})
	require.Equal(t, http.StatusCreated, code)
	writer, err := services.WriterFor("degraded", "main")
	require.NoError(t, err)
	_, err = writer.Put(context.Background(), "tickets", bson.M{"_id": "T-1"})
	require.NoError(t, err)

	physical := map[string]string{}
	for _, name := range []string{"broken", "healthy"} {
		code, resp := do(t, router, "POST", "/api/v1/projects/degraded/sandboxes",
			map[string]interface{}{"name": name, "ttl_minutes": 30})
		require.Equal(t, http.StatusCreated, code, "%v", resp)
		physical[name] = dbFromURI(resp["connection_string"].(string))
	}
	t.Cleanup(func() {
		for _, db := range physical {
			_ = services.Client.Database(db).Drop(context.Background())
		}
	})

	// A drop is not captured, so the branch's capture becomes degraded.
	require.NoError(t, services.Client.Database(physical["broken"]).Collection("tickets").Drop(context.Background()))
	brokenID := func() string {
		branch, err := services.Branches.GetBranch(mustProjectID(t, services, "degraded"), "broken")
		require.NoError(t, err)
		return branch.ID
	}()
	require.Eventually(t, func() bool {
		for _, status := range services.Ingest.Statuses() {
			if status.BranchID == brokenID {
				return status.State == "degraded"
			}
		}
		return false
	}, 20*time.Second, 100*time.Millisecond, "capture of the broken sandbox never degraded")

	code, resp := do(t, router, "GET", "/api/v1/projects/degraded/sandboxes", nil)
	require.Equal(t, http.StatusOK, code, "%v", resp)
	boxes := map[string]map[string]interface{}{}
	for _, item := range resp["sandboxes"].([]interface{}) {
		box := item.(map[string]interface{})
		boxes[box["branch"].(map[string]interface{})["name"].(string)] = box
	}
	require.Len(t, boxes, 2)
	assert.Contains(t, boxes["broken"]["capture_error"], "not captured")
	assert.NotContains(t, boxes["broken"], "connection_string")
	assert.NotEmpty(t, boxes["healthy"]["connection_string"])
	assert.NotContains(t, boxes["healthy"], "capture_error")

	code, resp = do(t, router, "DELETE", "/api/v1/projects/degraded/sandboxes/broken", nil)
	require.Equal(t, http.StatusOK, code, "%v", resp)
	code, resp = do(t, router, "GET", "/api/v1/projects/degraded/sandboxes", nil)
	require.Equal(t, http.StatusOK, code, "%v", resp)
	require.Len(t, resp["sandboxes"], 1)
}

func mustProjectID(t *testing.T, services *walcli.Services, name string) string {
	t.Helper()
	p, err := services.Projects.GetProjectByName(name)
	require.NoError(t, err)
	return p.ID
}

// dbFromURI extracts the database path segment of a mongodb URI.
func dbFromURI(uri string) string {
	// mongodb://host[:port]/db[?opts]
	rest := uri[len("mongodb://"):]
	slash := -1
	for i := 0; i < len(rest); i++ {
		if rest[i] == '/' {
			slash = i
			break
		}
	}
	if slash < 0 {
		return ""
	}
	db := rest[slash+1:]
	for i := 0; i < len(db); i++ {
		if db[i] == '?' {
			return db[:i]
		}
	}
	return db
}

// A sandbox that cannot be created as asked is a client-side outcome: a
// taken name is a conflict, and a credential on a deployment that does not
// enforce authentication cannot be issued. Neither is a server error.
func TestAPI_SandboxCreateRefusalStatuses(t *testing.T) {
	dbName := fmt.Sprintf("argon_api_test_%d", time.Now().UnixNano())
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", dbName)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = services.Client.Database(dbName).Drop(context.Background())
	})
	router := NewRouter(services)
	t.Cleanup(router.Shutdown)
	code, _ := do(t, router, "POST", "/api/v1/projects", map[string]string{"name": "refusals"})
	require.Equal(t, http.StatusCreated, code)
	const path = "/api/v1/projects/refusals/sandboxes"

	code, resp := do(t, router, "POST", path, map[string]any{"name": "box"})
	require.Equal(t, http.StatusCreated, code, "%v", resp["error"])
	code, resp = do(t, router, "POST", path, map[string]any{"name": "box"})
	require.Equal(t, http.StatusConflict, code)
	require.Contains(t, resp["error"], "already exists")

	code, resp = do(t, router, "POST", path, map[string]any{"name": "scoped", "credential": true})
	require.Equal(t, http.StatusUnprocessableEntity, code)
	require.Contains(t, resp["error"], "does not enforce authentication")
}

func TestCreateProjectAndBranchRejectBlankNames(t *testing.T) {
	dbName := fmt.Sprintf("argon_api_blank_%d", time.Now().UnixNano())
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", dbName)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = services.Client.Database(dbName).Drop(context.Background())
	})
	router := NewRouter(services)
	t.Cleanup(router.Shutdown)

	// An empty name fails binding; a whitespace-only name reaches the
	// service and comes back with the shared blank-name message.
	code, _ := do(t, router, "POST", "/api/v1/projects", map[string]string{"name": ""})
	require.Equal(t, http.StatusBadRequest, code)
	code, resp := do(t, router, "POST", "/api/v1/projects", map[string]string{"name": "  "})
	require.Equal(t, http.StatusBadRequest, code, "%v", resp)
	require.Contains(t, resp["error"], "project name must not be empty")
	code, resp = do(t, router, "POST", "/api/v1/projects", map[string]string{"name": "blankname"})
	require.Equal(t, http.StatusCreated, code, "%v", resp)
	code, _ = do(t, router, "POST", "/api/v1/projects/blankname/branches", map[string]string{"name": ""})
	require.Equal(t, http.StatusBadRequest, code)
	code, resp = do(t, router, "POST", "/api/v1/projects/blankname/branches", map[string]string{"name": "  "})
	require.Equal(t, http.StatusBadRequest, code, "%v", resp)
	require.Contains(t, resp["error"], "branch name must not be empty")
}

func TestCheckoutAgainLeavesOutTheCounts(t *testing.T) {
	dbName := fmt.Sprintf("argon_api_checkout_again_%d", time.Now().UnixNano())
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", dbName)
	require.NoError(t, err)
	t.Cleanup(func() { _ = services.Client.Database(dbName).Drop(context.Background()) })
	router := NewRouter(services)
	t.Cleanup(router.Shutdown)
	code, _ := do(t, router, "POST", "/api/v1/projects", map[string]string{"name": "again"})
	require.Equal(t, http.StatusCreated, code)
	writer, err := services.WriterFor("again", "main")
	require.NoError(t, err)
	_, err = writer.Put(context.Background(), "docs", bson.M{"_id": "d1"})
	require.NoError(t, err)

	code, first := do(t, router, "POST", "/api/v1/projects/again/branches/main/checkout", nil)
	require.Equal(t, http.StatusOK, code, "%v", first)
	t.Cleanup(func() { _ = services.Client.Database(first["physical_db"].(string)).Drop(context.Background()) })
	require.EqualValues(t, 1, first["collections"])
	require.EqualValues(t, 1, first["documents"])
	require.NotContains(t, first, "already_checked_out")

	code, again := do(t, router, "POST", "/api/v1/projects/again/branches/main/checkout", nil)
	require.Equal(t, http.StatusOK, code, "%v", again)
	require.Equal(t, true, again["already_checked_out"])
	require.Equal(t, first["connection_string"], again["connection_string"])
	for _, count := range []string{"collections", "documents", "indexes", "index_notes"} {
		require.NotContains(t, again, count)
	}
}

func TestPinBranchRejectsBlankName(t *testing.T) {
	dbName := fmt.Sprintf("argon_api_blankpin_%d", time.Now().UnixNano())
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", dbName)
	require.NoError(t, err)
	t.Cleanup(func() { _ = services.Client.Database(dbName).Drop(context.Background()) })
	router := NewRouter(services)
	t.Cleanup(router.Shutdown)
	code, _ := do(t, router, "POST", "/api/v1/projects", map[string]string{"name": "blankpin"})
	require.Equal(t, http.StatusCreated, code)
	writer, err := services.WriterFor("blankpin", "main")
	require.NoError(t, err)
	_, err = writer.Put(context.Background(), "docs", bson.M{"_id": "d1"})
	require.NoError(t, err)
	code, resp := do(t, router, "POST", "/api/v1/projects/blankpin/pins", map[string]interface{}{"name": "v1"})
	require.Equal(t, http.StatusCreated, code, "%v", resp)
	code, resp = do(t, router, "POST", "/api/v1/projects/blankpin/pins/v1/branches", map[string]string{"name": "  "})
	require.Equal(t, http.StatusBadRequest, code, "%v", resp)
	require.Contains(t, resp["error"], "branch name must not be empty")
}

// Use the same stored values for diff and time travel. Test the pointer and
// literal keys in separate reads so a bad pointer cannot mask lost markers.
func TestAPI_CanonicalDocumentPaths(t *testing.T) {
	db := "argon_api_ejson_" + primitive.NewObjectID().Hex()
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", db)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = services.Client.Database(db).Drop(context.Background())
		_ = services.Client.Disconnect(context.Background())
	})
	router := NewRouter(services)
	t.Cleanup(router.Shutdown)
	project, err := services.Projects.CreateProject("ejson")
	require.NoError(t, err)
	main, err := services.Branches.GetBranch(project.ID, "main")
	require.NoError(t, err)
	_, err = services.Branches.CreateBranch(project.ID, "work", main.ID)
	require.NoError(t, err)
	writer, err := services.WriterFor(project.Name, "work")
	require.NoError(t, err)
	prefix := "/api/v1/projects/ejson/branches/work"

	t.Run("literal keys", func(t *testing.T) {
		oid := primitive.NewObjectID()
		_, err := writer.Put(t.Context(), "docs", bson.M{
			"_id": "one", "actual": oid,
			"literal": bson.M{"$oid": oid.Hex()},
			"a.b":     bson.A{bson.M{"$date": "literal"}},
		})
		require.NoError(t, err)
		code, diff := doRaw(t, router, http.MethodGet, prefix+"/diff?format=ejson", nil)
		require.Equal(t, http.StatusOK, code)
		var changes []struct {
			Document json.RawMessage
			Paths    []string `json:"literal_dollar_paths"`
		}
		require.NoError(t, json.Unmarshal(diff["changes"], &changes))
		require.Len(t, changes, 1)
		assert.ElementsMatch(t, []string{`document.literal`, `document.a\.b.0`}, changes[0].Paths)

		code, query := doRaw(t, router, http.MethodGet, prefix+"/time-travel/query?collection=docs&format=ejson", nil)
		require.Equal(t, http.StatusOK, code)
		var docs []json.RawMessage
		require.NoError(t, json.Unmarshal(query["documents"], &docs))
		require.Len(t, docs, 1)
		assert.JSONEq(t, string(changes[0].Document), string(docs[0]))
		var paths []string
		require.NoError(t, json.Unmarshal(query["literal_dollar_paths"], &paths))
		assert.ElementsMatch(t, []string{`documents.0.literal`, `documents.0.a\.b.0`}, paths)
	})

	t.Run("DBPointer namespace", func(t *testing.T) {
		want := primitive.DBPointer{DB: `test"db\collection`, Pointer: primitive.NewObjectID()}
		_, err := writer.Put(t.Context(), "pointers", bson.M{"_id": "one", "pointer": want})
		require.NoError(t, err)
		code, query := doRaw(t, router, http.MethodGet, prefix+"/time-travel/query?collection=pointers&format=ejson", nil)
		require.Equal(t, http.StatusOK, code)
		var docs []json.RawMessage
		require.NoError(t, json.Unmarshal(query["documents"], &docs))
		require.Len(t, docs, 1)
		var decoded bson.M
		require.NoError(t, bson.UnmarshalExtJSON(docs[0], true, &decoded))
		assert.Equal(t, want, decoded["pointer"])
		assert.NotContains(t, query, "literal_dollar_paths", "type wrappers aren't literal documents")
	})

	t.Run("format and resource errors", func(t *testing.T) {
		for _, route := range []string{"/diff", "/time-travel/query"} {
			missing := "/api/v1/projects/ejson/branches/missing" + route
			for _, format := range []string{"ejson", "bogus"} {
				status, body := do(t, router, http.MethodGet, missing+"?format="+format, nil)
				assert.Equal(t, http.StatusNotFound, status)
				assert.NotEmpty(t, body["error"])
			}
			status, body := do(t, router, http.MethodGet, prefix+route+"?format=bogus", nil)
			assert.Equal(t, http.StatusBadRequest, status)
			assert.Contains(t, body["error"], "invalid format")
		}
	})
}

// keep is for sandboxes, so it refuses main and a sandbox kept already.
// release on a branch that is not checked out answers 200 and says so.
func TestAPI_KeepAndReleaseReportWhatTheyDid(t *testing.T) {
	dbName := fmt.Sprintf("argon_api_keep_release_test_%d", time.Now().UnixNano())
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", dbName)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = services.Client.Database(dbName).Drop(context.Background())
	})
	router := NewRouter(services)
	t.Cleanup(router.Shutdown)

	code, _ := do(t, router, "POST", "/api/v1/projects", map[string]string{"name": "keeprel"})
	require.Equal(t, http.StatusCreated, code)

	code, resp := do(t, router, "POST", "/api/v1/projects/keeprel/sandboxes/main/keep", nil)
	require.Equal(t, http.StatusConflict, code, "%v", resp)
	assert.Contains(t, fmt.Sprint(resp), "not a sandbox (no TTL)")

	code, resp = do(t, router, "POST", "/api/v1/projects/keeprel/sandboxes",
		map[string]interface{}{"name": "box", "ttl_minutes": 30})
	require.Equal(t, http.StatusCreated, code, "%v", resp)
	physical := dbFromURI(resp["connection_string"].(string))
	t.Cleanup(func() { _ = services.Client.Database(physical).Drop(context.Background()) })
	code, resp = do(t, router, "POST", "/api/v1/projects/keeprel/sandboxes/box/keep", nil)
	require.Equal(t, http.StatusOK, code, "%v", resp)
	assert.Equal(t, true, resp["kept"])
	code, resp = do(t, router, "POST", "/api/v1/projects/keeprel/sandboxes/box/keep", nil)
	require.Equal(t, http.StatusConflict, code, "a second keep finds an ordinary branch: %v", resp)

	code, resp = do(t, router, "POST", "/api/v1/projects/keeprel/branches/main/release", nil)
	require.Equal(t, http.StatusOK, code, "%v", resp)
	assert.Equal(t, false, resp["released"])
	assert.Equal(t, "branch main is not checked out; nothing to release", resp["message"])
}

func TestAPI_PinLSNZeroIsNotTheHead(t *testing.T) {
	dbName := fmt.Sprintf("argon_api_pin_zero_test_%d", time.Now().UnixNano())
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", dbName)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = services.Client.Database(dbName).Drop(context.Background())
	})
	router := NewRouter(services)
	t.Cleanup(router.Shutdown)

	code, _ := do(t, router, "POST", "/api/v1/projects", map[string]string{"name": "zero"})
	require.Equal(t, http.StatusCreated, code)
	writer, err := services.WriterFor("zero", "main")
	require.NoError(t, err)
	head, err := writer.Put(context.Background(), "docs", bson.M{"_id": "d"})
	require.NoError(t, err)
	code, resp := do(t, router, "POST", "/api/v1/projects/zero/branches", map[string]string{"name": "fork", "from": "main"})
	require.Equal(t, http.StatusCreated, code, "%v", resp)

	pins := "/api/v1/projects/zero/pins"
	for name, tc := range map[string]struct {
		body map[string]any
		want int64
	}{
		"omitted": {map[string]any{}, head},
		"null":    {map[string]any{"lsn": nil}, head},
		"zero":    {map[string]any{"lsn": 0}, 0},
	} {
		tc.body["name"] = name
		code, resp = do(t, router, "POST", pins, tc.body)
		require.Equal(t, http.StatusCreated, code, "%s: %v", name, resp)
		assert.EqualValues(t, tc.want, resp["lsn"], name)
	}
	code, resp = do(t, router, "POST", pins, map[string]any{"name": "fork-zero", "branch": "fork", "lsn": 0})
	require.Equal(t, http.StatusConflict, code)
	assert.Contains(t, resp["error"], "outside branch range")
}
