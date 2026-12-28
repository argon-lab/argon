package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"github.com/go-playground/validator/v10"
)

// bindJSON keeps strict decoding local to these routes. Enabling it globally
// in Gin would also change unrelated handlers in an embedding application.
func bindJSON(c *gin.Context, target any) error {
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	// Only whitespace may follow the request. Never pass a second EOF
	// through to the handlers that allow an empty body.
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return errors.New("unexpected data after request body")
	}
	if binding.Validator != nil {
		return binding.Validator.ValidateStruct(target)
	}
	return nil
}

// bindErrorMessage turns an error from bindJSON into a message that is
// safe to show a user. It never exposes Go validator or encoding/json internals.
// target is the pointer that was bound; it maps Go field names to JSON names.
// The validator is left untouched, so other code in the process still sees
// the Go field names it always has.
func bindErrorMessage(err error, target any) string {
	var typeErr *json.UnmarshalTypeError
	var verrs validator.ValidationErrors
	switch {
	case errors.As(err, &verrs) && len(verrs) > 0:
		fe := verrs[0]
		name := jsonFieldName(target, fe.StructField())
		if fe.Tag() == "required" {
			return fmt.Sprintf("%s is required", name)
		}
		return fmt.Sprintf("%s is invalid", name)
	case errors.As(err, &typeErr):
		if typeErr.Field == "" {
			return "request body has an invalid type"
		}
		return fmt.Sprintf("%s must be a %s", typeErr.Field, jsonTypeName(typeErr.Type))
	}
	// encoding/json has no exported error type for unknown fields. Keep
	// its quoted field name, without exposing arbitrary decoder errors.
	if strings.HasPrefix(err.Error(), "json: unknown field ") {
		return strings.TrimPrefix(err.Error(), "json: ")
	}
	// Malformed JSON, an empty body, or anything else that is not a field-level error.
	return "request body is not valid JSON"
}

// jsonFieldName returns the JSON name of the top-level field goName in the
// struct that target points to. It falls back to goName when there is none.
func jsonFieldName(target any, goName string) string {
	t := reflect.TypeOf(target)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct {
		return goName
	}
	f, ok := t.FieldByName(goName)
	if !ok {
		return goName
	}
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	if name == "" || name == "-" {
		return goName
	}
	return name
}

func jsonTypeName(t reflect.Type) string {
	if t == nil {
		return "value"
	}
	switch t.Kind() {
	case reflect.Float32, reflect.Float64, reflect.Int, reflect.Int8, reflect.Int16,
		reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16,
		reflect.Uint32, reflect.Uint64:
		return "number"
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "boolean"
	case reflect.Slice, reflect.Array:
		return "array"
	case reflect.Map, reflect.Struct:
		return "object"
	default:
		return "value"
	}
}

// abortBindErr answers a malformed or invalid JSON request body with 400 and a
// plain message. target is the pointer that was passed to bindJSON.
func abortBindErr(c *gin.Context, err error, target any) {
	abortErr(c, http.StatusBadRequest, errors.New(bindErrorMessage(err, target)))
}
