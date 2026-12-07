package mcp

// Row moves, row templates and formula previews.

import (
	"context"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

type databaseTemplateArgs struct {
	DatabaseID string `json:"database_id"`
	TemplateID string `json:"template_id"`
}

func init() {
	register("move_database_row", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string                     `json:"database_id"`
			RowID      string                     `json:"row_id"`
			AfterRowID *string                    `json:"after_row_id"`
			Values     map[string]json.RawMessage `json:"values" default:""`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		values, err := jsonValues(a.Values)
		if err != nil {
			return nil, err
		}
		after, err := optionalID(a.AfterRowID)
		if err != nil {
			return nil, err
		}
		databaseID, rowID, err := two(a.DatabaseID, a.RowID)
		if err != nil {
			return nil, err
		}
		return api.MoveDatabaseRow(ctx, databaseID, rowID, after, values)
	})
	register("create_database_template", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string  `json:"database_id"`
			Name       string  `json:"name"`
			FromRowID  *string `json:"from_row_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		from, err := optionalID(a.FromRowID)
		if err != nil {
			return nil, err
		}
		databaseID, err := id1(a.DatabaseID)
		if err != nil {
			return nil, err
		}
		return api.CreateDatabaseTemplate(ctx, databaseID, a.Name, from)
	})
	register("update_database_template", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string  `json:"database_id"`
			TemplateID string  `json:"template_id"`
			Name       *string `json:"name"`
			Position   *int64  `json:"position"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		databaseID, templateID, err := two(a.DatabaseID, a.TemplateID)
		if err != nil {
			return nil, err
		}
		return api.UpdateDatabaseTemplate(ctx, databaseID, templateID, a.Name, a.Position)
	})
	register("delete_database_template", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a databaseTemplateArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		databaseID, templateID, err := two(a.DatabaseID, a.TemplateID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteDatabaseTemplate(ctx, databaseID, templateID); err != nil {
			return nil, err
		}
		return deleted, nil
	})
	register("preview_database_formula", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DatabaseID string  `json:"database_id"`
			Expression string  `json:"expression"`
			PropertyID *string `json:"property_id"`
			TZ         *string `json:"tz"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		property, err := optionalID(a.PropertyID)
		if err != nil {
			return nil, err
		}
		databaseID, err := id1(a.DatabaseID)
		if err != nil {
			return nil, err
		}
		return api.PreviewDatabaseFormula(ctx, databaseID, a.Expression, property, a.TZ)
	})
}
