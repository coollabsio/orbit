package tokenapi

// Task comment edits and doc comments.

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/collab"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/pagecomments"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// maxQuoteChars is the characters of the quoted text of a new doc thread.
const maxQuoteChars = 1_000

// Person is a member as an agent reads it (schema PublicPerson).
type Person struct {
	ID   id.ID  `json:"id"`
	Name string `json:"name"`
}

// DocThread is a doc comment thread with its comments oldest first (schema PublicDocThread).
type DocThread struct {
	ID         id.ID            `json:"id"`
	Quote      string           `json:"quote"`
	Resolved   bool             `json:"resolved"`
	ResolvedBy *Person          `json:"resolved_by"`
	CreatedBy  Person           `json:"created_by"`
	CreatedAt  timestamp.Millis `json:"created_at"`
	Comments   []DocComment     `json:"comments"`
}

// DocComment is one doc comment (schema PublicDocComment).
type DocComment struct {
	ID               id.ID             `json:"id"`
	ThreadID         id.ID             `json:"thread_id"`
	Author           Person            `json:"author"`
	Body             string            `json:"body"`
	MentionedUserIDs []id.ID           `json:"mentioned_user_ids"`
	CreatedAt        timestamp.Millis  `json:"created_at"`
	EditedAt         *timestamp.Millis `json:"edited_at"`
	// Present and true once the comment is deleted.
	Deleted bool `json:"deleted,omitempty"`
}

// UpdateComment edits a comment that the token's user wrote. A service account acts as the workspace owner, so
// it could edit the owner's comments: it gets ErrNotAvailable.
func (a *Authorized) UpdateComment(ctx context.Context, taskRef string, commentID id.ID, expectedVersion uint64, body string) (tasks.CommentRecord, error) {
	var none tasks.CommentRecord
	if err := a.need(apitokens.TasksWrite); err != nil {
		return none, err
	}
	if strings.TrimSpace(body) == "" || len(body) > 100_000 {
		return none, invalid("Invalid comment body")
	}
	if err := a.personal(); err != nil {
		return none, err
	}
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return none, err
	}
	p := a.principal
	comment, err := a.granted().UpdateComment(ctx, p.WorkspaceID, task.ID, commentID, p.ActorID,
		tasks.MarkdownContent(body, nil), expectedVersion, a.requestID, timestamp.Now())
	return comment, commentForbidden(err)
}

// DeleteComment deletes a comment of the token's user, or any comment with comment moderation. Not for service
// accounts.
func (a *Authorized) DeleteComment(ctx context.Context, taskRef string, commentID id.ID, expectedVersion uint64) error {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return err
	}
	if err := a.personal(); err != nil {
		return err
	}
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return err
	}
	p := a.principal
	return commentForbidden(a.granted().DeleteComment(ctx, p.WorkspaceID, task.ID, commentID, p.ActorID,
		expectedVersion, a.requestID, timestamp.Now()))
}

// DocComments is the open and resolved comment threads of a visible doc, oldest first.
func (a *Authorized) DocComments(ctx context.Context, pageID id.ID) ([]DocThread, error) {
	if err := a.docCommentAccess(ctx, pageID, apitokens.DocsRead); err != nil {
		return nil, err
	}
	p := a.principal
	list, err := pagecomments.NewStore(a.api.db).Threads(ctx, p.WorkspaceID, pageID, p.ActorID)
	if err != nil {
		return nil, commentError(err)
	}
	names, err := a.memberNames(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]DocThread, 0, len(list.Items))
	for _, thread := range list.Items {
		out = append(out, docThread(names, thread))
	}
	return out, nil
}

// CreateDocComment replies in the thread threadID of a visible doc, or starts a thread on quote: exactly one of
// them. The new thread is not anchored in the doc's text: the doc lists it with its quote.
func (a *Authorized) CreateDocComment(ctx context.Context, pageID id.ID, threadID *id.ID, quote *string, markdown string) (DocComment, error) {
	if (threadID == nil) == (quote == nil) {
		return DocComment{}, invalid("Send exactly one of thread_id (a reply) and quote (a new thread)")
	}
	if strings.TrimSpace(markdown) == "" || len(markdown) > 100_000 {
		return DocComment{}, invalid("Invalid comment body")
	}
	if quote != nil && (strings.TrimSpace(*quote) == "" || utf8.RuneCountInString(*quote) > maxQuoteChars) {
		return DocComment{}, invalid("quote must be 1 to 1,000 characters of the doc's text")
	}
	if err := a.docCommentAccess(ctx, pageID, apitokens.DocsWrite); err != nil {
		return DocComment{}, err
	}
	blocks, err := a.blocks(ctx, markdown)
	if err != nil {
		return DocComment{}, err
	}
	body, err := pagecomments.ParseBody(paragraphs(blocks))
	if err != nil {
		return DocComment{}, commentError(err)
	}
	p := a.principal
	now := timestamp.Now()
	store := pagecomments.NewStore(a.api.db)
	var comment pagecomments.Comment
	if threadID != nil {
		comment, err = store.AddComment(ctx, p.WorkspaceID, pageID, *threadID, p.ActorID, body, a.requestID, now)
		if err != nil {
			return DocComment{}, commentError(err)
		}
	} else {
		thread, err := store.CreateThread(ctx, p.WorkspaceID, pageID, p.ActorID, body, *quote, a.requestID, now)
		if err != nil {
			return DocComment{}, commentError(err)
		}
		if len(thread.Comments) == 0 {
			return DocComment{}, errors.New("new thread has no comment")
		}
		comment = thread.Comments[0]
	}
	names, err := a.memberNames(ctx)
	if err != nil {
		return DocComment{}, err
	}
	return docComment(names, comment), nil
}

// docCommentAccess is doc_comment_repository: doc comments act as the token's user, on a doc that GetDoc would
// show.
func (a *Authorized) docCommentAccess(ctx context.Context, pageID id.ID, scope apitokens.Scope) error {
	if err := a.content(scope); err != nil {
		return err
	}
	p := a.principal
	if _, err := a.pagesStore().Get(ctx, p.WorkspaceID, pageID, p.ActorID); err != nil {
		return hiddenPage(err)
	}
	return nil
}

func (a *Authorized) personal() error {
	if a.principal.ServiceAccount != nil {
		return ErrNotAvailable
	}
	return nil
}

// memberNames is member_names: the workspace's members by id.
func (a *Authorized) memberNames(ctx context.Context) (map[string]string, error) {
	members, err := collab.Members(ctx, a.api.db.Pool(), a.principal.WorkspaceID)
	if err != nil {
		return nil, err
	}
	names := make(map[string]string, len(members))
	for _, member := range members {
		names[member.ID] = member.Name
	}
	return names, nil
}

func person(names map[string]string, userID id.ID) Person {
	name, ok := names[userID.String()]
	if !ok {
		name = "Unknown user"
	}
	return Person{ID: userID, Name: name}
}

func docThread(names map[string]string, thread pagecomments.Thread) DocThread {
	out := DocThread{ID: thread.ID, Quote: thread.Quote, Resolved: thread.Resolved, CreatedBy: person(names, thread.CreatedBy),
		CreatedAt: thread.CreatedAt, Comments: make([]DocComment, 0, len(thread.Comments))}
	if thread.ResolvedBy != nil {
		resolvedBy := person(names, *thread.ResolvedBy)
		out.ResolvedBy = &resolvedBy
	}
	for _, comment := range thread.Comments {
		out.Comments = append(out.Comments, docComment(names, comment))
	}
	return out
}

func docComment(names map[string]string, comment pagecomments.Comment) DocComment {
	blocks, _ := comment.Body.([]any)
	if blocks == nil {
		blocks = []any{}
	}
	mentioned := comment.MentionedUserIDs
	if mentioned == nil {
		mentioned = []id.ID{}
	}
	return DocComment{ID: comment.ID, ThreadID: comment.ThreadID, Author: person(names, comment.AuthorID),
		Body: doc.BlocksToMarkdown(blocks, doc.KeepLinks{}), MentionedUserIDs: mentioned, CreatedAt: comment.CreatedAt,
		EditedAt: comment.EditedAt, Deleted: comment.DeletedAt != nil}
}

// paragraphs: a comment holds only paragraphs. Every block with inline content (headings, list items, quotes,
// code, nested ones included) becomes a paragraph, so no text is dropped.
func paragraphs(blocks []any) []any {
	out := []any{}
	for _, raw := range blocks {
		block, _ := raw.(map[string]any)
		if block == nil {
			continue
		}
		if content, ok := block["content"].([]any); ok {
			out = append(out, map[string]any{"type": "paragraph", "content": content})
		}
		if children, ok := block["children"].([]any); ok {
			out = append(out, paragraphs(children)...)
		}
	}
	return out
}

// commentError is comment_error: doc comment refusals tell no missing doc, thread or comment apart.
func commentError(err error) error {
	var field *pagecomments.InvalidError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &field):
		if field.Field == "mentions" {
			return invalid("A comment can mention at most 50 members")
		}
		return invalid("Invalid comment body: 1 to 50 paragraphs, at most 10,000 characters")
	case errors.Is(err, pagecomments.ErrCorrupt):
		return err
	case errors.Is(err, pagecomments.ErrPageNotFound), errors.Is(err, pagecomments.ErrNotFound),
		errors.Is(err, pagecomments.ErrForbidden), errors.Is(err, pagecomments.ErrThreadHasReplies),
		errors.Is(err, access.ErrNotFound), errors.Is(err, access.ErrForbidden):
		return ErrNotAvailable
	}
	return err
}

// commentForbidden: the task is already checked, so a refusal is the comment permission.
func commentForbidden(err error) error {
	if errors.Is(err, tasks.ErrForbidden) {
		return invalid("Only the comment's author can edit it; only the author or a member who may moderate comments can delete it")
	}
	return taskErr(err)
}
