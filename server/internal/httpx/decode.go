package httpx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
)

// Patch is a nullable PATCH field: absent leaves the value
// unchanged, null clears it, a value sets it.
type Patch[T any] struct {
	Set   bool // the field was present
	Value *T   // nil for null
}

func (p *Patch[T]) UnmarshalJSON(data []byte) error {
	p.Set = true
	if string(data) == "null" {
		p.Value = nil
		return nil
	}
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	p.Value = &value
	return nil
}

// patchField marks Patch types for the decoder's field rules.
func (Patch[T]) isPatch() {}

type patchMarker interface{ isPatch() }

func invalidBody() *Error {
	return NewError(http.StatusBadRequest, "invalid_request", "Invalid request",
		"The request body is not valid for this endpoint.")
}

func invalidQuery() *Error {
	return NewError(http.StatusBadRequest, "invalid_request", "Invalid request",
		"The request query is not valid for this endpoint.")
}

// TooLarge is the 413 of a body over the configured limit.
func TooLarge() *Error {
	return NewError(http.StatusRequestEntityTooLarge, "request_too_large", "Request too large",
		"The request exceeds the configured limit.")
}

// DecodeJSON reads the request body into dst and refuses unknown fields:
//   - the Content-Type must be application/json (or a +json type), else 400;
//   - unknown fields, a missing required field, null for a field that is not optional, and a wrong type are 400;
//   - a body over the limit is 413.
//
// A field of dst is optional when it is a pointer (Option<T>), a Patch, or has the tag `default:""` (set
// the default value in dst before the call). Every other field is required. The rules
// apply to dst's own fields; nested structs only reject unknown fields.
func (c *Ctx) DecodeJSON(dst any) error {
	if !isJSONContentType(c.R.Header.Get("Content-Type")) {
		return invalidBody()
	}
	body, err := io.ReadAll(c.R.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return TooLarge()
		}
		return invalidBody()
	}
	if err := decodeStrict(body, dst); err != nil {
		return invalidBody()
	}
	return nil
}

func isJSONContentType(value string) bool {
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return false
	}
	return mediaType == "application/json" || strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json")
}

func decodeStrict(body []byte, dst any) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return err
	}
	if fields == nil {
		return errors.New("body is null")
	}
	target := reflect.TypeOf(dst).Elem()
	if err := checkFields(target, func(name string) (json.RawMessage, bool) {
		raw, ok := fields[name]
		return raw, ok
	}, len(fields)); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if decoder.More() {
		return errors.New("trailing data")
	}
	return nil
}

// checkFields applies the required/optional/null rules of DecodeJSON to the top-level fields of t.
func checkFields(t reflect.Type, lookup func(string) (json.RawMessage, bool), present int) error {
	known := 0
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		name, skip := jsonName(field)
		if skip {
			continue
		}
		raw, ok := lookup(name)
		if ok {
			known++
		}
		optional := field.Type.Kind() == reflect.Pointer || field.Type.Implements(reflect.TypeOf((*patchMarker)(nil)).Elem())
		if optional {
			continue
		}
		if !ok {
			if _, hasDefault := field.Tag.Lookup("default"); hasDefault {
				continue
			}
			return fmt.Errorf("missing field `%s`", name)
		}
		if string(bytes.TrimSpace(raw)) == "null" && field.Type.Kind() != reflect.Interface {
			return fmt.Errorf("invalid type: null for `%s`", name)
		}
	}
	if known != present {
		return errors.New("unknown field")
	}
	return nil
}

func jsonName(field reflect.StructField) (string, bool) {
	if !field.IsExported() {
		return "", true
	}
	tag := field.Tag.Get("json")
	if tag == "-" {
		return "", true
	}
	name, _, _ := strings.Cut(tag, ",")
	if name == "" {
		name = field.Name
	}
	return name, false
}

// DecodeQuery reads the query string into dst and refuses unknown parameters: the field names are the json tags; unknown, repeated or unparsable parameters and a missing required one are 400.
// Field kinds: string, bool (true/false), signed and unsigned integers, and pointers to them (optional). The
// `default:""` tag marks an optional plain field, as in DecodeJSON.
func (c *Ctx) DecodeQuery(dst any) error {
	values := ParseQuery(c.R.URL.RawQuery)
	target := reflect.ValueOf(dst).Elem()
	used := 0
	for i := 0; i < target.NumField(); i++ {
		field := target.Type().Field(i)
		name, skip := jsonName(field)
		if skip {
			continue
		}
		list, ok := values[name]
		if !ok {
			_, hasDefault := field.Tag.Lookup("default")
			if field.Type.Kind() != reflect.Pointer && !hasDefault {
				return invalidQuery()
			}
			continue
		}
		used++
		if len(list) != 1 {
			return invalidQuery()
		}
		value := target.Field(i)
		if value.Kind() == reflect.Pointer {
			value.Set(reflect.New(value.Type().Elem()))
			value = value.Elem()
		}
		if err := setScalar(value, list[0]); err != nil {
			return invalidQuery()
		}
	}
	if used != len(values) {
		return invalidQuery()
	}
	return nil
}

func setScalar(value reflect.Value, text string) error {
	switch value.Kind() {
	case reflect.String:
		value.SetString(text)
	case reflect.Bool:
		switch text {
		case "true":
			value.SetBool(true)
		case "false":
			value.SetBool(false)
		default:
			return errors.New("invalid bool")
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(text, 10, value.Type().Bits())
		if err != nil {
			return err
		}
		value.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := strconv.ParseUint(text, 10, value.Type().Bits())
		if err != nil {
			return err
		}
		value.SetUint(n)
	default:
		if unmarshaler, ok := value.Addr().Interface().(interface{ UnmarshalText([]byte) error }); ok {
			return unmarshaler.UnmarshalText([]byte(text))
		}
		return fmt.Errorf("unsupported query field kind %s", value.Kind())
	}
	return nil
}

// ParseQuery splits a query string by the application/x-www-form-urlencoded rules, unlike url.ParseQuery: only
// '&' separates pairs (a ';' stays in the value), a pair without '=' has an empty value, '+' is a space, and a '%'
// that does not start a valid escape stays as it is. Bytes that are not UTF-8 become U+FFFD.
func ParseQuery(raw string) url.Values {
	values := url.Values{}
	for _, pair := range strings.Split(raw, "&") {
		if pair == "" {
			continue
		}
		name, value, _ := strings.Cut(pair, "=")
		name, value = formDecode(name), formDecode(value)
		values[name] = append(values[name], value)
	}
	return values
}
