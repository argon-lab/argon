package wal

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestPlainJSONWritesOrderedDocumentsAsObjects(t *testing.T) {
	id := bson.D{{Key: "z", Value: 1}, {Key: "a\"<", Value: bson.D{{Key: "c", Value: bson.A{bson.D{{Key: "d", Value: nil}}, "x"}}}}, {Key: "e", Value: bson.D{}}}
	doc := bson.M{
		"_id":  id,
		"code": primitive.CodeWithScope{Code: "f", Scope: bson.D{{Key: "s", Value: int64(2)}}},
		"list": bson.A{bson.M{"in": bson.D{{Key: "k", Value: true}}}},
		"none": bson.A{},
		"oid":  primitive.ObjectID{1},
	}
	got, err := json.Marshal(PlainDocument(doc))
	require.NoError(t, err)
	require.Equal(t, `{"_id":{"z":1,"a\"\u003c":{"c":[{"d":null},"x"]},"e":{}},`+
		`"code":{"Code":"f","Scope":{"s":2}},"list":[{"in":{"k":true}}],"none":[],"oid":"010000000000000000000000"}`, string(got))
	require.IsType(t, bson.D{}, doc["_id"], "the document itself must not change")
	require.IsType(t, bson.D{}, id[1].Value)

	got, err = json.Marshal(PlainDocument(nil))
	require.NoError(t, err)
	require.Equal(t, "null", string(got))
}
