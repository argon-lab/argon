package walcli

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/argon-lab/argon/v2/internal/merge"
	"github.com/argon-lab/argon/v2/internal/wal"
	"go.mongodb.org/mongo-driver/bson"
)

// FormatDocumentID displays a document ID as compact Extended JSON in text
// output. String IDs are shown verbatim; undecodable keys stay visible.
func FormatDocumentID(key string) string {
	id, err := wal.DocumentIDValue(key)
	if err != nil {
		return key
	}
	if s, ok := id.(string); ok {
		return s
	}
	// The driver marshals a document, not a bare BSON value.
	encoded, err := bson.MarshalExtJSON(bson.D{{Key: "id", Value: id}}, false, false)
	if err != nil {
		return key
	}
	var wrapper struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(encoded, &wrapper); err != nil || len(wrapper.ID) == 0 {
		return key
	}
	return string(wrapper.ID)
}

// WriteMergePlanItems writes the changes and conflicts in a text preview.
func WriteMergePlanItems(w io.Writer, plan *merge.Plan, actionWidth int) {
	for _, change := range plan.Changes {
		action := "put"
		if change.Delete {
			action = "delete"
		}
		fmt.Fprintf(w, "  %-*s %s/%s\n", actionWidth, action, change.Collection, FormatDocumentID(change.DocumentID))
	}
	for _, conflict := range plan.Conflicts {
		fmt.Fprintf(w, "  CONFLICT %s/%s (both sides changed since the fork)\n",
			conflict.Collection, FormatDocumentID(conflict.DocumentID))
	}
}
