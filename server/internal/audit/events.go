package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Event is one audit row as the API shows it.
type Event struct {
	ID          id.ID  `json:"id"`
	WorkspaceID *id.ID `json:"workspace_id"`
	ActorID     *id.ID `json:"actor_id"`
	// The actor's current display name, null for system events and deleted accounts.
	ActorName    *string `json:"actor_name"`
	Action       string  `json:"action"`
	Outcome      string  `json:"outcome"`
	ResourceType string  `json:"resource_type"`
	ResourceID   *id.ID  `json:"resource_id"`
	RequestID    string  `json:"request_id"`
	// Metadata is a JSON value; objects encode with sorted keys.
	Metadata   any              `json:"metadata"`
	OccurredAt timestamp.Millis `json:"occurred_at"`
}

const selectEvents = "SELECT audit_events.id, workspace_id, actor_id, users.display_name AS actor_name, action, outcome, " +
	"resource_type, resource_id, request_id, metadata_json, occurred_at FROM audit_events " +
	"LEFT JOIN users ON users.id = audit_events.actor_id "

// List is a workspace's audit log, newest first. github_pull rows are left out.
func List(ctx context.Context, q db.Querier, workspaceID id.ID, cursor *id.ID, limit int) ([]Event, *id.ID, error) {
	return page(ctx, q, limit, selectEvents+
		"WHERE workspace_id = $1 AND (CAST($2 AS TEXT) IS NULL OR audit_events.id < $3) AND resource_type <> 'github_pull' "+
		"ORDER BY audit_events.id DESC LIMIT $4", workspaceID, cursor, cursor, int64(limit)+1)
}

// ListGlobal is the audit log of every workspace and of none, filtered by workspace and action.
func ListGlobal(ctx context.Context, q db.Querier, workspaceID *id.ID, action *string, cursor *id.ID, limit int) ([]Event, *id.ID, error) {
	return page(ctx, q, limit, selectEvents+
		"WHERE (CAST($1 AS TEXT) IS NULL OR workspace_id = $2) AND (CAST($3 AS TEXT) IS NULL OR action = $4) "+
		"AND (CAST($5 AS TEXT) IS NULL OR audit_events.id < $6) AND resource_type <> 'github_pull' ORDER BY audit_events.id DESC LIMIT $7",
		workspaceID, workspaceID, action, action, cursor, cursor, int64(limit)+1)
}

// ListResource is the audit log of one resource of a workspace.
func ListResource(ctx context.Context, q db.Querier, workspaceID id.ID, resourceType string, resourceID id.ID,
	cursor *id.ID, limit int) ([]Event, *id.ID, error) {
	return page(ctx, q, limit, selectEvents+
		"WHERE workspace_id = $1 AND resource_type = $2 AND resource_id = $3 "+
		"AND (CAST($4 AS TEXT) IS NULL OR audit_events.id < $5) ORDER BY audit_events.id DESC LIMIT $6",
		workspaceID, resourceType, resourceID, cursor, cursor, int64(limit)+1)
}

// page reads up to limit+1 rows: the extra row only says that there is a next page (decode_page).
func page(ctx context.Context, q db.Querier, limit int, query string, args ...any) ([]Event, *id.ID, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	events := []Event{}
	more := false
	for rows.Next() {
		if len(events) == limit {
			more = true
			break
		}
		var e Event
		var metadata string
		if err := rows.Scan(&e.ID, &e.WorkspaceID, &e.ActorID, &e.ActorName, &e.Action, &e.Outcome, &e.ResourceType,
			&e.ResourceID, &e.RequestID, &metadata, &e.OccurredAt); err != nil {
			return nil, nil, err
		}
		decoder := json.NewDecoder(bytes.NewReader([]byte(metadata)))
		decoder.UseNumber()
		if err := decoder.Decode(&e.Metadata); err != nil {
			return nil, nil, errors.New("invalid audit metadata")
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var next *id.ID
	if more && len(events) > 0 {
		last := events[len(events)-1].ID
		next = &last
	}
	return events, next, nil
}
