package wal_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"

	"github.com/argon-lab/argon/v2/internal/wal"
	"github.com/argon-lab/argon/v2/pkg/walcli"
)

// A quiesced import copies every document with the field order it has in the
// source. Order is part of the value of an embedded document: MongoDB matches
// {_id: {z: 1, a: 2}} and {_id: {a: 2, z: 1}} as two different keys.
func TestQuiescedImport_KeepsSourceFieldOrder(t *testing.T) {
	f := newFollowFixture(t, metadataDeploymentURI)
	ctx := t.Context()
	// Every document has enough fields, in an order that is not sorted, that
	// a copy through a Go map cannot reproduce all of them by chance.
	const count = 40
	docs := make([]any, count)
	for i := range docs {
		address := bson.D{{Key: "street", Value: "Main"}, {Key: "no", Value: int32(i)}, {Key: "city", Value: "Oslo"}}
		docs[i] = bson.D{
			{Key: "_id", Value: bson.D{{Key: "z", Value: int32(i)}, {Key: "a", Value: "x"}, {Key: "m", Value: true}}},
			{Key: "total", Value: int32(i)},
			{Key: "address", Value: address},
			{Key: "lines", Value: bson.A{bson.D{{Key: "sku", Value: "s"}, {Key: "qty", Value: int32(1)}, {Key: "note", Value: nil}}}},
			{Key: "customer", Value: "c"},
		}
	}
	_, err := f.source.Collection("orders").InsertMany(ctx, docs)
	require.NoError(t, err)
	// Batches smaller than the collection cover full batches and the last,
	// partial one.
	_, err = f.services.ImportDatabase(ctx, f.sourceURI, f.source.Name(), f.project, false, 7, true)
	require.NoError(t, err)

	co, err := f.services.Checkout.Checkout(ctx, f.main(t).ID)
	require.NoError(t, err)
	copied := f.services.Client.Database(co.PhysicalDB).Collection("orders")
	cursor, err := f.source.Collection("orders").Find(ctx, bson.D{})
	require.NoError(t, err)
	defer func() { require.NoError(t, cursor.Close(ctx)) }()
	seen := 0
	for cursor.Next(ctx) {
		original := cursor.Current
		found, err := copied.FindOne(ctx, bson.D{{Key: "_id", Value: original.Lookup("_id")}}).Raw()
		require.NoError(t, err, "look up the copy by the source's _id %s", original.Lookup("_id"))
		require.Equal(t, original, found)
		seen++
	}
	require.NoError(t, cursor.Err())
	require.Equal(t, count, seen)
}

// Two documents whose embedded _id differs only in field order are two
// documents, and a copy must keep both.
func TestQuiescedImport_KeepsIDsThatDifferOnlyInFieldOrder(t *testing.T) {
	f := newFollowFixture(t, metadataDeploymentURI)
	ctx := t.Context()
	const pairs = 20
	var docs []any
	for i := range pairs {
		n := int32(i)
		docs = append(docs,
			bson.D{{Key: "_id", Value: bson.D{{Key: "a", Value: n}, {Key: "b", Value: n}}}, {Key: "from", Value: "ab"}},
			bson.D{{Key: "_id", Value: bson.D{{Key: "b", Value: n}, {Key: "a", Value: n}}}, {Key: "from", Value: "ba"}},
		)
	}
	_, err := f.source.Collection("pairs").InsertMany(ctx, docs)
	require.NoError(t, err)
	_, err = f.services.ImportDatabase(ctx, f.sourceURI, f.source.Name(), f.project, false, 1000, true)
	require.NoError(t, err)

	main := f.main(t)
	state, err := f.services.Materializer.MaterializeCollection(main, "pairs")
	require.NoError(t, err)
	require.Len(t, state, 2*pairs)
	co, err := f.services.Checkout.Checkout(ctx, main.ID)
	require.NoError(t, err)
	copied := f.services.Client.Database(co.PhysicalDB).Collection("pairs")
	for _, doc := range docs {
		want := doc.(bson.D)
		var got bson.D
		require.NoError(t, copied.FindOne(ctx, bson.D{want[0]}).Decode(&got), "%v", want[0])
		require.Equal(t, want, got)
	}
}

// Both kinds of import store the same images of the same source, also for
// documents that a decode into a map would change or refuse.
func TestOnlineImport_StoresTheSameImagesAsQuiesced(t *testing.T) {
	f := newFollowFixture(t, reproSourceURI(t))
	ctx := t.Context()
	duplicate, err := bson.Marshal(bson.D{
		{Key: "_id", Value: "duplicate"}, {Key: "stock", Value: int32(1)}, {Key: "aisle", Value: "B"}, {Key: "stock", Value: int32(2)},
	})
	require.NoError(t, err)
	_, err = f.source.Collection("catalog").InsertMany(ctx, []any{
		bson.D{{Key: "_id", Value: nil}, {Key: "stock", Value: int32(9)}, {Key: "aisle", Value: "A"}},
		bson.Raw(duplicate),
		bson.D{{Key: "_id", Value: bson.D{}}, {Key: "z", Value: bson.D{{Key: "y", Value: int32(1)}, {Key: "b", Value: int32(2)}}}},
	})
	require.NoError(t, err)

	images := func(project string) map[string]bson.Raw {
		p, err := f.services.Projects.GetProjectByName(project)
		require.NoError(t, err)
		branch, err := f.services.Branches.GetBranch(p.ID, "main")
		require.NoError(t, err)
		rows, err := f.services.WAL.GetBranchEntries(branch.ID, "catalog", 0, branch.HeadLSN)
		require.NoError(t, err)
		found := map[string]bson.Raw{}
		for _, row := range rows {
			if row.Operation == wal.OpPut {
				found[row.DocumentID] = row.PostImage
			}
		}
		return found
	}
	_, err = f.services.ImportDatabase(ctx, f.sourceURI, f.source.Name(), f.project+"-quiesced", false, 1000, true)
	require.NoError(t, err)
	quiesced := images(f.project + "-quiesced")
	require.Len(t, quiesced, 3)
	require.Contains(t, quiesced, wal.DocumentIDString(nil))
	require.Equal(t, bson.Raw(duplicate), quiesced["duplicate"])

	f.importOnline(t, walcli.OnlineImport{})
	require.Equal(t, images(f.project), quiesced)
}
