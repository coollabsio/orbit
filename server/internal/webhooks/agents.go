package webhooks

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

const (
	assigned      EventType = "agent.assigned"
	unassigned    EventType = "agent.unassigned"
	commented     EventType = "agent.comment"
	mentioned     EventType = "agent.mentioned"
	chatMention   EventType = "agent.chat_mention"
	directMessage EventType = "agent.dm"
)

// checkAgent checks that only an agent subscription has agent events. With eligible, it also checks that the agent
// is an active member who can read every project; turning a subscription off skips that, so a manager can pause one
// whose agent lost access.
func (k *call) checkAgent(tx *sql.Tx, agent *id.ID, input newSubscription, eligible bool) error {
	for _, event := range input.eventTypes {
		if strings.HasPrefix(string(event), "agent.") != (agent != nil) {
			return httpx.Validation("event_types")
		}
	}
	if agent == nil || !eligible {
		return nil
	}
	var ok db.Flag
	err := tx.QueryRowContext(k.ctx(), "SELECT EXISTS(SELECT 1 FROM users u JOIN memberships m ON m.user_id=u.id WHERE m.workspace_id=$1 AND u.id=$2 AND u.agent=1 AND u.suspended_at IS NULL)", k.workspaceID, *agent).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return httpx.Validation("agent_id")
	}
	for _, project := range input.projectIDs {
		if _, err := access.RequireProject(k.ctx(), tx, k.workspaceID, project, *agent); err != nil {
			return httpx.Validation("project_ids")
		}
	}
	return nil
}

func captureAssignment(ctx context.Context, tx *sql.Tx, event hooks.TaskEvent) error {
	if event.Importing || event.Action != "task.created" && event.Action != "task.updated" {
		return nil
	}
	signal := hooks.AgentEvent{WorkspaceID: event.WorkspaceID, TaskID: event.TaskID, ResourceID: event.TaskID, ActorID: event.ActorID, Now: event.Now, Kind: string(assigned)}
	if event.Action == "task.created" {
		return CaptureAgentEvent(ctx, tx, signal)
	}
	data, err := toValue(event.Metadata)
	if err != nil {
		return err
	}
	obj, _ := data.(map[string]any)
	for _, change := range []string{"added", "removed"} {
		ids, _ := pointer(obj, "changes", "assignees", change).([]any)
		if len(ids) == 0 {
			continue
		}
		signal.Mentioned = nil
		for _, value := range ids {
			text, _ := value.(string)
			user, err := id.Parse(text)
			if err != nil {
				return err
			}
			signal.Mentioned = append(signal.Mentioned, user)
		}
		if change == "removed" {
			signal.Kind = string(unassigned)
		}
		if err := CaptureAgentEvent(ctx, tx, signal); err != nil {
			return err
		}
	}
	return nil
}

// CaptureAgentEvent queues small signed signals through the same outbox and
// retry logic as project webhooks. Never include user-supplied message text.
func CaptureAgentEvent(ctx context.Context, tx *sql.Tx, e hooks.AgentEvent) error {
	chat := !e.ConversationID.IsZero()
	var rows *sql.Rows
	var err error
	if chat {
		rows, err = tx.QueryContext(ctx, "SELECT s.id,s.agent_id,s.event_types,m.conversation_id,0 FROM webhook_subscriptions s JOIN users au ON au.id=s.agent_id AND au.suspended_at IS NULL JOIN chat_members m ON m.user_id=s.agent_id AND m.workspace_id=s.workspace_id WHERE s.workspace_id=$1 AND s.enabled=1 AND m.conversation_id=$2", e.WorkspaceID, e.ConversationID)
	} else {
		rows, err = tx.QueryContext(ctx, "SELECT s.id,s.agent_id,s.event_types,t.project_id,CASE WHEN a.user_id IS NULL THEN 0 ELSE 1 END FROM webhook_subscriptions s JOIN users au ON au.id=s.agent_id AND au.suspended_at IS NULL JOIN webhook_subscription_projects p ON p.subscription_id=s.id JOIN tasks t ON t.project_id=p.project_id LEFT JOIN task_assignees a ON a.task_id=t.id AND a.user_id=s.agent_id WHERE s.workspace_id=$1 AND t.id=$2 AND s.enabled=1 AND s.agent_id IS NOT NULL AND "+access.UserSeesProjectSQL("t.project_id", "s.agent_id"), e.WorkspaceID, e.TaskID)
	}
	if err != nil {
		return err
	}
	defer rows.Close()
	type recipient struct {
		subscription, agent, scope id.ID
		kind                       EventType
	}
	var recipients []recipient
	for rows.Next() {
		var r recipient
		var types string
		var isAssigned int64
		if err = rows.Scan(&r.subscription, &r.agent, &types, &r.scope, &isAssigned); err != nil {
			return err
		}
		if e.ActorID != nil && *e.ActorID == r.agent {
			continue
		}
		r.kind = EventType(e.Kind)
		match := slices.Contains(e.Mentioned, r.agent)
		enabled := eventTypes(types)
		switch r.kind {
		case assigned:
			if isAssigned == 0 || len(e.Mentioned) > 0 && !match {
				continue
			}
		case unassigned, chatMention:
			if !match {
				continue
			}
		case commented:
			if match && slices.Contains(enabled, mentioned) {
				r.kind = mentioned
			} else if isAssigned == 0 {
				continue
			}
		}
		if slices.Contains(enabled, r.kind) {
			recipients = append(recipients, r)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, r := range recipients {
		eventID, delivery := id.New(), id.New()
		data := map[string]id.ID{"agent_id": r.agent}
		resourceType := "task"
		if chat {
			data["conversation_id"] = e.ConversationID
			resourceType = "message"
		} else {
			data["task_id"] = e.TaskID
			if e.TaskID != e.ResourceID {
				resourceType = "comment"
			}
		}
		raw, err := json.Marshal(envelope{ID: eventID, Type: r.kind, SchemaVersion: schemaVersion, OccurredAt: e.Now, WorkspaceID: e.WorkspaceID, Resource: resource{Type: resourceType, ID: e.ResourceID}, Actor: eventActor{UserID: e.ActorID}, Origin: origin{Action: string(r.kind)}, Data: data})
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO webhook_deliveries(id,subscription_id,workspace_id,project_id,event_id,event_type,resource_id,body,state,attempt_count,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,'pending',0,$9,$9)", delivery, r.subscription, e.WorkspaceID, r.scope, eventID, string(r.kind), e.ResourceID, string(raw), e.Now); err != nil {
			return err
		}
		if err = enqueueIn(ctx, tx, e.WorkspaceID, delivery, e.Now); err != nil {
			return err
		}
	}
	return nil
}
