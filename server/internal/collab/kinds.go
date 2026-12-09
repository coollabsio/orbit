package collab

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// What co-editing needs to know about pages and tasks: where a document comes
// from, whether it is locked, and how it is written back.

// Projector writes a document's blocks back to its page or task inside the hub's write transaction tx
// (project_collab_content, project_task_description). It returns whether the stored content changed. A page
// or task that is gone returns ErrNotFound; another domain error returns a *CorruptError.
type Projector func(ctx context.Context, tx *sql.Tx, docID, workspaceID id.ID, blocks []any, editor *id.ID,
	audit bool, now timestamp.Millis) (bool, error)

// ProjectPage is set by the pages package (pages.content_json, content_text, versions); ProjectTask by the
// tasks package (tasks.description_json and its markdown copy). Neither may be nil once the server serves.
var (
	ProjectPage Projector = func(context.Context, *sql.Tx, id.ID, id.ID, []any, *id.ID, bool, timestamp.Millis) (bool, error) {
		return false, errors.New("collab: pages did not set ProjectPage")
	}
	ProjectTask Projector = func(context.Context, *sql.Tx, id.ID, id.ID, []any, *id.ID, bool, timestamp.Millis) (bool, error) {
		return false, errors.New("collab: tasks did not set ProjectTask")
	}
)

func projector(kind DocKind) Projector {
	if kind == KindTask {
		return ProjectTask
	}
	return ProjectPage
}

// meta is the document's workspace and lock state; ErrNotFound when it does not exist. A task linked to a
// GitHub issue is locked: GitHub sync writes its text.
func meta(ctx context.Context, q db.Querier, key DocKey) (workspaceID id.ID, locked bool, err error) {
	query := "SELECT workspace_id, locked_at IS NOT NULL AS locked FROM pages WHERE id = $1"
	if key.Kind == KindTask {
		query = "SELECT workspace_id, " +
			"EXISTS (SELECT 1 FROM github_issue_links WHERE github_issue_links.task_id = tasks.id) " +
			"AS locked FROM tasks WHERE id = $1"
	}
	var flag db.Flag
	err = q.QueryRowContext(ctx, query, key.ID).Scan(&workspaceID, &flag)
	if errors.Is(err, sql.ErrNoRows) {
		return id.ID{}, false, ErrNotFound
	}
	return workspaceID, bool(flag), err
}

// content is the stored content a new document is built from: pages.content_json, or a task's
// description_json. A task written before rich text has only markdown: it is converted (mentions of the
// workspace's members included) and the conversion stored, so later edits compare against the same blocks
// even when member names change.
func content(ctx context.Context, q db.Querier, key DocKey, workspaceID id.ID) ([]any, error) {
	if key.Kind == KindPage {
		var text string
		err := q.QueryRowContext(ctx, "SELECT content_json FROM pages WHERE id = $1", key.ID).Scan(&text)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		blocks, err := doc.ParseBlocks([]byte(text))
		if err != nil {
			return []any{}, nil // unreadable content is an empty list
		}
		return blocks, nil
	}
	var markdown string
	var stored *string
	err := q.QueryRowContext(ctx, "SELECT description, description_json FROM tasks WHERE id = $1", key.ID).
		Scan(&markdown, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if stored != nil {
		if blocks, err := doc.ParseBlocks([]byte(*stored)); err == nil {
			return blocks, nil
		}
	}
	members, err := Members(ctx, q, workspaceID)
	if err != nil {
		return nil, err
	}
	blocks := doc.SanitizeBlocksFor(doc.MarkdownToBlocks(markdown, members), key.policy(workspaceID))
	if _, err := q.ExecContext(ctx,
		"UPDATE tasks SET description_json = $1 WHERE id = $2 AND description_json IS NULL",
		string(doc.Marshal(blocks)), key.ID); err != nil {
		return nil, err
	}
	return blocks, nil
}

// Members are the workspace's members (not guests) with their display names, for mentions in imported
// markdown.
func Members(ctx context.Context, q db.Querier, workspaceID id.ID) ([]doc.Member, error) {
	rows, err := q.QueryContext(ctx,
		"SELECT users.id, users.display_name FROM memberships "+
			"JOIN users ON users.id = memberships.user_id WHERE memberships.workspace_id = $1 "+
			"AND memberships.role <> 'guest'", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	members := []doc.Member{}
	for rows.Next() {
		var userID, name string
		if err := rows.Scan(&userID, &name); err != nil {
			return nil, err
		}
		if _, err := id.Parse(userID); err != nil {
			continue
		}
		members = append(members, doc.Member{ID: userID, Name: name})
	}
	return members, rows.Err()
}
