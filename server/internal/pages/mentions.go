package pages

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// @mentions in page bodies : BlockNote `mention` inline content `{userId, name}` and their
// page_mentioned inbox notifications. A member gets a notification when a write adds the first mention of them to
// the page, they can see the page (a teamspace page: any active member; a private page: only its owner), they are
// not the editor, and they got no page mention notification for this page in the last 10 minutes.

// MentionDedupeWindowMillis: a recipient gets at most one page mention notification per page in this window.
const MentionDedupeWindowMillis = 10 * 60 * 1_000

// Block ids are BlockNote's (UUIDs or short strings); longer ones are not kept as anchors.
const maxBlockIDChars = 64

// Mention is a mentioned member with the id of the first block that mentions them.
type Mention struct {
	UserID  id.ID
	BlockID *string
}

// MentionedUsers is the members a document mentions, in id order, each with the id of the first block that
// mentions them (mentioned_users).
func MentionedUsers(content []any) []Mention {
	found := map[id.ID]*string{}
	var order []id.ID
	var walkInline func(value any, blockID *string)
	walkInline = func(value any, blockID *string) {
		switch v := value.(type) {
		case []any:
			for _, item := range v {
				walkInline(item, blockID)
			}
		case map[string]any:
			if v["type"] == "mention" {
				props, _ := v["props"].(map[string]any)
				userID, ok := props["userId"].(string)
				if !ok || !doc.IsUUID(userID, false) {
					return
				}
				parsed, err := id.Parse(strings.ToLower(userID))
				if err != nil {
					return
				}
				if _, seen := found[parsed]; !seen {
					found[parsed] = blockID
					order = append(order, parsed)
				}
				return
			}
			keys := make([]string, 0, len(v))
			for key := range v {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				walkInline(v[key], blockID)
			}
		}
	}
	var walkBlock func(block any)
	walkBlock = func(block any) {
		object, _ := block.(map[string]any)
		var blockID *string
		if value, ok := object["id"].(string); ok && value != "" && utf8.RuneCountInString(value) <= maxBlockIDChars {
			blockID = &value
		}
		if content, ok := object["content"]; ok {
			walkInline(content, blockID)
		}
		if children, ok := object["children"].([]any); ok {
			for _, child := range children {
				walkBlock(child)
			}
		}
	}
	for _, block := range content {
		walkBlock(block)
	}
	sort.Slice(order, func(i, j int) bool { return order[i].String() < order[j].String() })
	list := make([]Mention, len(order))
	for i, userID := range order {
		list[i] = Mention{UserID: userID, BlockID: found[userID]}
	}
	return list
}

// NotifyNewMentions notifies the members after mentions and before did not, and returns the recipients
// (notify_new_mentions). editor is who made the change: no editor, no notification.
func NotifyNewMentions(ctx context.Context, tx *sql.Tx, pageID id.ID, before, after []any, editor *id.ID,
	requestID string, now timestamp.Millis) ([]id.ID, error) {
	if editor == nil {
		return nil, nil
	}
	previous := map[id.ID]bool{}
	for _, mention := range MentionedUsers(before) {
		previous[mention.UserID] = true
	}
	var added []Mention
	for _, mention := range MentionedUsers(after) {
		if mention.UserID != *editor && !previous[mention.UserID] {
			added = append(added, mention)
		}
	}
	if len(added) == 0 {
		return nil, nil
	}
	var (
		workspaceID string
		ownerID     *string
	)
	err := tx.QueryRowContext(ctx, "SELECT workspace_id, owner_id FROM pages WHERE id = $1 AND deleted_at IS NULL",
		pageID).Scan(&workspaceID, &ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var notified []id.ID
	for _, mention := range added {
		recipient := mention.UserID.String()
		// A private page is its owner's alone.
		if ownerID != nil && *ownerID != recipient {
			continue
		}
		var allowed db.Flag
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM memberships JOIN users ON users.id = memberships.user_id "+
			"WHERE memberships.workspace_id = $1 AND memberships.user_id = $2 "+
			"AND memberships.role <> 'guest' AND users.suspended_at IS NULL) "+
			"AND NOT EXISTS(SELECT 1 FROM notifications WHERE kind = 'page_mentioned' "+
			"AND page_id = $3 AND recipient_user_id = $4 AND created_at > $5)",
			workspaceID, recipient, pageID, recipient, now.Int64()-MentionDedupeWindowMillis).Scan(&allowed); err != nil {
			return nil, err
		}
		if !allowed {
			continue
		}
		notificationID := id.New()
		if _, err := tx.ExecContext(ctx, "INSERT INTO notifications "+
			"(id, workspace_id, recipient_user_id, actor_user_id, kind, page_id, page_block_id, "+
			"dedupe_key, created_at) "+
			"VALUES ($1, $2, $3, $4, 'page_mentioned', $5, $6, $7, $8) "+
			"ON CONFLICT DO NOTHING",
			notificationID, workspaceID, recipient, *editor, pageID, mention.BlockID,
			fmt.Sprintf("%s:%s:page_mentioned:%s:%s", workspaceID, recipient, pageID, notificationID), now); err != nil {
			return nil, err
		}
		notified = append(notified, mention.UserID)
	}
	if len(notified) > 0 {
		workspace, err := id.Parse(workspaceID)
		if err != nil {
			return nil, err
		}
		// Also the realtime signal that refreshes the recipients' inboxes.
		if err := audit.Record(ctx, tx, workspace, audit.Entry{ActorID: editor, Action: "page.mentioned",
			Outcome: audit.Success, ResourceType: "page", ResourceID: &pageID, RequestID: requestID,
			Metadata: map[string]any{"recipients": len(notified)}, Now: now}); err != nil {
			return nil, err
		}
	}
	return notified, nil
}
