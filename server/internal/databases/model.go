package databases

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// The property types of a database and their configs (PropertyKind), with select and status options.

type PropertyType string

const (
	TypeTitle          PropertyType = "title"
	TypeText           PropertyType = "text"
	TypeNumber         PropertyType = "number"
	TypeSelect         PropertyType = "select"
	TypeMultiSelect    PropertyType = "multi_select"
	TypeStatus         PropertyType = "status"
	TypeDate           PropertyType = "date"
	TypePerson         PropertyType = "person"
	TypeCheckbox       PropertyType = "checkbox"
	TypeURL            PropertyType = "url"
	TypeEmail          PropertyType = "email"
	TypePhone          PropertyType = "phone"
	TypeFiles          PropertyType = "files"
	TypeUniqueID       PropertyType = "unique_id"
	TypeRelation       PropertyType = "relation"
	TypeRollup         PropertyType = "rollup"
	TypeCreatedTime    PropertyType = "created_time"
	TypeCreatedBy      PropertyType = "created_by"
	TypeLastEditedTime PropertyType = "last_edited_time"
	TypeLastEditedBy   PropertyType = "last_edited_by"
	TypeButton         PropertyType = "button"
	TypeFormula        PropertyType = "formula"
)

var propertyTypes = []PropertyType{TypeTitle, TypeText, TypeNumber, TypeSelect, TypeMultiSelect, TypeStatus,
	TypeDate, TypePerson, TypeCheckbox, TypeURL, TypeEmail, TypePhone, TypeFiles, TypeUniqueID, TypeRelation,
	TypeRollup, TypeCreatedTime, TypeCreatedBy, TypeLastEditedTime, TypeLastEditedBy, TypeButton, TypeFormula}

// ParsePropertyType parses a type name: false for an unknown name.
func ParsePropertyType(value string) (PropertyType, bool) {
	for _, t := range propertyTypes {
		if string(t) == value {
			return t, true
		}
	}
	return "", false
}

func (t *PropertyType) UnmarshalJSON(data []byte) error { return decodeEnum(data, t, propertyTypes) }

// Computed: read from the row's page (or, for a button, nothing at all), never stored as a value.
func (t PropertyType) Computed() bool {
	switch t {
	case TypeTitle, TypeRollup, TypeCreatedTime, TypeCreatedBy, TypeLastEditedTime, TypeLastEditedBy, TypeButton,
		TypeFormula:
		return true
	}
	return false
}

type OptionColor string

var optionColors = []OptionColor{"default", "gray", "brown", "orange", "yellow", "green", "blue", "purple", "pink",
	"red"}

const ColorDefault OptionColor = "default"

func (c *OptionColor) UnmarshalJSON(data []byte) error { return decodeEnum(data, c, optionColors) }

type StatusGroup string

const (
	GroupTodo       StatusGroup = "todo"
	GroupInProgress StatusGroup = "in_progress"
	GroupDone       StatusGroup = "done"
)

func (g *StatusGroup) UnmarshalJSON(data []byte) error {
	return decodeEnum(data, g, []StatusGroup{GroupTodo, GroupInProgress, GroupDone})
}

type NumberFormat string

func (f *NumberFormat) UnmarshalJSON(data []byte) error {
	return decodeEnum(data, f, []NumberFormat{"number", "number_with_commas", "percent", "currency"})
}

type DateFormat string

func (f *DateFormat) UnmarshalJSON(data []byte) error {
	return decodeEnum(data, f, []DateFormat{"relative", "short", "iso"})
}

type TimeFormat string

func (f *TimeFormat) UnmarshalJSON(data []byte) error {
	return decodeEnum(data, f, []TimeFormat{"12h", "24h"})
}

type NumberConfig struct {
	Format NumberFormat `json:"format" default:""`
	// ISO 4217 code, for the `currency` format.
	Currency *string `json:"currency,omitempty"`
}

func defaultNumberConfig() NumberConfig { return NumberConfig{Format: "number"} }

func (c *NumberConfig) UnmarshalJSON(data []byte) error {
	type plain NumberConfig
	value := plain(defaultNumberConfig())
	if err := httpx.DecodeStrict(data, &value); err != nil {
		return err
	}
	*c = NumberConfig(value)
	return nil
}

type DateConfig struct {
	DateFormat DateFormat `json:"date_format" default:""`
	TimeFormat TimeFormat `json:"time_format" default:""`
}

func defaultDateConfig() DateConfig { return DateConfig{DateFormat: "short", TimeFormat: "24h"} }

func (c *DateConfig) UnmarshalJSON(data []byte) error {
	type plain DateConfig
	value := plain(defaultDateConfig())
	if err := httpx.DecodeStrict(data, &value); err != nil {
		return err
	}
	*c = DateConfig(value)
	return nil
}

type SelectOption struct {
	ID    string      `json:"id"`
	Name  string      `json:"name"`
	Color OptionColor `json:"color"`
}

type StatusOption struct {
	ID    string      `json:"id"`
	Name  string      `json:"name"`
	Color OptionColor `json:"color"`
	Group StatusGroup `json:"group"`
}

// PropertyKind is a property's type with its config. Only the config field of Type is meaningful: Options for
// select, multi_select and status (Group is always todo for the selects), Number for number, and so on. A
// status always has at least one todo option.
type PropertyKind struct {
	Type     PropertyType
	Number   NumberConfig
	Options  []StatusOption
	Date     DateConfig
	UniqueID UniqueIdConfig
	Relation RelationConfig
	Rollup   RollupConfig
	Button   ButtonConfig
	Formula  FormulaConfig
}

func (k PropertyKind) PropertyType() PropertyType { return k.Type }

// DefaultKind is the config a new property of t gets when the client sends none.
func DefaultKind(t PropertyType) PropertyKind {
	switch t {
	case TypeNumber:
		return PropertyKind{Type: t, Number: defaultNumberConfig()}
	case TypeSelect, TypeMultiSelect:
		return PropertyKind{Type: t, Options: []StatusOption{}}
	case TypeStatus:
		return PropertyKind{Type: t, Options: defaultStatusOptions()}
	case TypeDate:
		return PropertyKind{Type: t, Date: defaultDateConfig()}
	case TypeUniqueID:
		return PropertyKind{Type: t, UniqueID: defaultUniqueIdConfig()}
	case TypeRelation, TypeRollup:
		// Never reached: both need a config; this only keeps the switch whole (Text is the fallback).
		return PropertyKind{Type: TypeText}
	case TypeButton:
		return PropertyKind{Type: t, Button: defaultButtonConfig()}
	case TypeFormula:
		return PropertyKind{Type: t, Formula: defaultFormulaConfig()}
	}
	return PropertyKind{Type: t}
}

type optionInput struct {
	ID    *string      `json:"id"`
	Name  string       `json:"name"`
	Color OptionColor  `json:"color" default:""`
	Group *StatusGroup `json:"group"`
}

func (o *optionInput) UnmarshalJSON(data []byte) error {
	type plain optionInput
	value := plain{Color: ColorDefault}
	if err := httpx.DecodeStrict(data, &value); err != nil {
		return err
	}
	*o = optionInput(value)
	return nil
}

type optionsInput struct {
	Options []optionInput `json:"options" default:""`
}

// ParseKind parses a config: config nil gives the default. The error is the field path.
func ParseKind(t PropertyType, config json.RawMessage) (PropertyKind, error) {
	if t == TypeRelation || t == TypeRollup {
		if config == nil {
			return PropertyKind{}, fieldError("config")
		}
		kind := PropertyKind{Type: t}
		var err error
		if t == TypeRelation {
			err = json.Unmarshal(config, &kind.Relation)
		} else {
			err = json.Unmarshal(config, &kind.Rollup)
		}
		if err != nil {
			return PropertyKind{}, fieldError("config")
		}
		return kind, nil
	}
	if config == nil {
		return DefaultKind(t), nil
	}
	invalid := fieldError("config")
	switch t {
	case TypeNumber:
		var number NumberConfig
		if err := json.Unmarshal(config, &number); err != nil {
			return PropertyKind{}, invalid
		}
		if number.Currency != nil {
			code := *number.Currency
			upper := len(code) == 3
			for i := 0; i < len(code); i++ {
				if code[i] < 'A' || code[i] > 'Z' {
					upper = false
				}
			}
			if !upper {
				return PropertyKind{}, fieldError("config.currency")
			}
		}
		return PropertyKind{Type: t, Number: number}, nil
	case TypeDate:
		var date DateConfig
		if err := json.Unmarshal(config, &date); err != nil {
			return PropertyKind{}, invalid
		}
		return PropertyKind{Type: t, Date: date}, nil
	case TypeUniqueID:
		value, err := parseUniqueIdConfig(config)
		if err != nil {
			return PropertyKind{}, err
		}
		return PropertyKind{Type: t, UniqueID: value}, nil
	case TypeButton:
		value, err := parseButtonConfig(config)
		if err != nil {
			return PropertyKind{}, err
		}
		return PropertyKind{Type: t, Button: value}, nil
	case TypeFormula:
		value, err := parseFormulaConfig(config)
		if err != nil {
			return PropertyKind{}, err
		}
		return PropertyKind{Type: t, Formula: value}, nil
	case TypeSelect, TypeMultiSelect, TypeStatus:
		input := optionsInput{Options: []optionInput{}}
		if err := httpx.DecodeStrict(config, &input); err != nil {
			return PropertyKind{}, invalid
		}
		options, err := parseOptions(input.Options, t == TypeStatus)
		if err != nil {
			return PropertyKind{}, err
		}
		if t != TypeStatus {
			return PropertyKind{Type: t, Options: selectOptions(options)}, nil
		}
		for _, option := range options {
			if option.Group == GroupTodo {
				return PropertyKind{Type: t, Options: options}, nil
			}
		}
		return PropertyKind{}, fieldError("config.options")
	}
	var empty struct{}
	if err := httpx.DecodeStrict(config, &empty); err != nil {
		return PropertyKind{}, invalid
	}
	return DefaultKind(t), nil
}

// ConfigJSON is the config as clients read it and as it is stored (config_json): a JSON value, so every
// object has sorted keys.
func (k PropertyKind) ConfigJSON() any { return toValue(k.configStruct()) }

// ConfigText is the config_json column text.
func (k PropertyKind) ConfigText() string {
	text, _ := jsonx.Marshal(k.ConfigJSON())
	return string(text)
}

func (k PropertyKind) configStruct() any {
	switch k.Type {
	case TypeNumber:
		return k.Number
	case TypeDate:
		return k.Date
	case TypeSelect, TypeMultiSelect:
		list := make([]SelectOption, len(k.Options))
		for i, option := range k.Options {
			list[i] = SelectOption{ID: option.ID, Name: option.Name, Color: option.Color}
		}
		return map[string]any{"options": list}
	case TypeStatus:
		return map[string]any{"options": nonNil(k.Options)}
	case TypeRelation:
		return k.Relation
	case TypeRollup:
		return k.Rollup
	case TypeUniqueID:
		return k.UniqueID
	case TypeButton:
		return k.Button
	case TypeFormula:
		return k.Formula.toJSON()
	}
	return map[string]any{}
}

// toValue is v as a JSON value with sorted object keys.
func toValue(v any) any {
	text, err := jsonx.Marshal(v)
	if err != nil {
		return nil
	}
	var value any
	if err := jsonx.Decode(text, &value); err != nil {
		return nil
	}
	return value
}

// HasOptions: select, multi_select and status.
func (k PropertyKind) HasOptions() bool {
	return k.Type == TypeSelect || k.Type == TypeMultiSelect || k.Type == TypeStatus
}

// HasOption: the option id is one of the kind's options.
func (k PropertyKind) HasOption(optionID string) bool {
	if !k.HasOptions() {
		return false
	}
	for _, option := range k.Options {
		if option.ID == optionID {
			return true
		}
	}
	return false
}

// OptionName is the name of an option, or "".
func (k PropertyKind) OptionName(optionID string) string {
	if !k.HasOptions() {
		return ""
	}
	for _, option := range k.Options {
		if option.ID == optionID {
			return option.Name
		}
	}
	return ""
}

// WithNewOptionIDs is the same kind with a new id for each option, and the map of old id → new id.
func (k PropertyKind) WithNewOptionIDs() (PropertyKind, map[string]string) {
	ids := map[string]string{}
	if !k.HasOptions() {
		return k, ids
	}
	options := make([]StatusOption, len(k.Options))
	for i, option := range k.Options {
		next := id.New().String()
		ids[option.ID] = next
		option.ID = next
		options[i] = option
	}
	k.Options = options
	return k, ids
}

// copyName is "<name> (copy)", within the name limit.
func copyName(name string) string {
	const suffix = " (copy)"
	return takeChars(name, MaxNameChars-utf8.RuneCountInString(suffix)) + suffix
}

func defaultStatusOptions() []StatusOption {
	return []StatusOption{
		{ID: id.New().String(), Name: "Not started", Color: "default", Group: GroupTodo},
		{ID: id.New().String(), Name: "In progress", Color: "blue", Group: GroupInProgress},
		{ID: id.New().String(), Name: "Done", Color: "green", Group: GroupDone},
	}
}

// selectOptions drops the groups: a select's options are all todo.
func selectOptions(options []StatusOption) []StatusOption {
	out := make([]StatusOption, len(options))
	for i, option := range options {
		option.Group = GroupTodo
		out[i] = option
	}
	return out
}

// parseOptions validates options (ids unique and short, names 1–200 characters, at most 200). group is only
// allowed for a status; without one an option is todo.
func parseOptions(input []optionInput, status bool) ([]StatusOption, error) {
	if len(input) > MaxOptions {
		return nil, fieldError("config.options")
	}
	seen := map[string]bool{}
	out := make([]StatusOption, 0, len(input))
	for index, option := range input {
		path := func(field string) error { return fieldError(fmt.Sprintf("config.options[%d].%s", index, field)) }
		optionID := ""
		if option.ID != nil {
			optionID = *option.ID
		} else {
			optionID = id.New().String()
		}
		if !validOptionID(optionID) || seen[optionID] {
			return nil, path("id")
		}
		seen[optionID] = true
		name := strings.TrimSpace(option.Name)
		if name == "" || utf8.RuneCountInString(name) > MaxNameChars {
			return nil, path("name")
		}
		if option.Group != nil && !status {
			return nil, path("group")
		}
		group := GroupTodo
		if option.Group != nil {
			group = *option.Group
		}
		out = append(out, StatusOption{ID: optionID, Name: name, Color: option.Color, Group: group})
	}
	return out, nil
}

func validOptionID(value string) bool {
	if value == "" || utf8.RuneCountInString(value) > maxOptionIDChars {
		return false
	}
	for i := 0; i < len(value); i++ {
		b := value[i]
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_') {
			return false
		}
	}
	return true
}

// decodeEnum decodes a JSON string that must be one of allowed (a unit enum).
func decodeEnum[T ~string](data []byte, dst *T, allowed []T) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	for _, value := range allowed {
		if string(value) == text {
			*dst = value
			return nil
		}
	}
	return fmt.Errorf("unknown variant `%s`", text)
}

// takeChars is the first n characters of s (counted in characters, not bytes).
func takeChars(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

func nonNil[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}
