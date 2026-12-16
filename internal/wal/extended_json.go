package wal

import (
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

var pathEscapes = strings.NewReplacer(`\`, `\\`, ".", `\.`)

// ExtendedJSONPath appends an escaped document key or array index.
func ExtendedJSONPath(parent, key string) string {
	if parent == "" {
		return pathEscapes.Replace(key)
	}
	return parent + "." + pathEscapes.Replace(key)
}

// PrepareExtendedJSON walks a freshly decoded ordered value in place. Mark BSON documents
// before constructing any Extended JSON wrappers, including inside code scopes.
func PrepareExtendedJSON(value any, path string, paths *[]string) any {
	switch v := value.(type) {
	case bson.D:
		marked := false
		for i, field := range v {
			if paths != nil && !marked && strings.HasPrefix(field.Key, "$") {
				*paths = append(*paths, path)
				marked = true
			}
			v[i].Value = PrepareExtendedJSON(field.Value, ExtendedJSONPath(path, field.Key), paths)
		}
	case bson.A:
		for i, element := range v {
			v[i] = PrepareExtendedJSON(element, ExtendedJSONPath(path, strconv.Itoa(i)), paths)
		}
	case primitive.CodeWithScope:
		v.Scope = PrepareExtendedJSON(v.Scope, path+".$scope", paths)
		return v
	case primitive.DBPointer:
		// The driver's DBPointer writer interpolates the namespace without
		// escaping it. An ordinary string element gets full JSON escaping.
		return bson.D{{Key: "$dbPointer", Value: bson.D{
			{Key: "$ref", Value: v.DB}, {Key: "$id", Value: v.Pointer},
		}}}
	}
	return value
}
