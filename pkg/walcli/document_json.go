package walcli

import (
	"encoding/json"
	"fmt"

	"github.com/argon-lab/argon/v2/internal/wal"
	"go.mongodb.org/mongo-driver/bson"
)

// PlainDocument prepares a document for plain JSON output, where an embedded
// document in _id must be an object like any other.
func PlainDocument(doc bson.M) bson.M {
	return wal.PlainDocument(doc)
}

// CanonicalDocumentJSON preserves BSON numeric widths and special types.
// The returned paths identify literal dollar-key documents relative to the supplied path segments,
// using the same notation as saved merge plans.
func CanonicalDocumentJSON(doc bson.M, segments ...string) (json.RawMessage, []string, error) {
	if doc == nil {
		return json.RawMessage("null"), nil, nil
	}
	raw, err := wal.MarshalDocument(doc)
	if err != nil {
		return nil, nil, fmt.Errorf("encode BSON document: %w", err)
	}
	var ordered bson.D
	if err := wal.UnmarshalDocument(raw, &ordered); err != nil {
		return nil, nil, fmt.Errorf("decode BSON document: %w", err)
	}
	var root string
	for _, key := range segments {
		root = wal.ExtendedJSONPath(root, key)
	}
	var paths []string
	out, err := bson.MarshalExtJSON(wal.PrepareExtendedJSON(ordered, root, &paths), true, false)
	if err != nil {
		return nil, nil, fmt.Errorf("encode Extended JSON document: %w", err)
	}
	if !json.Valid(out) {
		return nil, nil, fmt.Errorf("encode Extended JSON document: invalid JSON")
	}
	return out, paths, nil
}
