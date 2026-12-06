package mcp

// Teamspaces and task activity.

import (
	"context"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

func init() {
	register("list_teamspaces", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var empty struct{}
		if err := decode(args, &empty); err != nil {
			return nil, err
		}
		list, err := api.ListTeamspaces(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items(list)}, nil
	})
	register("list_task_activity", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a commentsArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		p, err := api.TaskActivityPage(ctx, a.TaskID, a.Cursor, limit(a.Limit))
		if err != nil {
			return nil, err
		}
		return page(p), nil
	})
}
