// Package webhooks is webhooks/: signed HTTP posts of task events to URLs that a workspace owner or admin
// subscribes (docs/webhooks.md). audit.Record calls Capture (through hooks.CaptureTaskEvent) for every task audit
// event, inside the transaction of the change, so a delivery exists exactly when the change commits. The
// webhook.deliver job (delivery.go) sends it, at least once.
package webhooks

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

const (
	DeliverJob    = "webhook.deliver"
	schemaVersion = 1
)

// EventType is WebhookEventType.
type EventType string

const (
	TaskCreated EventType = "task.created"
	TaskUpdated EventType = "task.updated"
	TaskDeleted EventType = "task.deleted"
)

func parseEventType(text string) (EventType, bool) {
	switch t := EventType(text); t {
	case TaskCreated, TaskUpdated, TaskDeleted, assigned, unassigned, commented, mentioned, chatMention, directMessage:
		return t, true
	}
	return "", false
}

// UnmarshalJSON validates the supported event names.
func (t *EventType) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil || string(data) == "null" {
		return fmt.Errorf("invalid webhook event type")
	}
	parsed, ok := parseEventType(text)
	if !ok {
		return fmt.Errorf("unknown webhook event type %q", text)
	}
	*t = parsed
	return nil
}

// taskEvent is the one map from a task audit action to the event it sends; field is "" when data.changes holds
// the audit metadata's changes, else the one field marked true. Actions not listed send nothing: a purge, relation
// changes, reorders, and the summary row of a bulk update (each task has its own row).
func taskEvent(action string) (eventType EventType, field string, ok bool) {
	switch action {
	case "task.created":
		return TaskCreated, "", true
	case "task.updated":
		return TaskUpdated, "", true
	case "task.restored":
		return TaskUpdated, "deleted_at", true
	case "task.auto_closed":
		return TaskUpdated, "status", true
	case "task.parent_changed":
		return TaskUpdated, "parent", true
	case "task.marked_duplicate", "task.unmarked_duplicate":
		return TaskUpdated, "duplicate_of", true
	case "task.deleted":
		return TaskDeleted, "", true
	}
	return "", "", false
}

// JobKind is the kind of the webhook.deliver job.
func JobKind() jobs.JobKind { return jobs.NewJobKind(DeliverJob).WithWorkspaceLimit(4) }

// enqueueIn queues the job that sends deliveryID, and names it as the delivery's sender.
func enqueueIn(ctx context.Context, tx *sql.Tx, workspaceID, deliveryID id.ID, now timestamp.Millis) error {
	job := jobs.NewJob(JobKind(), json.RawMessage(`{"delivery_id":"`+deliveryID.String()+`"}`), now).
		WithWorkspace(workspaceID.String())
	if _, err := jobs.EnqueueIn(ctx, tx, job); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE webhook_deliveries SET job_id = $1 WHERE id = $2", job.ID, deliveryID)
	return err
}

type envelope struct {
	ID            id.ID            `json:"id"`
	Type          EventType        `json:"type"`
	SchemaVersion int              `json:"schema_version"`
	OccurredAt    timestamp.Millis `json:"occurred_at"`
	WorkspaceID   id.ID            `json:"workspace_id"`
	Resource      resource         `json:"resource"`
	Actor         eventActor       `json:"actor"`
	Origin        origin           `json:"origin"`
	Data          any              `json:"data"`
}

type resource struct {
	Type string `json:"type"`
	ID   id.ID  `json:"id"`
}

// eventActor is who made the change. A service-account token write has no user_id.
type eventActor struct {
	UserID             *id.ID `json:"user_id"`
	APITokenID         any    `json:"api_token_id"`
	ServiceAccountID   any    `json:"service_account_id"`
	ServiceAccountName any    `json:"service_account_name"`
}

type origin struct {
	// The audit action, such as task.auto_closed.
	Action string `json:"action"`
}

// eventTask is ReadTask plus the identifier and the parent, which is shown only when the subscription covers the
// parent's project.
type eventTask struct {
	tokenapi.ReadTask
	Identifier   string `json:"identifier"`
	ParentTaskID *id.ID `json:"parent_task_id"`
}

// scope is what one subscription that takes the event may see of it: the whole task when it covers the task's
// project (fromVisible false when the task moved in from a project it does not cover), or only the task's id and
// the project it left when it covers only that one (movedOut).
type scope struct {
	movedOut      bool
	parentVisible bool
	fromVisible   bool
}

// Capture is the hooks.CaptureTaskEvent of a database (webhooks::capture): it writes the deliveries of a task
// audit event in the transaction that records it, and returns at once when no enabled subscription of the
// workspace covers the task's project.
func Capture(backend db.Backend) func(ctx context.Context, tx *sql.Tx, event hooks.TaskEvent) error {
	return func(ctx context.Context, tx *sql.Tx, event hooks.TaskEvent) error {
		if err := captureAssignment(ctx, tx, event); err != nil {
			return err
		}
		return capture(ctx, tx, backend, event)
	}
}

func capture(ctx context.Context, tx *sql.Tx, backend db.Backend, event hooks.TaskEvent) error {
	eventType, field, ok := taskEvent(event.Action)
	if !ok {
		return nil
	}
	metadata, err := toValue(event.Metadata)
	if err != nil {
		return err
	}
	object, _ := metadata.(map[string]any)
	// A move between projects also reaches the subscriptions of the project it left.
	var movedFrom *id.ID
	if field == "" {
		if text, ok := pointer(object, "changes", "project", "from").(string); ok {
			if parsed, err := id.Parse(text); err == nil {
				movedFrom = &parsed
			}
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT webhook_subscriptions.id, webhook_subscriptions.event_types, "+
		"webhook_subscription_projects.project_id, tasks.project_id AS task_project_id FROM tasks "+
		"JOIN webhook_subscription_projects ON (webhook_subscription_projects.project_id = tasks.project_id "+
		"OR webhook_subscription_projects.project_id = $3) "+
		"JOIN webhook_subscriptions ON webhook_subscriptions.id = webhook_subscription_projects.subscription_id "+
		"WHERE tasks.id = $1 AND webhook_subscriptions.workspace_id = $2 AND webhook_subscriptions.enabled = 1",
		event.TaskID, event.WorkspaceID, movedFrom)
	if err != nil {
		return err
	}
	// Per subscription: whether it covers the task's project, and whether the project it left.
	type covers struct{ task, from bool }
	matches := map[id.ID]*covers{}
	for rows.Next() {
		var subscriptionID id.ID
		var storedTypes, covered, taskProject string
		if err := rows.Scan(&subscriptionID, &storedTypes, &covered, &taskProject); err != nil {
			rows.Close()
			return err
		}
		if !slices.Contains(eventTypes(storedTypes), eventType) {
			continue
		}
		entry := matches[subscriptionID]
		if entry == nil {
			entry = &covers{}
			matches[subscriptionID] = entry
		}
		if covered == taskProject {
			entry.task = true
		} else {
			entry.from = true
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(matches) == 0 {
		return nil
	}
	task, projectKey, found, err := tasks.WebhookTaskInTx(ctx, tx, backend, event.WorkspaceID, event.TaskID)
	if err != nil || !found {
		return err
	}
	// Deliveries are written in subscription id order.
	subscriptionIDs := make([]id.ID, 0, len(matches))
	for subscriptionID := range matches {
		subscriptionIDs = append(subscriptionIDs, subscriptionID)
	}
	slices.SortFunc(subscriptionIDs, func(a, b id.ID) int {
		ab, bb := a.Bytes(), b.Bytes()
		return slices.Compare(ab[:], bb[:])
	})
	scopes := make([]scope, len(subscriptionIDs))
	for i, subscriptionID := range subscriptionIDs {
		match := matches[subscriptionID]
		if movedFrom != nil && !match.task {
			scopes[i] = scope{movedOut: true}
			continue
		}
		parentVisible := false
		if task.Parent != nil {
			if parentVisible, err = coversProject(ctx, tx, subscriptionID, task.Parent.ProjectID); err != nil {
				return err
			}
		}
		scopes[i] = scope{parentVisible: parentVisible, fromVisible: movedFrom == nil || match.from}
	}

	eventID := id.New()
	var changes any = map[string]any{}
	if field != "" {
		changes = map[string]any{field: true}
	} else if value, ok := object["changes"]; ok {
		changes = value
	}
	projectID := task.ProjectID
	identifier := fmt.Sprintf("%s-%d", projectKey, task.Number)
	version := tasks.Revision(task.Version, task.UpdatedAt)
	body := func(s scope) (string, error) {
		var data any
		switch {
		case s.movedOut:
			data = map[string]any{
				"project_id": *movedFrom,
				"moved_out":  true,
				"task":       map[string]any{"id": task.ID, "version": version},
				"changes":    map[string]any{"project": map[string]any{"from": *movedFrom, "to": nil}},
			}
		case eventType == TaskDeleted:
			data = map[string]any{
				"project_id": projectID,
				"task": map[string]any{
					"id":         task.ID,
					"project_id": projectID,
					"identifier": identifier,
					"version":    version,
					"deleted_at": task.DeletedAt,
				},
			}
		default:
			changes, err := toValue(changes)
			if err != nil {
				return "", err
			}
			// The old project and its status belong to a project this webhook does not select.
			if object, ok := changes.(map[string]any); ok && !s.fromVisible {
				for _, field := range []string{"project", "status"} {
					change, present := object[field]
					if !present {
						continue
					}
					switch change := change.(type) {
					case map[string]any:
						change["from"] = nil
					case nil:
						object[field] = map[string]any{"from": nil}
					}
				}
			}
			var parentTaskID *id.ID
			if task.Parent != nil && s.parentVisible {
				parentTaskID = &task.Parent.ID
			}
			// The task becomes a map: its keys are sorted.
			taskValue, err := toValue(eventTask{ReadTask: tokenapi.NewReadTask(task), Identifier: identifier,
				ParentTaskID: parentTaskID})
			if err != nil {
				return "", err
			}
			data = map[string]any{"project_id": projectID, "task": taskValue, "changes": changes}
		}
		encoded, err := jsonx.Marshal(envelope{
			ID:            eventID,
			Type:          eventType,
			SchemaVersion: schemaVersion,
			OccurredAt:    event.Now,
			WorkspaceID:   event.WorkspaceID,
			Resource:      resource{Type: "task", ID: event.TaskID},
			Actor: eventActor{
				UserID:             event.ActorID,
				APITokenID:         object["api_token_id"],
				ServiceAccountID:   object["actor_service_account_id"],
				ServiceAccountName: object["actor_service_account_name"],
			},
			Origin: origin{Action: event.Action},
			Data:   data,
		})
		if err != nil {
			return "", fmt.Errorf("webhook body: %w", err)
		}
		return string(encoded), nil
	}
	for i, subscriptionID := range subscriptionIDs {
		deliveryID := id.New()
		// A moved-out delivery belongs to the project it left: the send-time check needs it to still be live
		// and selected.
		deliveryProject := projectID
		if scopes[i].movedOut {
			deliveryProject = *movedFrom
		}
		text, err := body(scopes[i])
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO webhook_deliveries (id, subscription_id, workspace_id, "+
			"project_id, event_id, event_type, resource_id, body, state, attempt_count, created_at, updated_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'pending', 0, $9, $10)",
			deliveryID, subscriptionID, event.WorkspaceID, deliveryProject, eventID, string(eventType),
			event.TaskID, text, event.Now, event.Now); err != nil {
			return err
		}
		if err := enqueueIn(ctx, tx, event.WorkspaceID, deliveryID, event.Now); err != nil {
			return err
		}
	}
	return nil
}

// toValue turns a value into generic JSON: objects become maps, so they encode with sorted keys.
func toValue(value any) (any, error) {
	encoded, err := jsonx.Marshal(value)
	if err != nil {
		return nil, err
	}
	var decoded any
	if err := jsonx.Decode(encoded, &decoded); err != nil {
		return nil, err
	}
	return decoded, nil
}

// pointer is Value::pointer for object keys.
func pointer(object map[string]any, keys ...string) any {
	var current any = object
	for _, key := range keys {
		next, ok := current.(map[string]any)
		if !ok {
			return nil
		}
		current = next[key]
	}
	return current
}
