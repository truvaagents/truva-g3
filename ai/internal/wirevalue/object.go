package wirevalue

import (
	"encoding"
	"encoding/json"
	"reflect"
)

// Object reads a non-null JSON object represented by a string-keyed Go map.
// Typed maps get a shallow view. Values keep their original types and precision.
func Object(value any) (map[string]any, bool) {
	if fields, ok := value.(map[string]any); ok {
		return fields, fields != nil
	}
	v := reflect.ValueOf(value)
	if v.Kind() != reflect.Map || v.Type().Key().Kind() != reflect.String || v.IsNil() || hasCustomEncoding(value) {
		return nil, false
	}
	fields := make(map[string]any, v.Len())
	iter := v.MapRange()
	for iter.Next() {
		fields[iter.Key().String()] = iter.Value().Interface()
	}
	return fields, true
}

// String reads a string or named string without converting non-string values.
func String(value any) (string, bool) {
	if text, ok := value.(string); ok {
		return text, true
	}
	v := reflect.ValueOf(value)
	if v.Kind() != reflect.String || hasCustomEncoding(value) {
		return "", false
	}
	return v.String(), true
}

// These values can encode a different JSON type or content than their Go kind.
func hasCustomEncoding(value any) bool {
	switch value.(type) {
	case json.Marshaler, encoding.TextMarshaler, json.Number:
		return true
	default:
		return false
	}
}
