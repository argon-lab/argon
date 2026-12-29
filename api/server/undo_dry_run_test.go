package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestUndoDryRunListsTheDocuments(t *testing.T) {
	metadata := "argon_api_undo_dry_run_" + primitive.NewObjectID().Hex()
	services, err := walcli.NewServicesAt("mongodb://localhost:27017", metadata)
	require.NoError(t, err)
	t.Cleanup(func() { _ = services.Client.Database(metadata).Drop(context.Background()) })
	_, err = services.Projects.CreateProject("shop")
	require.NoError(t, err)
	writer, err := services.WriterFor("shop", "main")
	require.NoError(t, err)
	var lsns []int64
	for _, doc := range []bson.M{{"_id": "both", "n": int64(1)}, {"_id": "new", "n": int64(2)}, {"_id": "both", "n": int64(3)}} {
		lsn, err := writer.Put(t.Context(), "q", doc)
		require.NoError(t, err)
		lsns = append(lsns, lsn)
	}
	router := NewRouter(services)
	t.Cleanup(router.Shutdown)
	const path = "/api/v1/projects/shop/branches/main/undo"
	body := map[string]any{"from_lsn": lsns[0], "to_lsn": lsns[1], "dry_run": true}

	for query, before := range map[string]string{
		"":              `{"_id":"new","n":2}`,
		"?format=ejson": `{"_id":"new","n":{"$numberLong":"2"}}`,
	} {
		code, resp := doRaw(t, router, http.MethodPost, path+query, body)
		require.Equal(t, http.StatusOK, code, "%s", resp)
		require.Equal(t, "1", string(resp["compensations"]), "the count stays a number")
		require.Equal(t, "1", string(resp["conflicts"]))
		require.Equal(t, "0", string(resp["unrecoverable"]))
		require.Equal(t, "true", string(resp["dry_run"]))

		var plan struct {
			Compensations []struct {
				DocumentID      string `json:"document_id"`
				Before, Restore json.RawMessage
			}
			Conflicts []struct {
				DocumentID string `json:"document_id"`
				AtLSN      int64  `json:"at_lsn"`
			}
			Unrecoverable []string
		}
		require.NoError(t, json.Unmarshal(resp["plan"], &plan))
		require.Len(t, plan.Compensations, 1)
		require.Equal(t, "new", plan.Compensations[0].DocumentID)
		require.JSONEq(t, before, string(plan.Compensations[0].Before))
		require.Equal(t, "null", string(plan.Compensations[0].Restore), "the undo deletes it")
		require.Len(t, plan.Conflicts, 1)
		require.Equal(t, "both", plan.Conflicts[0].DocumentID)
		require.Equal(t, lsns[2], plan.Conflicts[0].AtLSN)
		require.NotNil(t, plan.Unrecoverable, "an empty list, not null")
	}

	code, _ := doRaw(t, router, http.MethodPost, path+"?format=bogus", body)
	require.Equal(t, http.StatusBadRequest, code)
	body["dry_run"] = false
	code, _ = doRaw(t, router, http.MethodPost, path+"?format=ejson", body)
	require.Equal(t, http.StatusBadRequest, code, "refused before anything is applied")

	code, resp := doRaw(t, router, http.MethodPost, path, body)
	require.Equal(t, http.StatusOK, code, "%s", resp)
	require.NotContains(t, resp, "plan", "only a dry run has the plan")
	require.Equal(t, "1", string(resp["deleted"]))
}
