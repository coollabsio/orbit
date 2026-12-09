package taskfilter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// The UnmarshalJSON methods follow the JSON rules of the stored views (unknown fields are an error, a FilterNode is a group or a
// condition): a request body such as `POST /views` decodes ViewState with them, and any mismatch is the
// generic 400. They do not validate; ParseFilter and ParseViewState are the path-reporting parsers.
//
// A struct also decodes from an array of its fields in order, and a duplicate key is an error.
// A unit enum value is a string only; the `{"variant": null}` object form is not accepted.

// structField is one field of a struct; a defaulted field may be missing.
// An optional field without a default may be missing from an object but not from the array form.
type structField struct {
	name      string
	defaulted bool
	option    bool
}

func (f structField) mayBeMissing(fromArray bool) bool {
	return f.defaulted || (f.option && !fromArray)
}

// structEntries reads the fields of a struct from an object or an array.
func structEntries(data []byte, fields []structField) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	entries := map[string]json.RawMessage{}
	fromArray := false
	switch token {
	case json.Delim('{'):
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key, _ := keyToken.(string)
			var raw json.RawMessage
			if err := decoder.Decode(&raw); err != nil {
				return nil, err
			}
			if !hasField(fields, key) {
				return nil, fmt.Errorf("unknown field `%s`", key)
			}
			if _, duplicate := entries[key]; duplicate {
				return nil, fmt.Errorf("duplicate field `%s`", key)
			}
			entries[key] = raw
		}
	case json.Delim('['):
		fromArray = true
		for index := 0; decoder.More(); index++ {
			var raw json.RawMessage
			if err := decoder.Decode(&raw); err != nil {
				return nil, err
			}
			if index >= len(fields) {
				return nil, errors.New("invalid length")
			}
			entries[fields[index].name] = raw
		}
	default:
		return nil, errors.New("invalid type: expected a struct")
	}
	for _, field := range fields {
		if _, ok := entries[field.name]; !ok && !field.mayBeMissing(fromArray) {
			return nil, fmt.Errorf("missing field `%s`", field.name)
		}
	}
	return entries, nil
}

func hasField(fields []structField, name string) bool {
	for _, field := range fields {
		if field.name == name {
			return true
		}
	}
	return false
}

func isNullJSON(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }

func decodeEnum[T ~string](raw json.RawMessage, variants []T) (T, error) {
	var text string
	if isNullJSON(raw) || json.Unmarshal(raw, &text) != nil {
		return "", errors.New("invalid type: expected a string")
	}
	value, ok := enumOf(text, variants)
	if !ok {
		return "", fmt.Errorf("unknown variant `%s`", text)
	}
	return value, nil
}

func decodeID(raw json.RawMessage) (id.ID, error) {
	var text string
	if isNullJSON(raw) || json.Unmarshal(raw, &text) != nil {
		return id.ID{}, errors.New("invalid type: expected a string")
	}
	return id.Parse(text)
}

func decodeOptionalID(raw json.RawMessage) (*id.ID, error) {
	if raw == nil || isNullJSON(raw) {
		return nil, nil
	}
	parsed, err := decodeID(raw)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func decodeList(raw json.RawMessage) ([]json.RawMessage, error) {
	var items []json.RawMessage
	if isNullJSON(raw) || json.Unmarshal(raw, &items) != nil {
		return nil, errors.New("invalid type: expected a sequence")
	}
	if items == nil {
		items = []json.RawMessage{}
	}
	return items, nil
}

var viewStateFields = []structField{{name: "filter"}, {name: "display"}}

func (s *ViewState) UnmarshalJSON(data []byte) error {
	entries, err := structEntries(data, viewStateFields)
	if err != nil {
		return err
	}
	var state ViewState
	if err := json.Unmarshal(entries["filter"], &state.Filter); err != nil {
		return err
	}
	if err := json.Unmarshal(entries["display"], &state.Display); err != nil {
		return err
	}
	*s = state
	return nil
}

var filterGroupFields = []structField{{name: "op"}, {name: "children"}}

func (g *FilterGroup) UnmarshalJSON(data []byte) error {
	entries, err := structEntries(data, filterGroupFields)
	if err != nil {
		return err
	}
	op, err := decodeEnum(entries["op"], groupOps)
	if err != nil {
		return err
	}
	items, err := decodeList(entries["children"])
	if err != nil {
		return err
	}
	children := make([]FilterNode, 0, len(items))
	for _, item := range items {
		node, err := decodeNode(item)
		if err != nil {
			return err
		}
		children = append(children, node)
	}
	*g = FilterGroup{Op: op, Children: children}
	return nil
}

// decodeNode is the untagged FilterNode: a group if it decodes as one, else a condition.
func decodeNode(data []byte) (FilterNode, error) {
	var group FilterGroup
	if err := json.Unmarshal(data, &group); err == nil {
		return group, nil
	}
	var condition Condition
	if err := json.Unmarshal(data, &condition); err == nil {
		return condition, nil
	}
	return nil, errors.New("data did not match any variant of untagged enum FilterNode")
}

var conditionFields = []structField{
	{name: "field"}, {name: "field_id", defaulted: true}, {name: "operator"}, {name: "value", defaulted: true}}

func (c *Condition) UnmarshalJSON(data []byte) error {
	entries, err := structEntries(data, conditionFields)
	if err != nil {
		return err
	}
	var condition Condition
	if condition.Field, err = decodeEnum(entries["field"], filterFields); err != nil {
		return err
	}
	if condition.FieldID, err = decodeOptionalID(entries["field_id"]); err != nil {
		return err
	}
	if condition.Operator, err = decodeEnum(entries["operator"], filterOps); err != nil {
		return err
	}
	if raw, ok := entries["value"]; ok {
		if condition.Value, err = DecodeValue(raw); err != nil {
			return err
		}
	}
	*c = condition
	return nil
}

var displayFields = []structField{
	{name: "layout"}, {name: "group_by"}, {name: "sub_group_by"}, {name: "order_by"}, {name: "order_direction"},
	{name: "properties"}, {name: "show_completed"}, {name: "show_empty_groups"},
	{name: "sub_issues", defaulted: true}, {name: "custom_fields", defaulted: true},
	{name: "order_field_id", defaulted: true}}

func (d *DisplayOptions) UnmarshalJSON(data []byte) error {
	entries, err := structEntries(data, displayFields)
	if err != nil {
		return err
	}
	var out DisplayOptions
	if out.Layout, err = decodeEnum(entries["layout"], layouts); err != nil {
		return err
	}
	if out.GroupBy, err = decodeEnum(entries["group_by"], groupBys); err != nil {
		return err
	}
	if out.SubGroupBy, err = decodeEnum(entries["sub_group_by"], groupBys); err != nil {
		return err
	}
	if out.OrderBy, err = decodeEnum(entries["order_by"], orderBys); err != nil {
		return err
	}
	if out.OrderDirection, err = decodeEnum(entries["order_direction"], directions); err != nil {
		return err
	}
	properties, err := decodeList(entries["properties"])
	if err != nil {
		return err
	}
	out.Properties = make([]TaskProperty, 0, len(properties))
	for _, raw := range properties {
		property, err := decodeEnum(raw, taskProperties)
		if err != nil {
			return err
		}
		out.Properties = append(out.Properties, property)
	}
	if out.ShowCompleted, err = decodeEnum(entries["show_completed"], showCompleteds); err != nil {
		return err
	}
	raw := entries["show_empty_groups"]
	if isNullJSON(raw) || json.Unmarshal(raw, &out.ShowEmptyGroups) != nil {
		return errors.New("invalid type: expected a boolean")
	}
	out.SubIssues = SubIssuesNested
	if raw, ok := entries["sub_issues"]; ok {
		if out.SubIssues, err = decodeEnum(raw, subIssueModes); err != nil {
			return err
		}
	}
	if raw, ok := entries["custom_fields"]; ok {
		items, err := decodeList(raw)
		if err != nil {
			return err
		}
		for _, item := range items {
			fieldID, err := decodeID(item)
			if err != nil {
				return err
			}
			out.CustomFields = append(out.CustomFields, fieldID)
		}
	}
	if out.OrderFieldID, err = decodeOptionalID(entries["order_field_id"]); err != nil {
		return err
	}
	*d = out
	return nil
}

// MarshalJSON writes the stored bytes: children is [] when empty.
func (g FilterGroup) MarshalJSON() ([]byte, error) {
	type plain FilterGroup
	if g.Children == nil {
		g.Children = []FilterNode{}
	}
	return jsonx.Marshal(plain(g))
}

// MarshalJSON writes the stored bytes: properties is [] when empty.
func (d DisplayOptions) MarshalJSON() ([]byte, error) {
	type plain DisplayOptions
	if d.Properties == nil {
		d.Properties = []TaskProperty{}
	}
	return jsonx.Marshal(plain(d))
}
