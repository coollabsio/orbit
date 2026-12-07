// Package jsonx encodes JSON in the format that Orbit 0.5.1 wrote, so stored JSON text and response bodies keep the
// same bytes.
package jsonx

import (
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
)

// options is encoding/json's (v1) behavior, without HTML escaping (stored JSON has <, > and & unescaped), and with
// every float64 written by FormatFloat, also inside `any` values, where a struct
// field's own type cannot help. Go still escapes U+2028 and U+2029, which is the same JSON value.
var options = json.JoinOptions(
	jsonv1.DefaultOptionsV1(),
	jsontext.EscapeForHTML(false),
	json.WithMarshalers(json.MarshalFunc(func(value float64) ([]byte, error) {
		return []byte(FormatFloat(value)), nil
	})),
)

// Marshal encodes v compactly, in the stored JSON format.
func Marshal(v any) ([]byte, error) {
	return json.Marshal(v, options)
}
