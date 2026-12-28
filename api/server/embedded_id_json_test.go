package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestPlainJSONShowsAnEmbeddedIDAsAnObject(t *testing.T) {
	ctx := t.Context()
	metadata := "argon_api_embedded_id_" + primitive.NewObjectID().Hex()
	svc, err := walcli.NewServicesAt("mongodb://localhost:27017", metadata)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Client.Database(metadata).Drop(context.Background()) })
	project, err := svc.Projects.CreateProject("shop")
	require.NoError(t, err)
	main, err := svc.Branches.GetBranch(project.ID, "main")
	require.NoError(t, err)
	_, err = svc.Branches.CreateBranch(project.ID, "edits", main.ID)
	require.NoError(t, err)
	id := bson.D{{Key: "z", Value: 1}, {Key: "b", Value: bson.D{{Key: "c", Value: 2}}}}
	// The same document on both sides, so that the diff has a conflict, and
	// one more on the branch, so that it has a change.
	for branch, docs := range map[string][]bson.M{"main": {{"_id": id, "n": 1}}, "edits": {{"_id": id, "n": 2}, {"_id": bson.D{{Key: "new", Value: id}}}}} {
		writer, err := svc.WriterFor("shop", branch)
		require.NoError(t, err)
		for _, doc := range docs {
			_, err = writer.Put(ctx, "items", doc)
			require.NoError(t, err)
		}
	}
	router := NewRouter(svc)
	t.Cleanup(router.Shutdown)

	const object = `{"z":1,"b":{"c":2}}`
	for path, want := range map[string][]string{
		"time-travel/query?collection=items": {`"_id":` + object, `"_id":{"new":` + object + `}`},
		"diff":                               {`"ours":{"_id":` + object, `"theirs":{"_id":` + object, `"document_key":{"new":` + object + `}`},
	} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://localhost/api/v1/projects/shop/branches/edits/"+path, nil))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			for _, part := range want {
				require.Contains(t, rec.Body.String(), part)
			}
			require.NotContains(t, rec.Body.String(), `"Key":`)
		})
	}
}
