package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Keep recursive validation below encoding/json's much larger nesting ceiling.
// This is a wire-format invariant, not an application capacity knob.
const maxJSONNestingDepth = 64

// decodeStrict checks the wire before encoding/json can substitute malformed text.
func decodeStrict(reader io.Reader, max int, dst any) error {
	if reader == nil {
		return fmt.Errorf("JSON reader is required")
	}
	if max <= 0 || max == math.MaxInt {
		return fmt.Errorf("JSON byte limit must be positive and bounded")
	}
	target := reflect.ValueOf(dst)
	if !target.IsValid() || target.Kind() != reflect.Pointer || target.IsNil() {
		return fmt.Errorf("JSON destination must be a nonnil pointer")
	}
	data, err := io.ReadAll(io.LimitReader(reader, int64(max)+1))
	if err != nil {
		return fmt.Errorf("read JSON request: %w", err)
	}
	if len(data) > max {
		return fmt.Errorf("JSON request received at least %d bytes; allowed %d", len(data), max)
	}
	if !utf8.Valid(data) {
		return fmt.Errorf("JSON request is not valid UTF-8")
	}
	if err := validJSONStrings(data); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := checkJSONValue(decoder, 0); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return fmt.Errorf("request must contain exactly one JSON value")
	}
	if err := checkExactFields(data, target.Elem().Type()); err != nil {
		return err
	}
	decoder = json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	// Do not leave a partially decoded request in the caller on a type error.
	value := reflect.New(target.Elem().Type())
	if err := decoder.Decode(value.Interface()); err != nil {
		return fmt.Errorf("invalid JSON request: %w", err)
	}
	target.Elem().Set(value.Elem())
	return nil
}

func validJSONStrings(data []byte) error {
	for i := 0; i < len(data); i++ {
		if data[i] != '"' {
			continue
		}
		i++
		for ; i < len(data) && data[i] != '"'; i++ {
			if data[i] != '\\' {
				continue
			}
			i++
			if i >= len(data) {
				break
			}
			if data[i] != 'u' {
				continue
			}
			if i+4 >= len(data) {
				return fmt.Errorf("incomplete JSON Unicode escape")
			}
			v, err := strconv.ParseUint(string(data[i+1:i+5]), 16, 16)
			if err != nil {
				return fmt.Errorf("invalid JSON Unicode escape")
			}
			i += 4
			if v >= 0xdc00 && v <= 0xdfff {
				return fmt.Errorf("unpaired JSON low surrogate")
			}
			if v >= 0xd800 && v <= 0xdbff {
				if i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
					return fmt.Errorf("unpaired JSON high surrogate")
				}
				low, err := strconv.ParseUint(string(data[i+3:i+7]), 16, 16)
				if err != nil || low < 0xdc00 || low > 0xdfff {
					return fmt.Errorf("unpaired JSON high surrogate")
				}
				i += 6
			}
		}
	}
	return nil
}

func checkJSONValue(decoder *json.Decoder, depth int) error {
	// A protocol nesting invariant, not a repository capacity setting.
	if depth > maxJSONNestingDepth {
		return fmt.Errorf("JSON nesting exceeds %d levels", maxJSONNestingDepth)
	}
	token, err := decoder.Token()
	if err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok || seen[name] {
				return fmt.Errorf("duplicate or invalid JSON field")
			}
			seen[name] = true
			if err := checkJSONValue(decoder, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for decoder.More() {
			if err := checkJSONValue(decoder, depth+1); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unexpected JSON delimiter")
	}
	closing, err := decoder.Token()
	if err != nil {
		return err
	}
	if (delim == '{' && closing != json.Delim('}')) || (delim == '[' && closing != json.Delim(']')) {
		return fmt.Errorf("mismatched JSON delimiter")
	}
	return nil
}

func checkExactFields(data []byte, t reflect.Type) error {
	data = bytes.TrimSpace(data)
	if t == nil {
		return fmt.Errorf("JSON destination type is required")
	}
	for t.Kind() == reflect.Pointer {
		if bytes.Equal(data, []byte("null")) {
			return nil
		}
		t = t.Elem()
	}
	if t == reflect.TypeFor[json.RawMessage]() {
		return nil
	}
	if bytes.Equal(data, []byte("null")) && t.Kind() != reflect.Interface {
		return fmt.Errorf("JSON null is not a valid %s", t.Kind())
	}
	switch t.Kind() {
	case reflect.Struct:
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			return err
		}
		if fields == nil {
			return fmt.Errorf("JSON object cannot be null")
		}
		allowed := map[string]reflect.Type{}
		// The reply capability embeds its context fields. Include promoted
		// fields so the exact-name check accepts the same flat wire schema.
		for _, field := range reflect.VisibleFields(t) {
			name := strings.Split(field.Tag.Get("json"), ",")[0]
			if name != "" && name != "-" {
				allowed[name] = field.Type
			}
		}
		for name, value := range fields {
			ft, ok := allowed[name]
			if !ok {
				if len(name) > 128 {
					return fmt.Errorf("unknown JSON field with oversized name")
				}
				return fmt.Errorf("unknown JSON field %q", name)
			}
			if err := checkExactFields(value, ft); err != nil {
				return fmt.Errorf("field %q: %w", name, err)
			}
		}
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return nil
		}
		var values []json.RawMessage
		if err := json.Unmarshal(data, &values); err != nil {
			return err
		}
		for _, value := range values {
			if err := checkExactFields(value, t.Elem()); err != nil {
				return err
			}
		}
	case reflect.Map:
		var values map[string]json.RawMessage
		if err := json.Unmarshal(data, &values); err != nil {
			return err
		}
		for _, value := range values {
			if err := checkExactFields(value, t.Elem()); err != nil {
				return err
			}
		}
	}
	return nil
}
