package wal

import (
	"encoding/json"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

// PlainJSON prepares a decoded BSON value for encoding/json, which writes a
// bson.D as a list of Key/Value structs. At any depth, an ordered document
// becomes a JSON object with its fields in the same order. Other types keep
// their plain JSON form. The value itself is not changed.
func PlainJSON(value any) any {
	switch v := value.(type) {
	case bson.D:
		return orderedObject(v)
	case bson.M:
		return PlainDocument(v)
	case bson.A:
		out := make(bson.A, len(v))
		for i, element := range v {
			out[i] = PlainJSON(element)
		}
		return out
	case primitive.CodeWithScope:
		v.Scope = PlainJSON(v.Scope)
		return v
	}
	return value
}

// PlainDocument is PlainJSON for a whole document. A nil document stays nil.
func PlainDocument(doc bson.M) bson.M {
	if doc == nil {
		return nil
	}
	out := make(bson.M, len(doc))
	for key, value := range doc {
		out[key] = PlainJSON(value)
	}
	return out
}

type orderedObject bson.D

func (o orderedObject) MarshalJSON() ([]byte, error) {
	out := []byte{'{'}
	for i, field := range o {
		if i > 0 {
			out = append(out, ',')
		}
		key, err := json.Marshal(field.Key)
		if err != nil {
			return nil, err
		}
		value, err := json.Marshal(PlainJSON(field.Value))
		if err != nil {
			return nil, err
		}
		out = append(out, key...)
		out = append(out, ':')
		out = append(out, value...)
	}
	return append(out, '}'), nil
}
