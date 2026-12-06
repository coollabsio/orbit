package mcp

// Doc search, recent docs, favorites, duplicate, lock, version restore, purge, teamspaces and
// doc comment edits.

import (
	"context"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

type docArgs struct {
	PageID string `json:"page_id"`
}

type updateTeamspaceArgs struct {
	TeamspaceID     string              `json:"teamspace_id"`
	ExpectedVersion uint64              `json:"expected_version"`
	Name            *string             `json:"name"`
	Icon            httpx.Patch[string] `json:"icon"`
	ProjectID       httpx.Patch[string] `json:"project_id"`
}

type docThreadArgs struct {
	PageID   string `json:"page_id"`
	ThreadID string `json:"thread_id"`
}

type commentArgs struct {
	PageID    string `json:"page_id"`
	ThreadID  string `json:"thread_id"`
	CommentID string `json:"comment_id"`
}

// three parses three ids in order.
func three(x, y, z string) (id.ID, id.ID, id.ID, error) {
	a, b, err := two(x, y)
	if err != nil {
		return id.ID{}, id.ID{}, id.ID{}, err
	}
	c, err := id1(z)
	return a, b, c, err
}

// onPage runs a tool that takes only page_id.
func onPage(run func(ctx context.Context, api *tokenapi.Authorized, pageID id.ID) (any, error)) handler {
	return func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a docArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, err := id1(a.PageID)
		if err != nil {
			return nil, err
		}
		return run(ctx, api, pageID)
	}
}

func setThreadResolved(resolved bool) handler {
	return func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a docThreadArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, threadID, err := two(a.PageID, a.ThreadID)
		if err != nil {
			return nil, err
		}
		return api.SetDocThreadResolved(ctx, pageID, threadID, resolved)
	}
}

func init() {
	register("search_docs", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			Query string `json:"query"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return api.SearchDocs(ctx, a.Query)
	})
	register("list_recent_docs", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			Limit *uint `json:"limit"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return api.RecentDocs(ctx, a.Limit)
	})
	register("list_favorite_docs", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var empty struct{}
		if err := decode(args, &empty); err != nil {
			return nil, err
		}
		return api.FavoriteDocs(ctx)
	})
	register("list_doc_descendants", onPage(func(ctx context.Context, api *tokenapi.Authorized, pageID id.ID) (any, error) {
		return api.DocDescendants(ctx, pageID)
	}))
	register("add_favorite_doc", onPage(func(ctx context.Context, api *tokenapi.Authorized, pageID id.ID) (any, error) {
		return api.AddFavoriteDoc(ctx, pageID)
	}))
	register("remove_favorite_doc", onPage(func(ctx context.Context, api *tokenapi.Authorized, pageID id.ID) (any, error) {
		if err := api.RemoveFavoriteDoc(ctx, pageID); err != nil {
			return nil, err
		}
		return map[string]bool{"removed": true}, nil
	}))
	register("move_favorite_doc", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			PageID   string `json:"page_id"`
			Position int64  `json:"position"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, err := id1(a.PageID)
		if err != nil {
			return nil, err
		}
		return api.MoveFavoriteDoc(ctx, pageID, a.Position)
	})
	register("duplicate_doc", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			PageID          string `json:"page_id"`
			IncludeChildren bool   `json:"include_children" default:""`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, err := id1(a.PageID)
		if err != nil {
			return nil, err
		}
		return api.DuplicateDoc(ctx, pageID, a.IncludeChildren)
	})
	register("set_doc_lock", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			PageID string `json:"page_id"`
			Locked bool   `json:"locked"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, err := id1(a.PageID)
		if err != nil {
			return nil, err
		}
		return api.SetDocLock(ctx, pageID, a.Locked)
	})
	register("restore_doc_version", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			PageID          string `json:"page_id"`
			VersionID       string `json:"version_id"`
			ExpectedVersion uint64 `json:"expected_version"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, versionID, err := two(a.PageID, a.VersionID)
		if err != nil {
			return nil, err
		}
		return api.RestoreDocVersion(ctx, pageID, versionID, a.ExpectedVersion)
	})
	register("purge_doc", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			PageID          string `json:"page_id"`
			ExpectedVersion uint64 `json:"expected_version"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, err := id1(a.PageID)
		if err != nil {
			return nil, err
		}
		if err := api.PurgeDoc(ctx, pageID, a.ExpectedVersion); err != nil {
			return nil, err
		}
		return deleted, nil
	})
	register("empty_doc_trash", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var empty struct{}
		if err := decode(args, &empty); err != nil {
			return nil, err
		}
		return api.EmptyDocTrash(ctx)
	})
	register("create_teamspace", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			Name string  `json:"name"`
			Icon *string `json:"icon"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return api.CreateTeamspace(ctx, a.Name, a.Icon)
	})
	register("update_teamspace", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a updateTeamspaceArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		patch := tokenapi.TeamspacePatch{Name: a.Name, Icon: a.Icon}
		if a.ProjectID.Set {
			projectID, err := optionalID(a.ProjectID.Value)
			if err != nil {
				return nil, err
			}
			patch.ProjectID = httpx.Patch[id.ID]{Set: true, Value: projectID}
		}
		teamspaceID, err := id1(a.TeamspaceID)
		if err != nil {
			return nil, err
		}
		return api.UpdateTeamspace(ctx, teamspaceID, a.ExpectedVersion, patch)
	})
	register("move_teamspace", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			TeamspaceID     string `json:"teamspace_id"`
			ExpectedVersion uint64 `json:"expected_version"`
			Position        int64  `json:"position"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		teamspaceID, err := id1(a.TeamspaceID)
		if err != nil {
			return nil, err
		}
		list, err := api.MoveTeamspace(ctx, teamspaceID, a.ExpectedVersion, a.Position)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": list}, nil
	})
	register("delete_teamspace", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			TeamspaceID     string `json:"teamspace_id"`
			ExpectedVersion uint64 `json:"expected_version"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		teamspaceID, err := id1(a.TeamspaceID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteTeamspace(ctx, teamspaceID, a.ExpectedVersion); err != nil {
			return nil, err
		}
		return deleted, nil
	})
	register("update_doc_comment", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			PageID    string `json:"page_id"`
			ThreadID  string `json:"thread_id"`
			CommentID string `json:"comment_id"`
			Body      string `json:"body"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, threadID, commentID, err := three(a.PageID, a.ThreadID, a.CommentID)
		if err != nil {
			return nil, err
		}
		return api.UpdateDocComment(ctx, pageID, threadID, commentID, a.Body)
	})
	register("delete_doc_comment", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a commentArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, threadID, commentID, err := three(a.PageID, a.ThreadID, a.CommentID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteDocComment(ctx, pageID, threadID, commentID); err != nil {
			return nil, err
		}
		return deleted, nil
	})
	register("resolve_doc_thread", setThreadResolved(true))
	register("reopen_doc_thread", setThreadResolved(false))
	register("delete_doc_thread", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a docThreadArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, threadID, err := two(a.PageID, a.ThreadID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteDocThread(ctx, pageID, threadID); err != nil {
			return nil, err
		}
		return deleted, nil
	})
}
