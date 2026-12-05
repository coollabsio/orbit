package mcp

// Saved task views and the token user's view favorites.

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/taskfilter"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
	"github.com/coollabsio/orbit/server/internal/views"
)

type viewArgs struct {
	ViewID string `json:"view_id"`
}

type createViewArgs struct {
	Name        string  `json:"name"`
	Description string  `json:"description" default:""`
	Icon        *string `json:"icon"`
	Color       *string `json:"color"`
	Visibility  string  `json:"visibility"`
	// Required, null included.
	State *json.RawMessage `json:"state"`
}

type updateViewArgs struct {
	ViewID          string              `json:"view_id"`
	ExpectedVersion int64               `json:"expected_version"`
	Name            *string             `json:"name"`
	Description     *string             `json:"description"`
	Icon            httpx.Patch[string] `json:"icon"`
	Color           httpx.Patch[string] `json:"color"`
	Visibility      *string             `json:"visibility"`
	State           *json.RawMessage    `json:"state"`
}

type favoriteArgs struct {
	ViewID   string `json:"view_id"`
	Favorite bool   `json:"favorite"`
}

type reorderArgs struct {
	ViewIDs []string `json:"view_ids"`
}

func visibility(raw string) (views.Visibility, error) {
	switch raw {
	case "personal":
		return views.Personal, nil
	case "workspace":
		return views.Workspace, nil
	}
	return "", invalidParams("visibility must be personal or workspace")
}

// viewState is view_state: a state where filter and display may be left out (an empty filter and the web app's
// default display). The decode error text inside the message is Go's.
func viewState(raw json.RawMessage) (taskfilter.ViewState, error) {
	state := taskfilter.ViewState{Filter: taskfilter.FilterGroup{Op: taskfilter.GroupAnd, Children: []taskfilter.FilterNode{}},
		Display: taskfilter.DefaultDisplayOptions()}
	fail := func(err error) (taskfilter.ViewState, error) {
		return taskfilter.ViewState{}, invalidParams("Invalid state (" + err.Error() + "); copy the shape of a view from list_views")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return fail(stateError("invalid type: " + unexpected(raw) + ", expected struct StateArg"))
	}
	for key, value := range fields {
		switch key {
		case "filter":
			if err := json.Unmarshal(value, &state.Filter); err != nil {
				return fail(err)
			}
		case "display":
			if err := json.Unmarshal(value, &state.Display); err != nil {
				return fail(err)
			}
		default:
			return fail(unknownField(key))
		}
	}
	return state, nil
}

type stateError string

func (e stateError) Error() string { return string(e) }

// unexpected describes a JSON value that is not an object.
func unexpected(raw json.RawMessage) string {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return "value"
	}
	switch v := value.(type) {
	case nil:
		return "null"
	case bool:
		if v {
			return "boolean `true`"
		}
		return "boolean `false`"
	case json.Number:
		if _, err := v.Int64(); err == nil {
			return "integer `" + v.String() + "`"
		}
		return "floating point `" + v.String() + "`"
	case string:
		quoted, _ := json.Marshal(v)
		return "string " + string(quoted)
	case []any:
		return "sequence"
	}
	return "map"
}

func unknownField(key string) error {
	var b bytes.Buffer
	b.WriteString("unknown field `")
	b.WriteString(key)
	b.WriteString("`, expected `filter` or `display`")
	return stateError(b.String())
}

func init() {
	register("list_views", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var empty struct{}
		if err := decode(args, &empty); err != nil {
			return nil, err
		}
		list, err := api.SavedViews(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items(list)}, nil
	})
	register("get_view", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a viewArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		viewID, err := id1(a.ViewID)
		if err != nil {
			return nil, err
		}
		return api.SavedView(ctx, viewID)
	})
	register("create_view", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a createViewArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		if err := present(args, "state"); err != nil {
			return nil, err
		}
		seen, err := visibility(a.Visibility)
		if err != nil {
			return nil, err
		}
		state, err := viewState(rawOrNull(a.State))
		if err != nil {
			return nil, err
		}
		return api.CreateView(ctx, views.ViewCreate{Name: a.Name, Description: a.Description, Icon: a.Icon,
			Color: a.Color, Visibility: seen, State: state})
	})
	register("update_view", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a updateViewArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		changes := views.ViewUpdate{ExpectedVersion: a.ExpectedVersion, Name: a.Name, Description: a.Description,
			Icon: views.Patch{Set: a.Icon.Set, Value: a.Icon.Value}, Color: views.Patch{Set: a.Color.Set, Value: a.Color.Value}}
		if a.Visibility != nil {
			seen, err := visibility(*a.Visibility)
			if err != nil {
				return nil, err
			}
			changes.Visibility = &seen
		}
		if a.State != nil {
			state, err := viewState(*a.State)
			if err != nil {
				return nil, err
			}
			changes.State = &state
		}
		viewID, err := id1(a.ViewID)
		if err != nil {
			return nil, err
		}
		return api.UpdateView(ctx, viewID, changes)
	})
	register("delete_view", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a viewArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		viewID, err := id1(a.ViewID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteView(ctx, viewID); err != nil {
			return nil, err
		}
		return map[string]bool{"deleted": true}, nil
	})
	register("set_view_favorite", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a favoriteArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		viewID, err := id1(a.ViewID)
		if err != nil {
			return nil, err
		}
		if err := api.SetViewFavorite(ctx, viewID, a.Favorite); err != nil {
			return nil, err
		}
		return map[string]bool{"favorite": a.Favorite}, nil
	})
	register("reorder_view_favorites", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a reorderArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		viewIDs, err := ids(a.ViewIDs)
		if err != nil {
			return nil, err
		}
		if err := api.ReorderViewFavorites(ctx, viewIDs); err != nil {
			return nil, err
		}
		return map[string]bool{"reordered": true}, nil
	})
}
