package mcp

// The doc and chat tools.

import (
	"context"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

type docsArgs struct {
	ProjectID *string `json:"project_id"`
}

type pageArgs struct {
	PageID string `json:"page_id"`
}

type createDocArgs struct {
	Title       string  `json:"title" default:""`
	Markdown    string  `json:"markdown" default:""`
	ParentID    *string `json:"parent_id"`
	TeamspaceID *string `json:"teamspace_id"`
	Private     *bool   `json:"private"`
	Icon        *string `json:"icon"`
}

type updateDocArgs struct {
	PageID          string              `json:"page_id"`
	ExpectedVersion uint64              `json:"expected_version"`
	Title           *string             `json:"title"`
	Icon            httpx.Patch[string] `json:"icon"`
	Markdown        *string             `json:"markdown"`
}

type deleteDocArgs struct {
	PageID          string `json:"page_id"`
	ExpectedVersion uint64 `json:"expected_version"`
}

type moveDocArgs struct {
	PageID          string  `json:"page_id"`
	ExpectedVersion uint64  `json:"expected_version"`
	ParentID        *string `json:"parent_id"`
	TeamspaceID     *string `json:"teamspace_id"`
	Private         *bool   `json:"private"`
	Position        *uint64 `json:"position"`
	DryRun          bool    `json:"dry_run" default:""`
}

type docVersionsArgs struct {
	PageID string  `json:"page_id"`
	Cursor *string `json:"cursor"`
	Limit  *uint   `json:"limit"`
}

type docVersionArgs struct {
	PageID    string `json:"page_id"`
	VersionID string `json:"version_id"`
}

type messagesArgs struct {
	ConversationID string  `json:"conversation_id"`
	Before         *string `json:"before"`
	Limit          *uint   `json:"limit"`
}

type threadArgs struct {
	MessageID string  `json:"message_id"`
	Before    *string `json:"before"`
	Limit     *uint   `json:"limit"`
}

type searchMessagesArgs struct {
	Query          string  `json:"query" default:""`
	ConversationID *string `json:"conversation_id"`
	AuthorID       *string `json:"author_id"`
	HasFile        bool    `json:"has_file" default:""`
	Cursor         *string `json:"cursor"`
}

func init() {
	register("list_docs", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a docsArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, err := optionalID(a.ProjectID)
		if err != nil {
			return nil, err
		}
		return api.ListDocs(ctx, projectID)
	})
	register("get_doc", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a pageArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, err := id1(a.PageID)
		if err != nil {
			return nil, err
		}
		return api.GetDoc(ctx, pageID)
	})
	register("create_doc", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a createDocArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		parentID, err := optionalID(a.ParentID)
		if err != nil {
			return nil, err
		}
		teamspaceID, err := optionalID(a.TeamspaceID)
		if err != nil {
			return nil, err
		}
		return api.CreateDoc(ctx, tokenapi.NewDoc{ParentID: parentID, TeamspaceID: teamspaceID, Private: a.Private,
			Title: a.Title, Icon: a.Icon, Markdown: a.Markdown})
	})
	register("update_doc", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a updateDocArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, err := id1(a.PageID)
		if err != nil {
			return nil, err
		}
		return api.UpdateDoc(ctx, pageID, a.ExpectedVersion, tokenapi.DocPatch{Title: a.Title,
			Icon: pages.Optional[string]{Set: a.Icon.Set, Value: a.Icon.Value}, Markdown: a.Markdown})
	})
	register("delete_doc", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a deleteDocArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, err := id1(a.PageID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteDoc(ctx, pageID, a.ExpectedVersion); err != nil {
			return nil, err
		}
		return deleted, nil
	})
	register("move_doc", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a moveDocArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		parentID, err := optionalID(a.ParentID)
		if err != nil {
			return nil, err
		}
		teamspaceID, err := optionalID(a.TeamspaceID)
		if err != nil {
			return nil, err
		}
		pageID, err := id1(a.PageID)
		if err != nil {
			return nil, err
		}
		return api.MoveDoc(ctx, pageID, a.ExpectedVersion, tokenapi.DocMove{ParentID: parentID, TeamspaceID: teamspaceID,
			Private: a.Private, Position: a.Position, DryRun: a.DryRun})
	})
	register("list_doc_versions", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a docVersionsArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, err := id1(a.PageID)
		if err != nil {
			return nil, err
		}
		list, err := api.DocVersions(ctx, pageID, a.Cursor, limit(a.Limit))
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items(list.Items), "next_cursor": list.NextCursor}, nil
	})
	register("get_doc_version", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a docVersionArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, versionID, err := two(a.PageID, a.VersionID)
		if err != nil {
			return nil, err
		}
		return api.DocVersion(ctx, pageID, versionID)
	})
	register("list_conversations", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var empty struct{}
		if err := decode(args, &empty); err != nil {
			return nil, err
		}
		list, err := api.Conversations(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items(list)}, nil
	})
	register("list_messages", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a messagesArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		before, err := optionalID(a.Before)
		if err != nil {
			return nil, err
		}
		conversationID, err := id1(a.ConversationID)
		if err != nil {
			return nil, err
		}
		return api.Messages(ctx, conversationID, before, limit(a.Limit))
	})
	register("get_thread", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a threadArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		before, err := optionalID(a.Before)
		if err != nil {
			return nil, err
		}
		messageID, err := id1(a.MessageID)
		if err != nil {
			return nil, err
		}
		return api.Thread(ctx, messageID, before, limit(a.Limit))
	})
	register("search_messages", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a searchMessagesArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		input := chat.SearchInput{Query: a.Query, HasFile: a.HasFile}
		var err error
		if input.ConversationID, err = optionalID(a.ConversationID); err != nil {
			return nil, err
		}
		if input.AuthorID, err = optionalID(a.AuthorID); err != nil {
			return nil, err
		}
		if input.Cursor, err = optionalID(a.Cursor); err != nil {
			return nil, err
		}
		return api.SearchMessages(ctx, input)
	})
}
