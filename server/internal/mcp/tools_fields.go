package mcp

// Custom task fields and their values.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// fieldKind is FieldKind: the snake_case kinds a new field can have.
type fieldKind tasks.TaskFieldKind

func (k *fieldKind) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	if !slices.Contains([]string{"text", "number", "date", "select", "multi_select", "checkbox", "url",
		"time_tracking"}, text) {
		return errors.New("unknown variant")
	}
	*k = fieldKind(text)
	return nil
}

type fieldOptionArgs struct {
	Name  string `json:"name"`
	Color string `json:"color"`
}

type updateOptionArgs struct {
	ID    *string `json:"id"`
	Name  string  `json:"name"`
	Color string  `json:"color"`
}

type setValueArgs struct {
	TaskID  string `json:"task_id"`
	FieldID string `json:"field_id"`
	// Required, null included (raw JSON): present() checks it is there.
	Value *json.RawMessage `json:"value"`
}

type fieldVersionArgs struct {
	FieldID         string `json:"field_id"`
	ExpectedVersion uint64 `json:"expected_version"`
}

// namedValues is named_values: each value with its field's name and kind, and option_names for select fields.
func namedValues(ctx context.Context, api *tokenapi.Authorized, values []tasks.TaskFieldValue, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	gallery, err := api.ValueFields(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(values))
	for _, value := range values {
		var field *tasks.TaskFieldRecord
		for i := range gallery {
			if gallery[i].ID == value.FieldID {
				field = &gallery[i]
				break
			}
		}
		item := map[string]any{"field_id": value.FieldID, "name": nil, "kind": nil, "value": value.Value}
		if field != nil {
			item["name"] = field.Name
			item["kind"] = field.Kind
			if names, ok := optionNames(field, value.Value); ok {
				item["option_names"] = names
			}
		}
		out = append(out, item)
	}
	return map[string]any{"items": out}, nil
}

func optionNames(field *tasks.TaskFieldRecord, value any) ([]string, bool) {
	name := func(raw any) (string, bool) {
		text, ok := raw.(string)
		if !ok {
			return "", false
		}
		for _, option := range field.Options {
			if option.ID == text {
				return option.Name, true
			}
		}
		return "", false
	}
	switch field.Kind {
	case tasks.FieldSelect:
		found, ok := name(value)
		if !ok {
			return nil, false
		}
		return []string{found}, true
	case tasks.FieldMultiSelect:
		list, ok := value.([]any)
		if !ok {
			return nil, false
		}
		names := []string{}
		for _, raw := range list {
			if found, ok := name(raw); ok {
				names = append(names, found)
			}
		}
		return names, true
	}
	return nil, false
}

func init() {
	register("list_task_fields", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a docsArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, err := optionalID(a.ProjectID)
		if err != nil {
			return nil, err
		}
		var list []tasks.TaskFieldRecord
		if projectID != nil {
			list, err = api.ProjectTaskFields(ctx, *projectID)
		} else {
			list, err = api.TaskFields(ctx)
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items(list)}, nil
	})
	register("get_task_field_values", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a taskArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		values, err := api.TaskFieldValues(ctx, a.TaskID)
		return namedValues(ctx, api, values, err)
	})
	register("set_task_field_value", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a setValueArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		if err := present(args, "value"); err != nil {
			return nil, err
		}
		fieldID, err := id1(a.FieldID)
		if err != nil {
			return nil, err
		}
		var value any
		if a.Value != nil {
			decoder := json.NewDecoder(bytesReader(*a.Value))
			decoder.UseNumber()
			if err := decoder.Decode(&value); err != nil {
				return nil, invalidParams("Invalid tool arguments")
			}
		}
		values, err := api.SetTaskFieldValue(ctx, a.TaskID, fieldID, value)
		return namedValues(ctx, api, values, err)
	})
	register("create_task_field", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			Name    string            `json:"name"`
			Kind    fieldKind         `json:"kind"`
			Options []json.RawMessage `json:"options" default:""`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		list, err := strictList[fieldOptionArgs](a.Options)
		if err != nil {
			return nil, err
		}
		options := make([]tasks.TaskFieldOptionInput, 0, len(list))
		for _, option := range list {
			options = append(options, tasks.TaskFieldOptionInput{Name: option.Name, Color: option.Color})
		}
		return api.CreateTaskField(ctx, a.Name, tasks.TaskFieldKind(a.Kind), options)
	})
	register("update_task_field", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			FieldID         string             `json:"field_id"`
			ExpectedVersion uint64             `json:"expected_version"`
			Name            *string            `json:"name"`
			Options         *[]json.RawMessage `json:"options"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		var options *[]tasks.TaskFieldOptionInput
		if a.Options != nil {
			list, err := strictList[updateOptionArgs](*a.Options)
			if err != nil {
				return nil, err
			}
			inputs := make([]tasks.TaskFieldOptionInput, 0, len(list))
			for _, option := range list {
				inputs = append(inputs, tasks.TaskFieldOptionInput{ID: option.ID, Name: option.Name, Color: option.Color})
			}
			options = &inputs
		}
		fieldID, err := id1(a.FieldID)
		if err != nil {
			return nil, err
		}
		return api.UpdateTaskField(ctx, fieldID, a.ExpectedVersion, a.Name, options)
	})
	register("delete_task_field", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a fieldVersionArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		fieldID, err := id1(a.FieldID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteTaskField(ctx, fieldID, a.ExpectedVersion); err != nil {
			return nil, err
		}
		return deleted, nil
	})
	register("set_project_task_fields", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			ProjectID string   `json:"project_id"`
			FieldIDs  []string `json:"field_ids"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		fieldIDs, err := ids(a.FieldIDs)
		if err != nil {
			return nil, err
		}
		list, err := api.SetProjectTaskFields(ctx, projectID, fieldIDs)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items(list)}, nil
	})
}
