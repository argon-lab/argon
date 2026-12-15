package walcli

import (
	"bytes"
	"testing"

	"github.com/argon-lab/argon/v2/internal/merge"
	"github.com/argon-lab/argon/v2/internal/wal"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestMergePlanItemsText(t *testing.T) {
	oid := primitive.ObjectID{0x10, 0x20}
	hexString := oid.Hex()
	plan := &merge.Plan{
		Changes: []merge.Change{
			{Collection: "users", DocumentID: wal.DocumentIDString(int64(2))},
			{Collection: "users", DocumentID: wal.DocumentIDString(oid), Delete: true},
			{Collection: "users", DocumentID: wal.DocumentIDString(hexString)},
			{Collection: "users", DocumentID: wal.DocumentIDString(bson.D{{Key: "b", Value: 2}, {Key: "a", Value: 1}})},
		},
		Conflicts: []merge.Conflict{{Collection: "users", DocumentID: wal.DocumentIDString(int32(3))}},
	}
	var text bytes.Buffer
	WriteMergePlanItems(&text, plan, 6)
	require.Equal(t, "  put    users/2\n"+
		"  delete users/{\"$oid\":\""+oid.Hex()+"\"}\n"+
		"  put    users/"+hexString+"\n"+
		"  put    users/{\"b\":2,\"a\":1}\n"+
		"  CONFLICT users/3 (both sides changed since the fork)\n", text.String())
}

func TestFormatDocumentIDText(t *testing.T) {
	for _, id := range []string{"", "plain/path", "~argon:bson:literal", "{literal"} {
		require.Equal(t, id, FormatDocumentID(wal.DocumentIDString(id)))
	}
	require.Equal(t, "~argon:bson:unsupported", FormatDocumentID("~argon:bson:unsupported"))
}
