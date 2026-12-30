// Package audit writes the audit log. Every mutation records a row in its own transaction.
package audit

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const maxMetadataBytes = 2048

type Outcome string

const (
	Success Outcome = "success"
	Failure Outcome = "failure"
)

// Entry is one audit row. Metadata is any JSON value; nil writes {}.
type Entry struct {
	ActorID      *id.ID
	Action       string
	Outcome      Outcome
	ResourceType string
	ResourceID   *id.ID
	RequestID    string
	Metadata     any
	Now          timestamp.Millis
	// Importing marks a write of an import: its task webhook rows stay, but no agent gets a signal.
	Importing bool
}

// Record writes a workspace's audit row. A successful row about a task also writes its webhook
// deliveries, in the same transaction.
func Record(ctx context.Context, tx *sql.Tx, workspaceID id.ID, e Entry) error {
	return record(ctx, tx, &workspaceID, e)
}

// RecordGlobal writes an audit row of no workspace.
func RecordGlobal(ctx context.Context, tx *sql.Tx, e Entry) error { return record(ctx, tx, nil, e) }

// RecordMutation is the success row of a member's change: empty metadata.
func RecordMutation(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, action, resourceType string,
	resourceID id.ID, requestID string, now timestamp.Millis) error {
	return Record(ctx, tx, workspaceID, Entry{ActorID: &actorID, Action: action, Outcome: Success,
		ResourceType: resourceType, ResourceID: &resourceID, RequestID: requestID, Now: now})
}

func record(ctx context.Context, tx *sql.Tx, workspaceID *id.ID, e Entry) error {
	if e.Metadata == nil {
		e.Metadata = map[string]any{}
	}
	_, err := tx.ExecContext(ctx,
		"INSERT INTO audit_events (id, workspace_id, actor_id, action, outcome, resource_type, "+
			"resource_id, request_id, metadata_json, occurred_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)",
		id.New(), workspaceID, e.ActorID, e.Action, string(e.Outcome), e.ResourceType, e.ResourceID,
		boundedText(e.RequestID, 128), boundedMetadata(e.Metadata), e.Now)
	if err != nil {
		return err
	}
	// Every task change is recorded here, so this is where its webhook deliveries are written.
	if workspaceID != nil && e.Outcome == Success && e.ResourceType == "task" && e.ResourceID != nil {
		return hooks.CaptureTaskEvent(ctx, tx, hooks.TaskEvent{WorkspaceID: *workspaceID, TaskID: *e.ResourceID,
			Action: e.Action, ActorID: e.ActorID, Metadata: e.Metadata, Now: e.Now, Importing: e.Importing})
	}
	return nil
}

func boundedMetadata(metadata any) string {
	encoded, err := jsonx.Marshal(metadata)
	if err != nil {
		return "{}"
	}
	if len(encoded) > maxMetadataBytes {
		return `{"truncated":true}`
	}
	return string(encoded)
}

func boundedText(value string, maxChars int) string {
	runes := []rune(value)
	if len(runes) <= maxChars {
		return value
	}
	return string(runes[:maxChars])
}
