package pagecomments

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

// Comment is one comment of a thread (PageComment). A deleted comment keeps its place with an empty body.
type Comment struct {
	ID       id.ID `json:"id"`
	ThreadID id.ID `json:"thread_id"`
	AuthorID id.ID `json:"author_id"`
	// BlockNote blocks (paragraphs; inline text, link and mention {userId, name}); [] once deleted.
	Body any `json:"body"`
	// Plain text of the body (mentions as @name).
	BodyText string `json:"body_text"`
	// Members this comment mentions who can see the page.
	MentionedUserIDs []id.ID           `json:"mentioned_user_ids"`
	CreatedAt        timestamp.Millis  `json:"created_at"`
	UpdatedAt        timestamp.Millis  `json:"updated_at"`
	EditedAt         *timestamp.Millis `json:"edited_at"`
	DeletedAt        *timestamp.Millis `json:"deleted_at"`
}

// Thread is a comment thread on a page with its comments oldest first (PageThread).
type Thread struct {
	ID        id.ID `json:"id"`
	PageID    id.ID `json:"page_id"`
	CreatedBy id.ID `json:"created_by"`
	// The text selected when the thread was started.
	Quote      string            `json:"quote"`
	Resolved   bool              `json:"resolved"`
	ResolvedAt *timestamp.Millis `json:"resolved_at"`
	ResolvedBy *id.ID            `json:"resolved_by"`
	Version    uint64            `json:"version"`
	CreatedAt  timestamp.Millis  `json:"created_at"`
	UpdatedAt  timestamp.Millis  `json:"updated_at"`
	Comments   []Comment         `json:"comments"`
}

// ThreadList is the open and resolved threads of a page, oldest first (PageThreadList).
type ThreadList struct {
	Items []Thread `json:"items"`
}

var (
	// ErrPageNotFound: the page is missing, trashed or not visible to the caller (same answer as an unknown id).
	ErrPageNotFound = errors.New("page was not found")
	// ErrNotFound: the page is visible, but it has no such thread or comment.
	ErrNotFound = errors.New("comment was not found")
	// ErrForbidden: someone else's comment (edit, delete) or thread (delete).
	ErrForbidden = errors.New("comment action is not permitted")
	// ErrThreadHasReplies: the thread's creator may not delete it while others have live comments in it.
	ErrThreadHasReplies = errors.New("thread has comments by other members")
	ErrCorrupt          = errors.New("stored comment data is invalid")
)

// InvalidError is invalid comment input in Field.
type InvalidError struct{ Field string }

func (e *InvalidError) Error() string { return "comment input is invalid: " + e.Field }

// Store is the PageCommentRepository.
type Store struct{ db *db.Database }

func NewStore(database *db.Database) *Store { return &Store{db: database} }

// Threads is the open and resolved threads of a page the caller can see.
func (s *Store) Threads(ctx context.Context, workspaceID, pageID, actorID id.ID) (ThreadList, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return ThreadList{}, err
	}
	defer tx.Rollback()
	if _, err := visiblePage(ctx, tx, workspaceID, pageID, actorID); err != nil {
		return ThreadList{}, err
	}
	items, err := loadThreads(ctx, tx, pageID, nil)
	if err != nil {
		return ThreadList{}, err
	}
	return ThreadList{Items: items}, tx.Commit()
}

// CreateThread starts a thread with its first comment.
func (s *Store) CreateThread(ctx context.Context, workspaceID, pageID, actorID id.ID, body Body, quoteText,
	requestID string, now timestamp.Millis) (Thread, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Thread{}, err
	}
	defer tx.Rollback()
	page, err := visiblePage(ctx, tx, workspaceID, pageID, actorID)
	if err != nil {
		return Thread{}, err
	}
	threadID := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO page_threads (id, workspace_id, page_id, created_by, quote, "+
		"created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7)", threadID, workspaceID, pageID, actorID,
		quote(quoteText), int64(now), int64(now)); err != nil {
		return Thread{}, err
	}
	if _, err := insertComment(ctx, tx, page, threadID, actorID, body, now); err != nil {
		return Thread{}, err
	}
	if err := record(ctx, tx, page, actorID, "page.thread_created", "page_thread", threadID, requestID,
		now); err != nil {
		return Thread{}, err
	}
	thread, err := loadThread(ctx, tx, pageID, threadID)
	if err != nil {
		return Thread{}, err
	}
	return thread, tx.Commit()
}

// AddComment replies in a thread (resolved threads accept replies too).
func (s *Store) AddComment(ctx context.Context, workspaceID, pageID, threadID, actorID id.ID, body Body,
	requestID string, now timestamp.Millis) (Comment, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return Comment{}, err
	}
	defer tx.Rollback()
	page, err := visiblePage(ctx, tx, workspaceID, pageID, actorID)
	if err != nil {
		return Comment{}, err
	}
	if _, err := requireThread(ctx, tx, pageID, threadID); err != nil {
		return Comment{}, err
	}
	commentID, err := insertComment(ctx, tx, page, threadID, actorID, body, now)
	if err != nil {
		return Comment{}, err
	}
	if err := touchThread(ctx, tx, threadID, now); err != nil {
		return Comment{}, err
	}
	if err := record(ctx, tx, page, actorID, "page.comment_created", "page_comment", commentID, requestID,
		now); err != nil {
		return Comment{}, err
	}
	comment, err := loadComment(ctx, tx, pageID, commentID)
	if err != nil {
		return Comment{}, err
	}
	return comment, tx.Commit()
}

// UpdateComment replaces the body of the caller's own comment; newly mentioned members are notified.
func (s *Store) UpdateComment(ctx context.Context, workspaceID, pageID, threadID, commentID, actorID id.ID,
	body Body, requestID string, now timestamp.Millis) (Comment, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Comment{}, err
	}
	defer tx.Rollback()
	page, err := visiblePage(ctx, tx, workspaceID, pageID, actorID)
	if err != nil {
		return Comment{}, err
	}
	if _, err := requireThread(ctx, tx, pageID, threadID); err != nil {
		return Comment{}, err
	}
	if err := requireOwnComment(ctx, tx, threadID, commentID, actorID); err != nil {
		return Comment{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE page_comments SET body_json = $1, body_text = $2, "+
		"version = version + 1, updated_at = $3, edited_at = $4 WHERE id = $5", string(doc.Marshal(body.blocks)),
		body.text, int64(now), int64(now), commentID); err != nil {
		return Comment{}, err
	}
	if err := replaceMentions(ctx, tx, page, threadID, commentID, actorID, body, now); err != nil {
		return Comment{}, err
	}
	if err := touchThread(ctx, tx, threadID, now); err != nil {
		return Comment{}, err
	}
	if err := record(ctx, tx, page, actorID, "page.comment_updated", "page_comment", commentID, requestID,
		now); err != nil {
		return Comment{}, err
	}
	comment, err := loadComment(ctx, tx, pageID, commentID)
	if err != nil {
		return Comment{}, err
	}
	return comment, tx.Commit()
}

// DeleteComment deletes the caller's own comment: its body, mentions and notifications go; the row stays as a
// placeholder. When no live comment is left, the whole thread goes.
func (s *Store) DeleteComment(ctx context.Context, workspaceID, pageID, threadID, commentID, actorID id.ID,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	page, err := visiblePage(ctx, tx, workspaceID, pageID, actorID)
	if err != nil {
		return err
	}
	if _, err := requireThread(ctx, tx, pageID, threadID); err != nil {
		return err
	}
	if err := requireOwnComment(ctx, tx, threadID, commentID, actorID); err != nil {
		return err
	}
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{"UPDATE page_comments SET body_json = '[]', body_text = '', version = version + 1, updated_at = $1, " +
			"deleted_at = $2 WHERE id = $3", []any{int64(now), int64(now), commentID}},
		{"DELETE FROM page_comment_mentions WHERE comment_id = $1", []any{commentID}},
		{"DELETE FROM notifications WHERE page_comment_id = $1", []any{commentID}},
	} {
		if _, err := tx.ExecContext(ctx, statement.sql, statement.args...); err != nil {
			return err
		}
	}
	var live int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM page_comments WHERE thread_id = $1 "+
		"AND deleted_at IS NULL", threadID).Scan(&live); err != nil {
		return err
	}
	if live == 0 {
		if _, err := tx.ExecContext(ctx, "DELETE FROM page_threads WHERE id = $1", threadID); err != nil {
			return err
		}
	} else if err := touchThread(ctx, tx, threadID, now); err != nil {
		return err
	}
	if err := record(ctx, tx, page, actorID, "page.comment_deleted", "page_comment", commentID, requestID,
		now); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteThread deletes a whole thread, comments and notifications included. Its creator may while nobody else
// has a live comment in it; comment moderators always may.
func (s *Store) DeleteThread(ctx context.Context, workspaceID, pageID, threadID, actorID id.ID, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	page, err := visiblePage(ctx, tx, workspaceID, pageID, actorID)
	if err != nil {
		return err
	}
	createdBy, err := requireThread(ctx, tx, pageID, threadID)
	if err != nil {
		return err
	}
	actor, err := access.Actor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return err
	}
	if actor == nil || !actor.Can(policy.CommentsModerate) {
		if createdBy != actorID {
			return ErrForbidden
		}
		var others int64
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM page_comments WHERE thread_id = $1 "+
			"AND author_id <> $2 AND deleted_at IS NULL", threadID, actorID).Scan(&others); err != nil {
			return err
		}
		if others > 0 {
			return ErrThreadHasReplies
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM page_threads WHERE id = $1", threadID); err != nil {
		return err
	}
	if err := record(ctx, tx, page, actorID, "page.thread_deleted", "page_thread", threadID, requestID,
		now); err != nil {
		return err
	}
	return tx.Commit()
}

// SetResolved resolves (true) or reopens (false) a thread; a no-op when it already is.
func (s *Store) SetResolved(ctx context.Context, workspaceID, pageID, threadID, actorID id.ID, resolved bool,
	requestID string, now timestamp.Millis) (Thread, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Thread{}, err
	}
	defer tx.Rollback()
	page, err := visiblePage(ctx, tx, workspaceID, pageID, actorID)
	if err != nil {
		return Thread{}, err
	}
	if _, err := requireThread(ctx, tx, pageID, threadID); err != nil {
		return Thread{}, err
	}
	var result sql.Result
	action := "page.thread_reopened"
	if resolved {
		action = "page.thread_resolved"
		result, err = tx.ExecContext(ctx, "UPDATE page_threads SET resolved_at = CASE WHEN $1 > created_at "+
			"THEN $1 ELSE created_at END, resolved_by = $2, version = version + 1, updated_at = $3 "+
			"WHERE id = $4 AND resolved_at IS NULL", int64(now), actorID, int64(now), threadID)
	} else {
		result, err = tx.ExecContext(ctx, "UPDATE page_threads SET resolved_at = NULL, resolved_by = NULL, "+
			"version = version + 1, updated_at = $1 WHERE id = $2 AND resolved_at IS NOT NULL", int64(now),
			threadID)
	}
	if err != nil {
		return Thread{}, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return Thread{}, err
	}
	if changed > 0 {
		if err := record(ctx, tx, page, actorID, action, "page_thread", threadID, requestID, now); err != nil {
			return Thread{}, err
		}
	}
	thread, err := loadThread(ctx, tx, pageID, threadID)
	if err != nil {
		return Thread{}, err
	}
	return thread, tx.Commit()
}

// visiblePageRef is the live, visible page a comment action targets.
type visiblePageRef struct {
	workspaceID, id id.ID
	// The owner of a private page.
	ownerID *id.ID
}

func visiblePage(ctx context.Context, tx *sql.Tx, workspaceID, pageID, actorID id.ID) (visiblePageRef, error) {
	page := visiblePageRef{workspaceID: workspaceID, id: pageID}
	err := tx.QueryRowContext(ctx, "SELECT pages.owner_id AS owner_id FROM pages "+
		"JOIN workspaces ON workspaces.id = pages.workspace_id "+
		"JOIN memberships ON memberships.workspace_id = pages.workspace_id AND memberships.user_id = $1 "+
		"AND memberships.role <> 'guest' "+
		"WHERE pages.id = $2 AND pages.workspace_id = $3 AND pages.deleted_at IS NULL "+
		"AND workspaces.deleted_at IS NULL AND "+pages.Visible(4), actorID, pageID, workspaceID, actorID).
		Scan(&page.ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		return page, ErrPageNotFound
	}
	return page, err
}

// requireThread is the thread's creator, when the thread belongs to the page.
func requireThread(ctx context.Context, tx *sql.Tx, pageID, threadID id.ID) (id.ID, error) {
	var createdBy id.ID
	err := tx.QueryRowContext(ctx, "SELECT created_by FROM page_threads WHERE id = $1 AND page_id = $2",
		threadID, pageID).Scan(&createdBy)
	if errors.Is(err, sql.ErrNoRows) {
		return id.ID{}, ErrNotFound
	}
	return createdBy, err
}

func requireOwnComment(ctx context.Context, tx *sql.Tx, threadID, commentID, actorID id.ID) error {
	var author id.ID
	err := tx.QueryRowContext(ctx, "SELECT author_id FROM page_comments WHERE id = $1 AND thread_id = $2 "+
		"AND deleted_at IS NULL", commentID, threadID).Scan(&author)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if author != actorID {
		return ErrForbidden
	}
	return nil
}

func touchThread(ctx context.Context, tx *sql.Tx, threadID id.ID, now timestamp.Millis) error {
	_, err := tx.ExecContext(ctx, "UPDATE page_threads SET version = version + 1, updated_at = $1 WHERE id = $2",
		int64(now), threadID)
	return err
}

func insertComment(ctx context.Context, tx *sql.Tx, page visiblePageRef, threadID, actorID id.ID, body Body,
	now timestamp.Millis) (id.ID, error) {
	commentID := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO page_comments (id, workspace_id, page_id, thread_id, author_id, "+
		"body_json, body_text, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)", commentID,
		page.workspaceID, page.id, threadID, actorID, string(doc.Marshal(body.blocks)), body.text, int64(now),
		int64(now)); err != nil {
		return id.ID{}, err
	}
	return commentID, replaceMentions(ctx, tx, page, threadID, commentID, actorID, body, now)
}

// canSee is the members of the workspace who can see the page, out of candidates: every active member for a
// teamspace page, only the owner for a private page.
func canSee(ctx context.Context, tx *sql.Tx, page visiblePageRef, candidates []id.ID) ([]id.ID, error) {
	var allowed []id.ID
	for _, userID := range candidates {
		if page.ownerID != nil && *page.ownerID != userID {
			continue
		}
		var member db.Flag
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM memberships JOIN users "+
			"ON users.id = memberships.user_id WHERE memberships.workspace_id = $1 AND memberships.user_id = $2 "+
			"AND memberships.role <> 'guest' AND users.suspended_at IS NULL)", page.workspaceID, userID).
			Scan(&member); err != nil {
			return nil, err
		}
		if member {
			allowed = append(allowed, userID)
		}
	}
	return allowed, nil
}

// replaceMentions stores the comment's visible mentions and notifies the ones it did not mention before.
func replaceMentions(ctx context.Context, tx *sql.Tx, page visiblePageRef, threadID, commentID, actorID id.ID,
	body Body, now timestamp.Millis) error {
	previous := map[id.ID]bool{}
	rows, err := tx.QueryContext(ctx, "SELECT user_id FROM page_comment_mentions WHERE comment_id = $1", commentID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var userID id.ID
		if err := rows.Scan(&userID); err != nil {
			rows.Close()
			return ErrCorrupt
		}
		previous[userID] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	mentioned, err := canSee(ctx, tx, page, body.mentions)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM page_comment_mentions WHERE comment_id = $1", commentID); err != nil {
		return err
	}
	for _, userID := range mentioned {
		if _, err := tx.ExecContext(ctx, "INSERT INTO page_comment_mentions (comment_id, user_id) VALUES ($1, $2)",
			commentID, userID); err != nil {
			return err
		}
	}
	for _, recipient := range mentioned {
		if recipient == actorID || previous[recipient] {
			continue
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO notifications (id, workspace_id, recipient_user_id, "+
			"actor_user_id, kind, page_id, page_thread_id, page_comment_id, dedupe_key, created_at) "+
			"VALUES ($1, $2, $3, $4, 'page_comment_mentioned', $5, $6, $7, $8, $9) ON CONFLICT DO NOTHING",
			id.New(), page.workspaceID, recipient, actorID, page.id, threadID, commentID,
			fmt.Sprintf("%s:%s:page_comment_mentioned:%s", page.workspaceID, recipient, commentID),
			int64(now)); err != nil {
			return err
		}
	}
	return nil
}

func record(ctx context.Context, tx *sql.Tx, page visiblePageRef, actorID id.ID, action, resourceType string,
	resourceID id.ID, requestID string, now timestamp.Millis) error {
	return audit.Record(ctx, tx, page.workspaceID, audit.Entry{ActorID: &actorID, Action: action,
		Outcome: audit.Success, ResourceType: resourceType, ResourceID: &resourceID, RequestID: requestID,
		Metadata: map[string]any{"page_id": page.id.String()}, Now: now})
}

func loadThread(ctx context.Context, tx *sql.Tx, pageID, threadID id.ID) (Thread, error) {
	threads, err := loadThreads(ctx, tx, pageID, &threadID)
	if err != nil {
		return Thread{}, err
	}
	if len(threads) == 0 {
		return Thread{}, ErrNotFound
	}
	return threads[0], nil
}

const commentSelect = "SELECT page_comments.id AS id, page_comments.thread_id AS thread_id, " +
	"page_comments.author_id AS author_id, page_comments.body_json AS body_json, " +
	"page_comments.body_text AS body_text, page_comments.created_at AS created_at, " +
	"page_comments.updated_at AS updated_at, page_comments.edited_at AS edited_at, " +
	"page_comments.deleted_at AS deleted_at FROM page_comments"

func loadComment(ctx context.Context, tx *sql.Tx, pageID, commentID id.ID) (Comment, error) {
	comments, err := queryComments(ctx, tx, commentSelect+" WHERE page_comments.id = $1 "+
		"AND page_comments.page_id = $2", commentID, pageID)
	if err != nil {
		return Comment{}, err
	}
	if len(comments) == 0 {
		return Comment{}, ErrNotFound
	}
	mentions, err := mentionsOf(ctx, tx, pageID, &commentID)
	if err != nil {
		return Comment{}, err
	}
	comment := comments[0]
	if ids, ok := mentions[comment.ID]; ok {
		comment.MentionedUserIDs = ids
	}
	return comment, nil
}

func loadThreads(ctx context.Context, tx *sql.Tx, pageID id.ID, only *id.ID) ([]Thread, error) {
	threadSQL := "SELECT id, page_id, created_by, quote, resolved_at, resolved_by, version, created_at, " +
		"updated_at FROM page_threads WHERE page_id = $1"
	commentSQL := commentSelect + " WHERE page_comments.page_id = $1"
	args := []any{pageID}
	if only != nil {
		threadSQL += " AND id = $2"
		commentSQL += " AND page_comments.thread_id = $2"
		args = append(args, *only)
	}
	rows, err := tx.QueryContext(ctx, threadSQL+" ORDER BY created_at, id", args...)
	if err != nil {
		return nil, err
	}
	threads := []Thread{}
	for rows.Next() {
		var thread Thread
		var resolvedAt *int64
		var version, createdAt, updatedAt int64
		if err := rows.Scan(&thread.ID, &thread.PageID, &thread.CreatedBy, &thread.Quote, &resolvedAt,
			&thread.ResolvedBy, &version, &createdAt, &updatedAt); err != nil || version < 0 {
			rows.Close()
			return nil, ErrCorrupt
		}
		if resolvedAt != nil {
			millis := timestamp.Millis(*resolvedAt)
			thread.ResolvedAt = &millis
		}
		thread.Resolved = resolvedAt != nil
		thread.Version = uint64(version)
		thread.CreatedAt, thread.UpdatedAt = timestamp.Millis(createdAt), timestamp.Millis(updatedAt)
		thread.Comments = []Comment{}
		threads = append(threads, thread)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	comments, err := queryComments(ctx, tx, commentSQL+" ORDER BY page_comments.created_at, page_comments.id",
		args...)
	if err != nil {
		return nil, err
	}
	// Loads the mentions of every comment of the page, also for one thread.
	mentions, err := mentionsOf(ctx, tx, pageID, nil)
	if err != nil {
		return nil, err
	}
	byThread := map[id.ID][]Comment{}
	for _, comment := range comments {
		if ids, ok := mentions[comment.ID]; ok {
			comment.MentionedUserIDs = ids
		}
		byThread[comment.ThreadID] = append(byThread[comment.ThreadID], comment)
	}
	for i := range threads {
		if list, ok := byThread[threads[i].ID]; ok {
			threads[i].Comments = list
		}
	}
	return threads, nil
}

func queryComments(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]Comment, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var comments []Comment
	for rows.Next() {
		var comment Comment
		var bodyJSON string
		var createdAt, updatedAt int64
		var editedAt, deletedAt *int64
		if err := rows.Scan(&comment.ID, &comment.ThreadID, &comment.AuthorID, &bodyJSON, &comment.BodyText,
			&createdAt, &updatedAt, &editedAt, &deletedAt); err != nil {
			return nil, ErrCorrupt
		}
		body, err := doc.Parse([]byte(bodyJSON))
		if err != nil {
			return nil, ErrCorrupt
		}
		comment.Body = body
		comment.MentionedUserIDs = []id.ID{}
		comment.CreatedAt, comment.UpdatedAt = timestamp.Millis(createdAt), timestamp.Millis(updatedAt)
		comment.EditedAt, comment.DeletedAt = millisPtr(editedAt), millisPtr(deletedAt)
		comments = append(comments, comment)
	}
	return comments, rows.Err()
}

// mentionsOf is the mentions of the page's comments (or of one comment), by comment, in user id order.
func mentionsOf(ctx context.Context, tx *sql.Tx, pageID id.ID, commentID *id.ID) (map[id.ID][]id.ID, error) {
	// A NULL parameter has no type for pgx on Postgres, so the filter is added only when there is a thread.
	query := "SELECT page_comment_mentions.comment_id, page_comment_mentions.user_id FROM page_comment_mentions " +
		"JOIN page_comments ON page_comments.id = page_comment_mentions.comment_id WHERE page_comments.page_id = $1"
	args := []any{pageID}
	if commentID != nil {
		query += " AND page_comments.id = $2"
		args = append(args, *commentID)
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY page_comment_mentions.comment_id, "+
		"page_comment_mentions.user_id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[id.ID][]id.ID{}
	for rows.Next() {
		var comment, user id.ID
		if err := rows.Scan(&comment, &user); err != nil {
			return nil, ErrCorrupt
		}
		out[comment] = append(out[comment], user)
	}
	return out, rows.Err()
}

func millisPtr(value *int64) *timestamp.Millis {
	if value == nil {
		return nil
	}
	millis := timestamp.Millis(*value)
	return &millis
}
