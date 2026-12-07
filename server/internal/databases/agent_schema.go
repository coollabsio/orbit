package databases

// A database's schema for API tokens and MCP tools: add, change and delete properties by name or
// id. Options go by name: an option sent without its id keeps the id, color and group of the option with that
// name, so a config that an agent writes from get_database loses no values.

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// AgentPropertyChanges is a property change as agents send it; see Store.AgentUpdateProperty. Config and
// AddOptions items are decoded JSON values (jsonx.Decode).
type AgentPropertyChanges struct {
	Name *string
	Type *string
	// The whole config; options left out are removed from every row. Nil: absent.
	Config any
	// Options to add to the current ones (names, or {name, color, group}); names the property already has are
	// skipped. Cannot be sent with Config.
	AddOptions []any
	Position   *int64
	DryRun     bool
}

// AgentCreateProperty adds a property; config (a decoded JSON value, nil for none) may name options by name.
func (s *Store) AgentCreateProperty(ctx context.Context, workspaceID, databaseID, actorID id.ID, name,
	propertyType string, config any, position *int64, requestID string, now timestamp.Millis) (DatabaseProperty, error) {
	checked, err := propertyName(name)
	if err != nil {
		return DatabaseProperty{}, err
	}
	t, err := parseType(propertyType)
	if err != nil {
		return DatabaseProperty{}, err
	}
	input := NewProperty{Name: &checked, Type: t, Position: position}
	if config != nil {
		known, err := withKnownOptions(config, nil)
		if err != nil {
			return DatabaseProperty{}, err
		}
		if input.Config, err = rawJSON(known); err != nil {
			return DatabaseProperty{}, err
		}
	}
	if position != nil {
		if err := checkPosition(*position); err != nil {
			return DatabaseProperty{}, err
		}
	}
	return s.CreateProperty(ctx, workspaceID, databaseID, actorID, input, requestID, now)
}

// AgentUpdateProperty changes the property key names (its id or name). AddOptions appends to the current
// options; Config replaces the config, with options matched to the current ones by id or name.
func (s *Store) AgentUpdateProperty(ctx context.Context, workspaceID, databaseID, actorID id.ID, key string,
	changes AgentPropertyChanges, requestID string, now timestamp.Millis) (PropertyUpdate, error) {
	properties, err := s.Properties(ctx, workspaceID, databaseID, actorID)
	if err != nil {
		return PropertyUpdate{}, err
	}
	property, err := propertyByKey(properties, key, "property")
	if err != nil {
		return PropertyUpdate{}, err
	}
	// Options of another type are not the ones the config means.
	var current []map[string]any
	if changes.Type == nil {
		current = currentOptions(*property)
	}
	var config any
	switch {
	case changes.Config != nil && len(changes.AddOptions) > 0:
		return PropertyUpdate{}, fieldError("add_options")
	case changes.Config != nil:
		if config, err = withKnownOptions(changes.Config, current); err != nil {
			return PropertyUpdate{}, err
		}
	case len(changes.AddOptions) > 0:
		if config, err = withAddedOptions(*property, changes.AddOptions); err != nil {
			return PropertyUpdate{}, err
		}
	}
	out := PropertyChanges{Position: changes.Position, DryRun: changes.DryRun}
	if config != nil {
		if out.Config, err = rawJSON(config); err != nil {
			return PropertyUpdate{}, err
		}
	}
	if changes.Name != nil {
		name, err := propertyName(*changes.Name)
		if err != nil {
			return PropertyUpdate{}, err
		}
		out.Name = &name
	}
	if changes.Type != nil {
		t, err := parseType(*changes.Type)
		if err != nil {
			return PropertyUpdate{}, err
		}
		out.Type = &t
	}
	if changes.Position != nil {
		if err := checkPosition(*changes.Position); err != nil {
			return PropertyUpdate{}, err
		}
	}
	if out.Name == nil && out.Type == nil && out.Config == nil && out.Position == nil {
		return PropertyUpdate{}, fieldError("changes")
	}
	return s.UpdateProperty(ctx, workspaceID, databaseID, property.ID, actorID, out, requestID, now)
}

// AgentDeleteProperty deletes the property key names, with its values; it returns its id.
func (s *Store) AgentDeleteProperty(ctx context.Context, workspaceID, databaseID, actorID id.ID, key string,
	requestID string, now timestamp.Millis) (id.ID, error) {
	properties, err := s.Properties(ctx, workspaceID, databaseID, actorID)
	if err != nil {
		return id.ID{}, err
	}
	property, err := propertyByKey(properties, key, "property")
	if err != nil {
		return id.ID{}, err
	}
	if err := s.DeleteProperty(ctx, workspaceID, databaseID, property.ID, actorID, requestID, now); err != nil {
		return id.ID{}, err
	}
	return property.ID, nil
}

// rawJSON is a decoded JSON value as the config text of a property write.
func rawJSON(value any) (json.RawMessage, error) {
	text, err := jsonx.Marshal(value)
	if err != nil {
		return nil, ErrCorrupt
	}
	return text, nil
}

func propertyName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > MaxNameChars {
		return "", fieldError("name")
	}
	return name, nil
}

func parseType(raw string) (PropertyType, error) {
	t, ok := ParsePropertyType(raw)
	if !ok {
		return "", fieldError("type")
	}
	return t, nil
}

func checkPosition(position int64) error {
	if position < 0 {
		return fieldError("position")
	}
	return nil
}

// currentOptions is the property's options as stored ({id, name, color, group?}); empty for other types.
func currentOptions(property Property) []map[string]any {
	config, _ := property.Kind.ConfigJSON().(map[string]any)
	list, _ := config["options"].([]any)
	var out []map[string]any
	for _, item := range list {
		if option, ok := item.(map[string]any); ok {
			out = append(out, option)
		}
	}
	return out
}

// withKnownOptions is config with each option completed from the current option of the same id or name: a name
// alone keeps that option's id, color and group. A plain string is an option name.
func withKnownOptions(config any, current []map[string]any) (any, error) {
	object, ok := config.(map[string]any)
	if !ok {
		return config, nil
	}
	options, ok := object["options"].([]any)
	if !ok {
		return config, nil
	}
	completed := make([]any, len(options))
	for index, option := range options {
		known, err := knownOption(option, current, index, "config.options")
		if err != nil {
			return nil, err
		}
		completed[index] = known
	}
	out := make(map[string]any, len(object))
	for key, value := range object {
		out[key] = value
	}
	out["options"] = completed
	return out, nil
}

// withAddedOptions is the current config with added options after the current ones; names the property already
// has (in any letter case) are skipped.
func withAddedOptions(property Property, added []any) (any, error) {
	config, _ := property.Kind.ConfigJSON().(map[string]any)
	options, ok := config["options"].([]any)
	if !ok {
		return nil, fieldError("add_options")
	}
	for index, item := range added {
		option, err := knownOption(item, nil, index, "add_options")
		if err != nil {
			return nil, err
		}
		name := rustLower(optionName(option))
		known := false
		for _, other := range options {
			otherObject, _ := other.(map[string]any)
			otherName, _ := otherObject["name"].(string)
			if rustLower(otherName) == name {
				known = true
				break
			}
		}
		if !known {
			options = append(options, option)
		}
	}
	config["options"] = options
	return config, nil
}

func knownOption(option any, current []map[string]any, index int, path string) (map[string]any, error) {
	var out map[string]any
	switch value := option.(type) {
	case string:
		out = map[string]any{"name": value}
	case map[string]any:
		out = make(map[string]any, len(value))
		for key, field := range value {
			out[key] = field
		}
	default:
		return nil, fieldError(path + "[" + strconv.Itoa(index) + "]")
	}
	name := rustLower(strings.TrimSpace(optionName(out)))
	var same map[string]any
	if optionID, ok := out["id"].(string); ok {
		for _, other := range current {
			if otherID, ok := other["id"].(string); ok && otherID == optionID {
				same = other
				break
			}
		}
	} else {
		for _, other := range current {
			otherName, _ := other["name"].(string)
			if rustLower(otherName) == name {
				same = other
				break
			}
		}
	}
	if same != nil {
		for _, field := range []string{"id", "color", "group"} {
			if _, has := out[field]; has {
				continue
			}
			if value, ok := same[field]; ok {
				out[field] = value
			}
		}
	}
	return out, nil
}

func optionName(option map[string]any) string {
	name, _ := option["name"].(string)
	return name
}
