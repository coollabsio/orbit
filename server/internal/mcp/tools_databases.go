package mcp

// Databases, their rows, properties, views and linked views.

import (
	"context"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// jsonValue is an optional raw JSON argument: absent and null are nil.
func jsonValue(raw *json.RawMessage) (any, error) {
	if raw == nil {
		return nil, nil
	}
	var value any
	if err := jsonx.Decode(*raw, &value); err != nil {
		return nil, invalidParams("Invalid tool arguments")
	}
	return value, nil
}

// jsonValues is a Map<String, Value> argument.
func jsonValues(raw map[string]json.RawMessage) (map[string]any, error) {
	out := make(map[string]any, len(raw))
	for key, item := range raw {
		value, err := jsonValue(&item)
		if err != nil {
			return nil, err
		}
		out[key] = value
	}
	return out, nil
}

// stringList is an Option<Vec<String>> argument: a null item is an error.
func stringList(raw *[]*string) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	out := make([]string, len(*raw))
	for i, item := range *raw {
		if item == nil {
			return nil, invalidParams("Invalid tool arguments")
		}
		out[i] = *item
	}
	return out, nil
}

type databaseViewArgs struct {
	DatabaseID string  `json:"database_id"`
	ViewID     string  `json:"view_id"`
	LinkID     *string `json:"link_id"`
}

func init() {
	register("get_database", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string `json:"database_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		databaseID, err := id1(a.DatabaseID)
		if err != nil {
			return nil, err
		}
		return api.GetDatabase(ctx, databaseID)
	})
	register("query_database", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string           `json:"database_id"`
			Filter     *json.RawMessage `json:"filter"`
			Sorts      *json.RawMessage `json:"sorts"`
			ViewID     *string          `json:"view_id"`
			Limit      *uint            `json:"limit"`
			Cursor     *string          `json:"cursor"`
			TZ         *string          `json:"tz"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		query := databases.AgentQuery{Limit: limit(a.Limit), Cursor: a.Cursor, TZ: a.TZ}
		var err error
		if query.Filter, err = jsonValue(a.Filter); err != nil {
			return nil, err
		}
		if query.Sorts, err = jsonValue(a.Sorts); err != nil {
			return nil, err
		}
		if query.ViewID, err = optionalID(a.ViewID); err != nil {
			return nil, err
		}
		databaseID, err := id1(a.DatabaseID)
		if err != nil {
			return nil, err
		}
		return api.QueryDatabase(ctx, databaseID, query)
	})
	register("create_database_row", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string                     `json:"database_id"`
			Title      string                     `json:"title" default:""`
			Values     map[string]json.RawMessage `json:"values" default:""`
			Markdown   string                     `json:"markdown" default:""`
			TemplateID *string                    `json:"template_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		values, err := jsonValues(a.Values)
		if err != nil {
			return nil, err
		}
		input := tokenapi.NewDatabaseRow{Title: a.Title, Values: values, Markdown: a.Markdown}
		if input.TemplateID, err = optionalID(a.TemplateID); err != nil {
			return nil, err
		}
		databaseID, err := id1(a.DatabaseID)
		if err != nil {
			return nil, err
		}
		return api.CreateDatabaseRow(ctx, databaseID, input)
	})
	register("update_database_row", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string                     `json:"database_id"`
			RowID      string                     `json:"row_id"`
			Values     map[string]json.RawMessage `json:"values" default:""`
			Title      *string                    `json:"title"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		values, err := jsonValues(a.Values)
		if err != nil {
			return nil, err
		}
		databaseID, rowID, err := two(a.DatabaseID, a.RowID)
		if err != nil {
			return nil, err
		}
		return api.UpdateDatabaseRow(ctx, databaseID, rowID, tokenapi.DatabaseRowPatch{Title: a.Title, Values: values})
	})
	register("trash_database_rows", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string    `json:"database_id"`
			RowIDs     []*string `json:"row_ids"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		raw, err := stringList(&a.RowIDs)
		if err != nil {
			return nil, err
		}
		rowIDs, err := ids(raw)
		if err != nil {
			return nil, err
		}
		databaseID, err := id1(a.DatabaseID)
		if err != nil {
			return nil, err
		}
		trashed, err := api.TrashDatabaseRows(ctx, databaseID, rowIDs)
		if err != nil {
			return nil, err
		}
		return map[string]uint64{"trashed": trashed}, nil
	})
	register("create_database_property", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string           `json:"database_id"`
			Name       string           `json:"name"`
			Type       string           `json:"type"`
			Config     *json.RawMessage `json:"config"`
			Position   *int64           `json:"position"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		config, err := jsonValue(a.Config)
		if err != nil {
			return nil, err
		}
		databaseID, err := id1(a.DatabaseID)
		if err != nil {
			return nil, err
		}
		return api.CreateDatabaseProperty(ctx, databaseID, a.Name, a.Type, config, a.Position)
	})
	register("update_database_property", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string            `json:"database_id"`
			Property   string            `json:"property"`
			Name       *string           `json:"name"`
			Type       *string           `json:"type"`
			Config     *json.RawMessage  `json:"config"`
			AddOptions []json.RawMessage `json:"add_options" default:""`
			Position   *int64            `json:"position"`
			DryRun     bool              `json:"dry_run" default:""`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		changes := databases.AgentPropertyChanges{Name: a.Name, Type: a.Type, Position: a.Position, DryRun: a.DryRun,
			AddOptions: []any{}}
		var err error
		if changes.Config, err = jsonValue(a.Config); err != nil {
			return nil, err
		}
		for _, raw := range a.AddOptions {
			option, err := jsonValue(&raw)
			if err != nil {
				return nil, err
			}
			changes.AddOptions = append(changes.AddOptions, option)
		}
		databaseID, err := id1(a.DatabaseID)
		if err != nil {
			return nil, err
		}
		return api.UpdateDatabaseProperty(ctx, databaseID, a.Property, changes)
	})
	register("delete_database_property", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string `json:"database_id"`
			Property   string `json:"property"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		databaseID, err := id1(a.DatabaseID)
		if err != nil {
			return nil, err
		}
		removed, err := api.DeleteDatabaseProperty(ctx, databaseID, a.Property)
		if err != nil {
			return nil, err
		}
		return map[string]string{"deleted": removed.String()}, nil
	})
	register("create_database", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			Title       string                         `json:"title" default:""`
			ParentID    *string                        `json:"parent_id"`
			TeamspaceID *string                        `json:"teamspace_id"`
			Private     *bool                          `json:"private"`
			Icon        *string                        `json:"icon"`
			Properties  *[]databases.AgentPropertySpec `json:"properties"`
			Views       *[]databases.AgentViewSpec     `json:"views"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		input := tokenapi.NewDatabase{Private: a.Private, Title: a.Title, Icon: a.Icon}
		if a.Properties != nil {
			input.Properties = *a.Properties
		}
		if a.Views != nil {
			input.Views = *a.Views
		}
		var err error
		if input.ParentID, err = optionalID(a.ParentID); err != nil {
			return nil, err
		}
		if input.TeamspaceID, err = optionalID(a.TeamspaceID); err != nil {
			return nil, err
		}
		return api.CreateDatabase(ctx, input)
	})
	register("list_database_views", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string  `json:"database_id"`
			LinkID     *string `json:"link_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		link, err := optionalID(a.LinkID)
		if err != nil {
			return nil, err
		}
		databaseID, err := id1(a.DatabaseID)
		if err != nil {
			return nil, err
		}
		views, err := api.DatabaseViews(ctx, databaseID, link)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": views}, nil
	})
	register("get_database_view", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a databaseViewArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		link, err := optionalID(a.LinkID)
		if err != nil {
			return nil, err
		}
		databaseID, viewID, err := two(a.DatabaseID, a.ViewID)
		if err != nil {
			return nil, err
		}
		return api.DatabaseView(ctx, databaseID, viewID, link)
	})
	register("create_database_view", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string             `json:"database_id"`
			LinkID     *string            `json:"link_id"`
			Name       string             `json:"name"`
			Type       databases.ViewType `json:"type" default:""`
			Filter     *json.RawMessage   `json:"filter"`
			Sorts      *json.RawMessage   `json:"sorts"`
			Columns    *[]*string         `json:"columns"`
			GroupBy    *string            `json:"group_by"`
		}
		a.Type = databases.ViewTable
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		link, err := optionalID(a.LinkID)
		if err != nil {
			return nil, err
		}
		spec := databases.AgentViewSpec{Name: a.Name, Type: a.Type, GroupBy: a.GroupBy}
		if spec.Filter, err = jsonValue(a.Filter); err != nil {
			return nil, err
		}
		if spec.Sorts, err = jsonValue(a.Sorts); err != nil {
			return nil, err
		}
		if spec.Columns, err = stringList(a.Columns); err != nil {
			return nil, err
		}
		databaseID, err := id1(a.DatabaseID)
		if err != nil {
			return nil, err
		}
		return api.CreateDatabaseView(ctx, databaseID, link, spec)
	})
	register("update_database_view", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string           `json:"database_id"`
			ViewID     string           `json:"view_id"`
			LinkID     *string          `json:"link_id"`
			Name       *string          `json:"name"`
			Filter     *json.RawMessage `json:"filter"`
			Sorts      *json.RawMessage `json:"sorts"`
			Columns    *[]*string       `json:"columns"`
			GroupBy    *string          `json:"group_by"`
			Position   *int64           `json:"position"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		link, err := optionalID(a.LinkID)
		if err != nil {
			return nil, err
		}
		changes := databases.AgentViewChanges{Name: a.Name, GroupBy: a.GroupBy, Position: a.Position}
		if changes.Filter, err = jsonValue(a.Filter); err != nil {
			return nil, err
		}
		if changes.Sorts, err = jsonValue(a.Sorts); err != nil {
			return nil, err
		}
		if changes.Columns, err = stringList(a.Columns); err != nil {
			return nil, err
		}
		databaseID, viewID, err := two(a.DatabaseID, a.ViewID)
		if err != nil {
			return nil, err
		}
		return api.UpdateDatabaseView(ctx, databaseID, viewID, link, changes)
	})
	register("delete_database_view", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a databaseViewArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		link, err := optionalID(a.LinkID)
		if err != nil {
			return nil, err
		}
		databaseID, viewID, err := two(a.DatabaseID, a.ViewID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteDatabaseView(ctx, databaseID, viewID, link); err != nil {
			return nil, err
		}
		return map[string]string{"deleted": a.ViewID}, nil
	})
	register("create_database_link", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string  `json:"database_id"`
			HostPageID string  `json:"host_page_id"`
			FromViewID *string `json:"from_view_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		databaseID, hostID, err := two(a.DatabaseID, a.HostPageID)
		if err != nil {
			return nil, err
		}
		fromView, err := optionalID(a.FromViewID)
		if err != nil {
			return nil, err
		}
		return api.CreateDatabaseLink(ctx, databaseID, hostID, fromView)
	})
	register("delete_database_link", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string `json:"database_id"`
			LinkID     string `json:"link_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		databaseID, linkID, err := two(a.DatabaseID, a.LinkID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteDatabaseLink(ctx, databaseID, linkID); err != nil {
			return nil, err
		}
		return map[string]string{"deleted": a.LinkID}, nil
	})
}
