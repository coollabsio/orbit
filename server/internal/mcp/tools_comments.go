package mcp

// Task comment edits and doc comments.

import (
	"context"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

type updateCommentArgs struct {
	TaskID          string `json:"task_id"`
	CommentID       string `json:"comment_id"`
	ExpectedVersion uint64 `json:"expected_version"`
	Body            string `json:"body"`
}

type deleteCommentArgs struct {
	TaskID          string `json:"task_id"`
	CommentID       string `json:"comment_id"`
	ExpectedVersion uint64 `json:"expected_version"`
}

type createDocCommentArgs struct {
	PageID   string  `json:"page_id"`
	Body     string  `json:"body"`
	ThreadID *string `json:"thread_id"`
	Quote    *string `json:"quote"`
}

func init() {
	register("update_comment", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a updateCommentArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		commentID, err := id1(a.CommentID)
		if err != nil {
			return nil, err
		}
		comment, err := api.UpdateComment(ctx, a.TaskID, commentID, a.ExpectedVersion, a.Body)
		if err != nil {
			return nil, err
		}
		return newCommentOut(comment), nil
	})
	register("delete_comment", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a deleteCommentArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		commentID, err := id1(a.CommentID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteComment(ctx, a.TaskID, commentID, a.ExpectedVersion); err != nil {
			return nil, err
		}
		return deleted, nil
	})
	register("list_doc_comments", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a pageArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		pageID, err := id1(a.PageID)
		if err != nil {
			return nil, err
		}
		threads, err := api.DocComments(ctx, pageID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"threads": threads}, nil
	})
	register("create_doc_comment", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a createDocCommentArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		threadID, err := optionalID(a.ThreadID)
		if err != nil {
			return nil, err
		}
		pageID, err := id1(a.PageID)
		if err != nil {
			return nil, err
		}
		return api.CreateDocComment(ctx, pageID, threadID, a.Quote, a.Body)
	})
}
