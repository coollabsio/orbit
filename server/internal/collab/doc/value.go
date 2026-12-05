// Package doc is the pure core of co-editing: BlockNote JSON <-> Yjs, the Markdown import,
// export and merge, and the link and file URL policy.
//
// JSON values have the shape encoding/json gives with UseNumber:
// nil, bool, json.Number, string, []any, map[string]any. Numbers are kept in the canonical text
// form of the stored JSON (see jsonx.CanonicalNumber), so two equal numbers have the same text and Equal can
// compare them as strings. Objects marshal with sorted keys, as the stored JSON has them.
package doc

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// Parse reads JSON into a value.
func Parse(data []byte) (any, error) {
	var value any
	if err := jsonx.Decode(data, &value); err != nil {
		return nil, err
	}
	return value, nil
}

// ParseBlocks reads a JSON array of blocks; anything else is an error.
func ParseBlocks(data []byte) ([]any, error) {
	value, err := Parse(data)
	if err != nil {
		return nil, err
	}
	blocks, ok := value.([]any)
	if !ok {
		return nil, &json.UnmarshalTypeError{Value: "non-array", Type: nil}
	}
	return blocks, nil
}

// Marshal writes JSON without HTML escaping (Go
// still escapes U+2028 and U+2029, which reads back the same).
func Marshal(value any) []byte {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return []byte("null")
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n"))
}

// Int is a JSON integer.
func Int(i int64) json.Number { return json.Number(strconv.FormatInt(i, 10)) }

// Float is a JSON float, written as the stored JSON has it: `1.0`, `0.5`, `1e+21`, `1.5e-7`; NaN and ±Inf are null.
func Float(f float64) json.Number { return json.Number(jsonx.FormatFloat(f)) }

// isFloatNumber reports a number that is a float.
func isFloatNumber(n json.Number) bool { return strings.ContainsAny(string(n), ".eE") }

// asU64 reads a non-negative integer.
func asU64(value any) (uint64, bool) {
	n, ok := value.(json.Number)
	if !ok || isFloatNumber(n) {
		return 0, false
	}
	u, err := strconv.ParseUint(string(n), 10, 64)
	return u, err == nil
}

// asI64 reads an integer that fits i64.
func asI64(value any) (int64, bool) {
	n, ok := value.(json.Number)
	if !ok || isFloatNumber(n) {
		return 0, false
	}
	i, err := strconv.ParseInt(string(n), 10, 64)
	return i, err == nil
}

// asF64 reads any number.
func asF64(value any) (float64, bool) {
	n, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(string(n), 64)
	return f, err == nil
}

// asStr reads a string.
func asStr(value any) (string, bool) {
	s, ok := value.(string)
	return s, ok
}

// asBool reads a bool.
func asBool(value any) (bool, bool) {
	b, ok := value.(bool)
	return b, ok
}

// asArray reads an array.
func asArray(value any) ([]any, bool) {
	a, ok := value.([]any)
	return a, ok
}

// asObject reads an object.
func asObject(value any) (map[string]any, bool) {
	m, ok := value.(map[string]any)
	return m, ok
}

// lookup is the member of an object; false when value is not an object or
// has no such key (a present JSON null gives nil, true).
func lookup(value any, key string) (any, bool) {
	m, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	v, ok := m[key]
	return v, ok
}

// get is lookup without the presence flag (absent and null both give nil).
func get(value any, key string) any {
	v, _ := lookup(value, key)
	return v
}

// getStr is the string at key.
func getStr(value any, key string) (string, bool) {
	return asStr(get(value, key))
}

// getArray is the array at key.
func getArray(value any, key string) ([]any, bool) {
	return asArray(get(value, key))
}

// getObject is the object at key.
func getObject(value any, key string) (map[string]any, bool) {
	return asObject(get(value, key))
}

// Equal is JSON value equality (nil and empty slices or maps are not distinguished
// from their empty forms).
func Equal(a, b any) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case json.Number:
		y, ok := b.(json.Number)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !Equal(x[i], y[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for key, value := range x {
			other, ok := y[key]
			if !ok || !Equal(value, other) {
				return false
			}
		}
		return true
	}
	return false
}

// Clone deep-copies a JSON value.
func Clone(value any) any {
	switch v := value.(type) {
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = Clone(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = Clone(item)
		}
		return out
	}
	return value
}

// cloneBlocks deep-copies a block list.
func cloneBlocks(blocks []any) []any {
	out := make([]any, len(blocks))
	for i, block := range blocks {
		out[i] = Clone(block)
	}
	return out
}
