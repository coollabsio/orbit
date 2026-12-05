package taskfilter

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// JSON values here have the shape of decoded JSON: nil, bool, json.Number, string, []any and
// map[string]any. Numbers are in the text form of the stored JSON (an integer that fits int64 or uint64 stays an
// integer, any other number is a float64 in the shortest form), so they encode back to the same bytes.

// DecodeValue parses JSON text as a JSON value.
func DecodeValue(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err == nil {
		return nil, errors.New("trailing characters")
	}
	return canonicalValue(value)
}

// canonicalValue deep-copies value into the decoded JSON shape. It takes the output of encoding/json with
// or without UseNumber; a float64 is read as a float64.
func canonicalValue(value any) (any, error) {
	switch v := value.(type) {
	case nil, bool, string:
		return v, nil
	case json.Number:
		return jsonx.CanonicalNumber(string(v))
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, nil
		}
		return json.Number(jsonx.FormatFloat(v)), nil
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			c, err := canonicalValue(item)
			if err != nil {
				return nil, err
			}
			out[i] = c
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			c, err := canonicalValue(item)
			if err != nil {
				return nil, err
			}
			out[key] = c
		}
		return out, nil
	}
	return nil, errors.New("not a JSON value")
}

func isFloatText(n json.Number) bool { return strings.ContainsAny(string(n), ".eE") }

// asI64 is the value as an int64.
func asI64(value any) (int64, bool) {
	n, ok := value.(json.Number)
	if !ok || isFloatText(n) {
		return 0, false
	}
	i, err := strconv.ParseInt(string(n), 10, 64)
	return i, err == nil
}

// asF64 is the value as a float64.
func asF64(value any) (float64, bool) {
	n, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(string(n), 64)
	return f, err == nil
}

func isNumber(value any) bool {
	_, ok := value.(json.Number)
	return ok
}

func asStr(value any) (string, bool) {
	s, ok := value.(string)
	return s, ok
}

func asBool(value any) (bool, bool) {
	b, ok := value.(bool)
	return b, ok
}

func asArray(value any) ([]any, bool) {
	a, ok := value.([]any)
	return a, ok
}

func asObject(value any) (map[string]any, bool) {
	m, ok := value.(map[string]any)
	return m, ok
}

// sortedKeys is the sorted key order of a JSON object.
func sortedKeys(object map[string]any) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// firstKeyNotIn is `object.keys().find(|key| !allowed.contains(key))`.
func firstKeyNotIn(object map[string]any, allowed ...string) (string, bool) {
	for _, key := range sortedKeys(object) {
		if !contains(allowed, key) {
			return key, true
		}
	}
	return "", false
}
