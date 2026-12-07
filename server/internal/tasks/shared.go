package tasks

// The helpers that several areas share: access checks that access does not cover, member checks,
// notifications, the description (markdown <-> blocks, mentions, co-editing), trash attribution and identifiers.
//
// Access checks: call access.Require, access.RequireProject,
// access.RequireTask and access.RequireManager directly. Their errors are ErrNotFound and ErrForbidden of this package.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

const (
	// MaxEstimate is the largest task estimate, in points.
	MaxEstimate = 1_000
	// descriptionMentionWindow: a member mentioned in a description again within this time (removed and added
	// back while editing) is not notified again.
	descriptionMentionWindow = 10 * 60 * 1000
	// descriptionMaxChars: the markdown copy of a description is cut to this many characters.
	descriptionMaxChars = 100_000
)

// requireManager is ErrForbidden unless the actor manages the project. Call it after the project was found, so
// someone who cannot see the project still gets ErrNotFound (require_manager).
func requireManager(actor *policy.Actor, projectID id.ID) error {
	if actor.CanManageProject(projectID) {
		return nil
	}
	return ErrForbidden
}

// validateMember: userID is an active member of the workspace who is not a guest, else Invalid(field)
// (validate_member).
func validateMember(ctx context.Context, q db.Querier, workspaceID, userID id.ID, field string) error {
	var count int64
	if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM memberships JOIN users ON users.id = memberships.user_id "+
		"WHERE memberships.workspace_id = $1 AND memberships.user_id = $2 AND memberships.role <> 'guest' "+
		"AND users.suspended_at IS NULL", workspaceID, userID).Scan(&count); err != nil {
		return err
	}
	if count != 1 {
		return Invalid(field)
	}
	return nil
}

// timeTrackingOn: the project shows the workspace's time tracking field (time_tracking_on).
func timeTrackingOn(ctx context.Context, q db.Querier, projectID id.ID) (bool, error) {
	var count int64
	err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM project_task_fields "+
		"JOIN task_fields ON task_fields.id = project_task_fields.field_id "+
		"WHERE project_task_fields.project_id = $1 AND task_fields.kind = 'time_tracking'", projectID).Scan(&count)
	return count > 0, err
}

// NotificationRequest is one kind of notification about a task (or one of its comments) for some members.
type NotificationRequest struct {
	// task_assigned, comment_mentioned or description_mentioned.
	Kind       string
	TaskID     id.ID
	CommentID  *id.ID
	Recipients []id.ID
}

// notifyUsers writes the notifications of a request (notify_users). A recipient listed twice, or one who is not
// an active non-guest member, is Invalid (mentioned_user_ids for mentions, else assignee_ids); the actor and
// members who do not see the task's project are skipped. A notification already written (same dedupe key) is
// not written again.
func notifyUsers(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, request NotificationRequest,
	now timestamp.Millis) error {
	field := "assignee_ids"
	if request.Kind == "comment_mentioned" || request.Kind == "description_mentioned" {
		field = "mentioned_user_ids"
	}
	seen := make(map[id.ID]bool, len(request.Recipients))
	for _, recipient := range request.Recipients {
		if seen[recipient] {
			return Invalid(field)
		}
		seen[recipient] = true
	}
	for _, recipient := range request.Recipients {
		if recipient == actorID {
			continue
		}
		if err := validateMember(ctx, tx, workspaceID, recipient, field); err != nil {
			return err
		}
		// A mention of someone who does not see the task's project tells them nothing.
		sees, err := access.UserSeesTask(ctx, tx, request.TaskID, recipient)
		if err != nil {
			return err
		}
		if !sees {
			continue
		}
		subject := request.TaskID
		if request.CommentID != nil {
			subject = *request.CommentID
		}
		dedupeKey := fmt.Sprintf("%s:%s:%s:%s", workspaceID, recipient, request.Kind, subject)
		if request.Kind == "description_mentioned" {
			// a description can mention someone again later (see descriptionMentionWindow)
			dedupeKey += ":" + strconv.FormatInt(now.Int64(), 10)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO notifications "+
			"(id, workspace_id, recipient_user_id, actor_user_id, kind, task_id, comment_id, dedupe_key, created_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT DO NOTHING",
			id.New(), workspaceID, recipient, actorID, request.Kind, request.TaskID, request.CommentID, dedupeKey,
			now); err != nil {
			return err
		}
	}
	return nil
}

// mentionable is the users of candidates who can be notified: active non-guest members of the workspace, not
// author (mentionable).
func mentionable(ctx context.Context, q db.Querier, workspaceID id.ID, candidates []id.ID, author id.ID) ([]id.ID, error) {
	recipients := []id.ID{}
	for _, userID := range candidates {
		if userID == author {
			continue
		}
		var member db.Flag
		if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM memberships JOIN users ON users.id = memberships.user_id "+
			"WHERE memberships.workspace_id = $1 AND memberships.user_id = $2 "+
			"AND memberships.role <> 'guest' AND users.suspended_at IS NULL)", workspaceID, userID).Scan(&member); err != nil {
			return nil, err
		}
		if member {
			recipients = append(recipients, userID)
		}
	}
	return recipients, nil
}

// mentionedUsers is the members that blocks mention, in id order (without the
// block of the first mention).
func mentionedUsers(blocks []any) []id.ID {
	found := map[id.ID]bool{}
	var walkInline func(value any)
	walkInline = func(value any) {
		switch v := value.(type) {
		case []any:
			for _, item := range v {
				walkInline(item)
			}
		case map[string]any:
			if v["type"] == "mention" {
				props, _ := v["props"].(map[string]any)
				if userID, ok := props["userId"].(string); ok && doc.IsUUID(userID, false) {
					if parsed, err := id.Parse(strings.ToLower(userID)); err == nil {
						found[parsed] = true
					}
				}
				return
			}
			for _, child := range v {
				walkInline(child)
			}
		}
	}
	var walkBlock func(block any)
	walkBlock = func(block any) {
		object, ok := block.(map[string]any)
		if !ok {
			return
		}
		if content, ok := object["content"]; ok {
			walkInline(content)
		}
		if children, ok := object["children"].([]any); ok {
			for _, child := range children {
				walkBlock(child)
			}
		}
	}
	for _, block := range blocks {
		walkBlock(block)
	}
	users := make([]id.ID, 0, len(found))
	for userID := range found {
		users = append(users, userID)
	}
	sort.Slice(users, func(i, j int) bool { return users[i].String() < users[j].String() })
	return users
}

// notifyDescriptionMentions notifies members mentioned in after but not in before (description_mentioned); the
// editor, people who left the workspace and people notified about this task's description in the last ten
// minutes are skipped (notify_description_mentions).
func notifyDescriptionMentions(ctx context.Context, tx *sql.Tx, workspaceID, taskID id.ID, before, after []any,
	editor id.ID, now timestamp.Millis) error {
	known := map[id.ID]bool{}
	for _, userID := range mentionedUsers(before) {
		known[userID] = true
	}
	var added []id.ID
	for _, userID := range mentionedUsers(after) {
		if !known[userID] {
			added = append(added, userID)
		}
	}
	candidates, err := mentionable(ctx, tx, workspaceID, added, editor)
	if err != nil {
		return err
	}
	var recipients []id.ID
	for _, userID := range candidates {
		var recent db.Flag
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM notifications WHERE task_id = $1 "+
			"AND recipient_user_id = $2 AND kind = 'description_mentioned' AND created_at > $3)",
			taskID, userID, now.Int64()-descriptionMentionWindow).Scan(&recent); err != nil {
			return err
		}
		if !recent {
			recipients = append(recipients, userID)
		}
	}
	if len(recipients) == 0 {
		return nil
	}
	return notifyUsers(ctx, tx, workspaceID, editor, NotificationRequest{Kind: "description_mentioned",
		TaskID: taskID, Recipients: recipients}, now)
}

// taskPolicy is the content policy of a task's description: its own attachments, no page blocks.
func taskPolicy(workspaceID, taskID id.ID) doc.LinkPolicy {
	return doc.LinkPolicy{Kind: doc.DocKindTask, WorkspaceID: workspaceID.String(), DocID: taskID.String()}
}

// descriptionMarkdown is the markdown of blocks, cut to descriptionMaxChars characters.
func descriptionMarkdown(blocks []any) string {
	markdown := doc.BlocksToMarkdown(blocks, doc.KeepLinks{})
	if count := 0; len(markdown) > descriptionMaxChars {
		for i := range markdown {
			if count == descriptionMaxChars {
				return markdown[:i]
			}
			count++
		}
	}
	return markdown
}

// DescriptionFromBlocks is the blocks sent for a description, sanitized, with their markdown copy
// (description_from_blocks). The backup restore of tasks uses it too.
func DescriptionFromBlocks(workspaceID, taskID id.ID, blocks []any) (markdown string, sanitized []any) {
	sanitized = doc.SanitizeBlocksFor(blocks, taskPolicy(workspaceID, taskID))
	return descriptionMarkdown(sanitized), sanitized
}

// workspaceMembers is the workspace's non-guest members as mention targets of imported markdown.
func workspaceMembers(ctx context.Context, q db.Querier, workspaceID id.ID) ([]doc.Member, error) {
	rows, err := q.QueryContext(ctx, "SELECT users.id, users.display_name FROM memberships "+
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
		if _, err := id.Parse(userID); err == nil {
			members = append(members, doc.Member{ID: userID, Name: name})
		}
	}
	return members, rows.Err()
}

// importedDescription is the blocks a description written before rich text has once it is opened:
// its markdown converted, with mentions of the workspace's members.
func importedDescription(ctx context.Context, q db.Querier, workspaceID id.ID, markdown string) ([]any, error) {
	members, err := workspaceMembers(ctx, q, workspaceID)
	if err != nil {
		return nil, err
	}
	return doc.MarkdownToBlocks(markdown, members), nil
}

// ProjectTaskDescription writes a co-edited description: description_json and its markdown copy, without a
// version bump. updated_at always moves forward, also within one millisecond, so the task's Revision changes
// with every edit. With editor, it notifies the members the edit mentions first; with audit too, it records
// task.updated (which also tells other clients to refresh). Returns whether anything changed; ErrNotFound when
// the task is gone (project_task_description). The collab hub (D4) calls it when it projects a task's document.
func ProjectTaskDescription(ctx context.Context, tx *sql.Tx, taskID, workspaceID id.ID, blocks []any, editor *id.ID,
	recordAudit bool, requestID string, now timestamp.Millis) (bool, error) {
	var (
		description string
		storedJSON  *string
	)
	err := tx.QueryRowContext(ctx, "SELECT description, description_json FROM tasks WHERE id = $1 AND workspace_id = $2",
		taskID, workspaceID).Scan(&description, &storedJSON)
	if err != nil {
		return false, noRows(err)
	}
	var stored []any
	if storedJSON != nil {
		stored, _ = doc.ParseBlocks([]byte(*storedJSON))
	}
	if stored != nil && doc.Equal(stored, blocks) {
		return false, nil
	}
	if editor != nil {
		before := stored
		if before == nil {
			if before, err = importedDescription(ctx, tx, workspaceID, description); err != nil {
				return false, err
			}
		}
		if err := notifyDescriptionMentions(ctx, tx, workspaceID, taskID, before, blocks, *editor, now); err != nil {
			return false, err
		}
	}
	if blocks == nil {
		blocks = []any{}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE tasks SET description_json = $1, description = $2, "+
		"updated_at = CASE WHEN updated_at < $3 THEN $3 ELSE updated_at + 1 END WHERE id = $4",
		string(doc.Marshal(blocks)), descriptionMarkdown(blocks), now, taskID); err != nil {
		return false, err
	}
	if recordAudit && editor != nil {
		if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: editor, Action: "task.updated",
			Outcome: audit.Success, ResourceType: "task", ResourceID: &taskID, RequestID: requestID,
			Metadata: map[string]any{"changes": map[string]any{"description": true}}, Now: now}); err != nil {
			return false, err
		}
	}
	return true, nil
}

// writeTaskDoc locks the co-editing room of a task's description before a write transaction that replaces it
// (the co-editing hub). Close the write when done; see hooks.TaskDocWrite.
func (s *Store) writeTaskDoc(ctx context.Context, taskID id.ID) (hooks.TaskDocWrite, error) {
	w, err := hooks.WriteTaskDoc(ctx, s.db, taskID)
	return w, collabError(err)
}

// replaceTaskDoc is TaskDocWrite.Replace with its errors as task errors (From<CollabError>).
func replaceTaskDoc(ctx context.Context, w hooks.TaskDocWrite, tx *sql.Tx, blocks []any, actorID id.ID,
	now timestamp.Millis) error {
	return collabError(w.Replace(ctx, tx, blocks, actorID, now))
}

// flushTaskDoc makes pending co-edits of an open description readable now (the co-editing hub).
func (s *Store) flushTaskDoc(ctx context.Context, taskID id.ID) {
	hooks.FlushTaskDoc(ctx, s.db, taskID)
}

// deletedBy is who moved a record to the trash: the actor of its trash audit row, written in the same transaction
// with occurred_at equal to the record's deleted_at (deleted_by). nil for a service account or a missing row.
func deletedBy(ctx context.Context, q db.Querier, workspaceID id.ID, action, resourceType string, resourceID id.ID,
	deletedAt timestamp.Millis) (*id.ID, error) {
	var actor *string
	err := q.QueryRowContext(ctx, "SELECT actor_id FROM audit_events WHERE workspace_id = $1 AND occurred_at = $2 "+
		"AND action = $3 AND resource_type = $4 AND resource_id = $5 ORDER BY id DESC LIMIT 1",
		workspaceID, deletedAt, action, resourceType, resourceID).Scan(&actor)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && actor == nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	parsed, err := parseStoredID(*actor)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

// NormalizeProjectKey is the one rule for project keys: trimmed and upper-cased (ASCII only), 1 to 20 of A-Z, 0-9
// and _. ok is false when value is not a key (normalize_project_key).
func NormalizeProjectKey(value string) (key string, ok bool) {
	trimmed := []byte(strings.TrimSpace(value))
	if len(trimmed) == 0 || len(trimmed) > 20 {
		return "", false
	}
	for i, b := range trimmed {
		if 'a' <= b && b <= 'z' {
			b -= 'a' - 'A'
			trimmed[i] = b
		}
		if !('A' <= b && b <= 'Z' || '0' <= b && b <= '9' || b == '_') {
			return "", false
		}
	}
	return string(trimmed), true
}

// ParseTaskIdentifier splits a task identifier such as eng-12 into the upper-cased project key and the number.
// Project keys never contain -, so the number follows the last one (parse_task_identifier).
func ParseTaskIdentifier(value string) (key string, number int64, ok bool) {
	trimmed := strings.TrimSpace(value)
	dash := strings.LastIndexByte(trimmed, '-')
	if dash < 0 {
		return "", 0, false
	}
	key, ok = NormalizeProjectKey(trimmed[:dash])
	digits := trimmed[dash+1:]
	if !ok || digits == "" {
		return "", 0, false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return "", 0, false
		}
	}
	number, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || number <= 0 {
		return "", 0, false
	}
	return key, number, true
}
