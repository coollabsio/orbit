package mcp

// Task and doc trash: list, read and restore.

import (
	"context"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

type restoreTaskArgs struct {
	TaskID          string `json:"task_id"`
	ExpectedVersion uint64 `json:"expected_version"`
}

type restoreDocArgs struct {
	PageID          string `json:"page_id"`
	ExpectedVersion uint64 `json:"expected_version"`
}

func init() {
	register("list_task_trash", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a cursorArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		p, err := api.TaskTrash(ctx, a.Cursor, limit(a.Limit))
		if err != nil {
			return nil, err
		}
		return page(p), nil
	})
	register("get_trashed_task", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a taskArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return api.GetTrashedTask(ctx, a.TaskID)
	})
	register("restore_task", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a restoreTaskArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return api.RestoreTask(ctx, a.TaskID, a.ExpectedVersion)
	})
	register("list_doc_trash", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var empty struct{}
		if err := decode(args, &empty); err != nil {
			return nil, err
		}
		return api.DocTrash(ctx)
	})
	register("restore_doc", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a restoreDocArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, err := id1(a.PageID)
		if err != nil {
			return nil, err
		}
		return api.RestoreDoc(ctx, pageID, a.ExpectedVersion)
	})
}
