package tasks

// Owner: CORE-WRITES. The task writes of integrations (sync a GitHub work item, create a Discord task, reconcile GitHub attribution). The GitHub and
// Discord packages call them.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// GithubWorkItem is a GitHub issue or pull request as the sync writes it to its task.
type GithubWorkItem struct {
	Repository  string
	Number      int64
	ProjectID   id.ID
	Title       string
	Description string
	// issue or pull_request.
	Kind string
	// open or closed; pull requests also merged.
	State        string
	StateChanged bool
}

// DiscordTask is a task created from a Discord message.
type DiscordTask struct {
	SourceURL   string
	EventID     string
	PayloadHash [32]byte
	ProjectID   id.ID
	Title       string
	Description string
}

// githubServiceAccountInTx is the workspace's GitHub service account, enabled again or created
// (github_service_account_in_tx).
func githubServiceAccountInTx(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, now timestamp.Millis) (ServiceAccount, error) {
	// Revoking tokens never disables this account; one disabled otherwise is enabled again, as the unique name
	// allows only one.
	var stored, name string
	err := tx.QueryRowContext(ctx, "UPDATE service_accounts SET disabled_at = NULL WHERE workspace_id = $1 "+
		"AND lower(name) = 'github' RETURNING id, name", workspaceID).Scan(&stored, &name)
	if err == nil {
		accountID, err := parseStoredID(stored)
		return ServiceAccount{ID: accountID, Name: name}, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ServiceAccount{}, err
	}
	accountID := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO service_accounts (id, workspace_id, name, created_by, created_at) "+
		"VALUES ($1, $2, 'GitHub', $3, $4)", accountID, workspaceID, actorID, now); err != nil {
		return ServiceAccount{}, err
	}
	return ServiceAccount{ID: accountID, Name: "GitHub"}, nil
}

// recordPrincipalMutation is record_principal_mutation: the success row of a write by a service account (no user
// actor, the account in the metadata) or else by the member.
func recordPrincipalMutation(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, account *ServiceAccount,
	action, resourceType string, resourceID id.ID, requestID string, now timestamp.Millis) error {
	if account == nil {
		return audit.RecordMutation(ctx, tx, workspaceID, actorID, action, resourceType, resourceID, requestID, now)
	}
	return audit.Record(ctx, tx, workspaceID, audit.Entry{Action: action, Outcome: audit.Success,
		ResourceType: resourceType, ResourceID: &resourceID, RequestID: requestID,
		Metadata: map[string]any{"actor_service_account_id": account.ID, "actor_service_account_name": account.Name},
		Now:      now})
}

// ReconcileGithubAttribution credits the GitHub service account, not the member who connected GitHub, with the
// tasks the sync made and their audit rows (reconcile_github_attribution; a startup step).
func (s *Store) ReconcileGithubAttribution(ctx context.Context, now timestamp.Millis) error {
	workspaces, err := queryStrings(ctx, s.db.Pool(), "SELECT DISTINCT workspace_id FROM github_issue_links")
	if err != nil {
		return err
	}
	for _, value := range workspaces {
		workspaceID, err := parseStoredID(value)
		if err != nil {
			return err
		}
		if err := s.reconcileGithubAttribution(ctx, workspaceID, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) reconcileGithubAttribution(ctx context.Context, workspaceID id.ID, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var owner string
	err = tx.QueryRowContext(ctx, "SELECT user_id FROM memberships WHERE workspace_id = $1 AND role = 'owner' LIMIT 1",
		workspaceID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	ownerID, err := parseStoredID(owner)
	if err != nil {
		return err
	}
	account, err := githubServiceAccountInTx(ctx, tx, workspaceID, ownerID, now)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE tasks SET creator_service_account_id = $1 WHERE workspace_id = $2 "+
		"AND creator_service_account_id IS NULL AND id IN (SELECT task_id FROM github_issue_links WHERE workspace_id = $3)",
		account.ID, workspaceID, workspaceID); err != nil {
		return err
	}
	metadata := "json_set(metadata_json, '$.actor_service_account_id', $1, '$.actor_service_account_name', $2)"
	if s.db.Backend() == db.Postgres {
		metadata = "(metadata_json::jsonb || jsonb_build_object('actor_service_account_id', $1::text, " +
			"'actor_service_account_name', $2::text))::text"
	}
	if _, err := tx.ExecContext(ctx, "UPDATE audit_events SET actor_id = NULL, metadata_json = "+metadata+
		" WHERE workspace_id = $3 AND resource_type = 'task' AND resource_id IN (SELECT task_id FROM github_issue_links "+
		"WHERE workspace_id = $4) AND actor_id IS NOT NULL AND action IN ('task.created', "+
		"'github.work_item.link.updated', 'github.issue.link.updated')",
		account.ID, account.Name, workspaceID, workspaceID); err != nil {
		return err
	}
	return tx.Commit()
}

// SyncGithubWorkItem writes a GitHub issue or pull request to its task, creating the task (with the GitHub label)
// the first time (sync_github_work_item). The GitHub service account is the actor; actorID is the member who
// connected the repository.
func (s *Store) SyncGithubWorkItem(ctx context.Context, workspaceID, actorID id.ID, issue GithubWorkItem,
	requestID string, now timestamp.Millis) (id.ID, error) {
	// A linked task's live description is replaced with the issue body in the transaction below; its room is
	// locked first.
	var (
		linked   string
		collab   hooks.TaskDocWrite
		collabID id.ID
	)
	err := s.db.Pool().QueryRowContext(ctx, "SELECT task_id FROM github_issue_links WHERE workspace_id = $1 "+
		"AND repository = $2 AND issue_number = $3", workspaceID, issue.Repository, issue.Number).Scan(&linked)
	switch {
	case err == nil:
		if collabID, err = parseStoredID(linked); err != nil {
			return id.ID{}, err
		}
		w, err := s.writeTaskDoc(ctx, collabID)
		if err != nil {
			return id.ID{}, err
		}
		defer w.Close()
		collab = w
	case !errors.Is(err, sql.ErrNoRows):
		return id.ID{}, err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return id.ID{}, err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return id.ID{}, err
	}
	// The repository's connection chose the project; the sync runs for it, not for a reader.
	scope := access.ScopeAll
	account, err := githubServiceAccountInTx(ctx, tx, workspaceID, actorID, now)
	if err != nil {
		return id.ID{}, err
	}
	if _, err := projectInTx(ctx, tx, scope, workspaceID, issue.ProjectID, false); err != nil {
		return id.ID{}, err
	}
	path := "issues"
	if issue.Kind == "pull_request" {
		path = "pull"
		if _, err := tx.ExecContext(ctx, "DELETE FROM github_pull_links WHERE workspace_id = $1 AND repository = $2 "+
			"AND pull_number = $3", workspaceID, issue.Repository, issue.Number); err != nil {
			return id.ID{}, err
		}
	}
	issueURL := fmt.Sprintf("https://github.com/%s/%s/%d", issue.Repository, path, issue.Number)
	statusCategory := "unstarted"
	switch {
	case issue.Kind == "pull_request" && issue.State == "merged", issue.Kind == "issue" && issue.State == "closed":
		statusCategory = "completed"
	case issue.Kind == "pull_request" && issue.State == "closed":
		statusCategory = "cancelled"
	}
	var (
		existingTask, existingKind, existingProject, currentStatus string
		deletedAt                                                  *int64
	)
	err = tx.QueryRowContext(ctx, "SELECT github_issue_links.task_id, github_issue_links.kind, tasks.project_id, "+
		"tasks.status_id, tasks.deleted_at FROM github_issue_links JOIN tasks ON tasks.id = github_issue_links.task_id "+
		"WHERE github_issue_links.workspace_id = $1 AND repository = $2 AND issue_number = $3",
		workspaceID, issue.Repository, issue.Number).Scan(&existingTask, &existingKind, &existingProject, &currentStatus, &deletedAt)
	if err == nil {
		taskID, err := s.syncLinkedTask(ctx, tx, workspaceID, actorID, &account, issue, issueURL, statusCategory,
			existingTask, existingKind, existingProject, currentStatus, deletedAt != nil, collab, collabID, requestID, now)
		if err != nil {
			return id.ID{}, err
		}
		if err := tx.Commit(); err != nil {
			return id.ID{}, err
		}
		if collab != nil {
			collab.Commit()
		}
		return taskID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return id.ID{}, err
	}
	if err := hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitTasks, 1); err != nil {
		return id.ID{}, err
	}
	var statusID string
	err = tx.QueryRowContext(ctx, "SELECT id FROM task_statuses WHERE workspace_id = $1 AND project_id = $2 "+
		"AND category <> 'duplicate' ORDER BY CASE WHEN category = $3 THEN 0 WHEN category = 'unstarted' THEN 1 ELSE 2 END, "+
		"CASE WHEN lower(name) = 'done' THEN 0 ELSE 1 END, position, id LIMIT 1",
		workspaceID, issue.ProjectID, statusCategory).Scan(&statusID)
	if err != nil {
		return id.ID{}, noRows(err)
	}
	labelID, err := integrationLabelInTx(ctx, tx, workspaceID, actorID, &account, issue.ProjectID, "github", "GitHub",
		"#6e7681", requestID, now)
	if err != nil {
		return id.ID{}, err
	}
	taskID := id.New()
	var position int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(position) + 1, 0) FROM tasks WHERE workspace_id = $1 "+
		"AND project_id = $2 AND status_id = $3 AND deleted_at IS NULL", workspaceID, issue.ProjectID, statusID).Scan(&position); err != nil {
		return id.ID{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, description, "+
		"source_url, priority, position, creator_id, creator_service_account_id, version, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, 'none', $8, $9, $10, 0, $11, $12)",
		taskID, workspaceID, issue.ProjectID, statusID, issue.Title, issue.Description, issueURL, position, actorID,
		account.ID, now, now); err != nil {
		return id.ID{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO task_labels (task_id, label_id) VALUES ($1, $2)", taskID, labelID); err != nil {
		return id.ID{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO github_issue_links (workspace_id, repository, issue_number, task_id, "+
		"kind, pull_state) VALUES ($1, $2, $3, $4, $5, $6)", workspaceID, issue.Repository, issue.Number, taskID,
		issue.Kind, issue.State); err != nil {
		return id.ID{}, err
	}
	if err := recordPrincipalMutation(ctx, tx, workspaceID, actorID, &account, "task.created", "task", taskID,
		requestID, now); err != nil {
		return id.ID{}, err
	}
	return taskID, tx.Commit()
}

// syncLinkedTask is the branch of sync_github_work_item for an issue that already has its task.
func (s *Store) syncLinkedTask(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, account *ServiceAccount,
	issue GithubWorkItem, issueURL, statusCategory, storedTaskID, kind, projectID, currentStatus string,
	wasDeleted bool, collab hooks.TaskDocWrite, collabID id.ID, requestID string, now timestamp.Millis) (id.ID, error) {
	taskID, err := parseStoredID(storedTaskID)
	if err != nil {
		return id.ID{}, err
	}
	if wasDeleted {
		if err := hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitTasks, 1); err != nil {
			return id.ID{}, err
		}
	}
	project, err := parseStoredID(projectID)
	if err != nil {
		return id.ID{}, err
	}
	if project != issue.ProjectID || kind != issue.Kind {
		return id.ID{}, ErrIntegrationConflict
	}
	statusID := currentStatus
	if issue.StateChanged || wasDeleted {
		var matched string
		err := tx.QueryRowContext(ctx, "SELECT id FROM task_statuses WHERE workspace_id = $1 AND project_id = $2 "+
			"AND category = $3 ORDER BY CASE WHEN lower(name) = 'done' THEN 0 ELSE 1 END, position, id LIMIT 1",
			workspaceID, projectID, statusCategory).Scan(&matched)
		switch {
		case err == nil:
			statusID = matched
		case !errors.Is(err, sql.ErrNoRows):
			return id.ID{}, err
		}
	}
	leavesDuplicate := false
	if currentStatus != statusID {
		current, err := parseStoredID(currentStatus)
		if err != nil {
			return id.ID{}, err
		}
		category, err := statusCategoryInTx(ctx, tx, workspaceID, current)
		if err != nil {
			return id.ID{}, err
		}
		leavesDuplicate = category == relationDuplicate
	}
	before, err := snapshotInTx(ctx, tx, taskID)
	if err != nil {
		return id.ID{}, err
	}
	// A task un-trashed while its parent is still in the trash comes back top-level, as in RestoreTask.
	var orphanedFrom *id.ID
	if before != nil && before.parentTaskID != nil && wasDeleted {
		live, err := taskIsLiveInTx(ctx, tx, *before.parentTaskID)
		if err != nil {
			return id.ID{}, err
		}
		if !live {
			orphanedFrom = before.parentTaskID
		}
	}
	var storedDescription string
	if err := tx.QueryRowContext(ctx, "SELECT description FROM tasks WHERE id = $1", taskID).Scan(&storedDescription); err != nil {
		return id.ID{}, err
	}
	if storedDescription != issue.Description {
		blocks, err := markdownBlocks(ctx, tx, workspaceID, taskID, issue.Description)
		if err != nil {
			return id.ID{}, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET description_json = $1 WHERE id = $2",
			string(doc.Marshal(blocks)), taskID); err != nil {
			return id.ID{}, err
		}
		if collab != nil && collabID == taskID {
			if err := replaceTaskDoc(ctx, collab, tx, blocks, actorID, now); err != nil {
				return id.ID{}, err
			}
		}
	}
	result, err := tx.ExecContext(ctx, "UPDATE tasks SET title = $1, description = $2, source_url = $3, status_id = $4, "+
		"deleted_at = NULL, version = version + 1, updated_at = $5 WHERE id = $6 AND workspace_id = $7 "+
		"AND (deleted_at IS NOT NULL OR title != $8 OR description != $9 OR source_url IS DISTINCT FROM $10 "+
		"OR status_id != $11)", issue.Title, issue.Description, issueURL, statusID, now, taskID, workspaceID,
		issue.Title, issue.Description, issueURL, statusID)
	if err != nil {
		return id.ID{}, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return id.ID{}, err
	}
	if orphanedFrom != nil {
		// The UPDATE above always ran (the task was in the trash) and bumped the version.
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET parent_task_id = NULL WHERE id = $1", taskID); err != nil {
			return id.ID{}, err
		}
		fromProjectID, err := projectIDOfInTx(ctx, tx, orphanedFrom)
		if err != nil {
			return id.ID{}, err
		}
		if err := audit.Record(ctx, tx, workspaceID, audit.Entry{Action: "task.parent_changed", Outcome: audit.Success,
			ResourceType: "task", ResourceID: &taskID, RequestID: requestID, Metadata: map[string]any{
				"from": *orphanedFrom, "to": nil, "from_project_id": fromProjectID, "to_project_id": nil,
				"actor_service_account_id": account.ID, "actor_service_account_name": account.Name}, Now: now}); err != nil {
			return id.ID{}, err
		}
	}
	if leavesDuplicate {
		if _, err := deleteDuplicateRelationInTx(ctx, tx, workspaceID, relationActor{UserID: actorID, ServiceAccount: account},
			taskID, requestID, now); err != nil {
			return id.ID{}, err
		}
	}
	if changed > 0 {
		action := "task.updated"
		if wasDeleted {
			action = "task.restored"
		}
		if err := recordPrincipalMutation(ctx, tx, workspaceID, actorID, account, action, "task", taskID, requestID, now); err != nil {
			return id.ID{}, err
		}
	}
	// The automation follows every write path, GitHub's included.
	after, err := snapshotInTx(ctx, tx, taskID)
	if err != nil {
		return id.ID{}, err
	}
	automation := automationActor{WorkspaceID: workspaceID, ActorID: actorID, ServiceAccount: account,
		RequestID: requestID, Now: now}
	if before != nil && after != nil {
		autoClosed := []AutoClosed{}
		if err := runAutomationInTx(ctx, tx, automation, taskID, before, after, &autoClosed); err != nil {
			return id.ID{}, err
		}
	}
	if err := s.spawnNextInTx(ctx, tx, automation); err != nil {
		return id.ID{}, err
	}
	result, err = tx.ExecContext(ctx, "UPDATE github_issue_links SET sync_paused = 0, pull_state = $1 WHERE task_id = $2 "+
		"AND (sync_paused != 0 OR pull_state IS DISTINCT FROM $3)", issue.State, taskID, issue.State)
	if err != nil {
		return id.ID{}, err
	}
	resumed, err := result.RowsAffected()
	if err != nil {
		return id.ID{}, err
	}
	if resumed > 0 && changed == 0 {
		if err := recordPrincipalMutation(ctx, tx, workspaceID, actorID, account, "github.work_item.link.updated",
			"task", taskID, requestID, now); err != nil {
			return id.ID{}, err
		}
	}
	return taskID, nil
}

// integrationLabelInTx is the project's label named like name (case-insensitive, oldest id first), created with
// display and color when the project has none.
func integrationLabelInTx(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, account *ServiceAccount,
	projectID id.ID, name, display, color, requestID string, now timestamp.Millis) (string, error) {
	var labelID string
	err := tx.QueryRowContext(ctx, "SELECT id FROM labels WHERE workspace_id = $1 AND project_id = $2 "+
		"AND lower(name) = $3 ORDER BY id LIMIT 1", workspaceID, projectID, name).Scan(&labelID)
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return labelID, err
	}
	created := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO labels (id, workspace_id, project_id, name, color, version, "+
		"created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 0, $6, $7)", created, workspaceID, projectID, display,
		color, now, now); err != nil {
		return "", err
	}
	if err := recordPrincipalMutation(ctx, tx, workspaceID, actorID, account, "label.created", "label", created,
		requestID, now); err != nil {
		return "", err
	}
	return created.String(), nil
}

// CreateDiscordTask creates the task of a Discord message once per event (create_discord_task). created is false
// when the event was already handled and its task is live; the same event with another payload is
// ErrIntegrationConflict. With serviceAccountID the account (enabled, of the workspace) is the actor.
func (s *Store) CreateDiscordTask(ctx context.Context, workspaceID, actorID id.ID, serviceAccountID *id.ID,
	input DiscordTask, requestID string, now timestamp.Millis) (task TaskRecord, created bool, err error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return TaskRecord{}, false, err
	}
	defer tx.Rollback()
	// The Discord connection chose the project; the task is created for it.
	scope := access.ScopeAll
	var account *ServiceAccount
	if serviceAccountID != nil {
		var name string
		if err := tx.QueryRowContext(ctx, "SELECT name FROM service_accounts WHERE id = $1 AND workspace_id = $2 "+
			"AND disabled_at IS NULL", *serviceAccountID, workspaceID).Scan(&name); err != nil {
			return TaskRecord{}, false, noRows(err)
		}
		account = &ServiceAccount{ID: *serviceAccountID, Name: name}
	} else if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return TaskRecord{}, false, err
	}
	var (
		storedTask  string
		payloadHash []byte
		deletedAt   *int64
	)
	err = tx.QueryRowContext(ctx, "SELECT integration_events.task_id, integration_events.payload_hash, tasks.deleted_at "+
		"FROM integration_events JOIN tasks ON tasks.id = integration_events.task_id "+
		"WHERE integration_events.workspace_id = $1 AND integration_events.provider = 'discord' "+
		"AND integration_events.external_event_id = $2", workspaceID, input.EventID).Scan(&storedTask, &payloadHash, &deletedAt)
	switch {
	case err == nil && deletedAt != nil:
		if _, err := tx.ExecContext(ctx, "DELETE FROM integration_events WHERE workspace_id = $1 AND provider = 'discord' "+
			"AND external_event_id = $2", workspaceID, input.EventID); err != nil {
			return TaskRecord{}, false, err
		}
	case err == nil:
		if !bytes.Equal(payloadHash, input.PayloadHash[:]) {
			return TaskRecord{}, false, ErrIntegrationConflict
		}
		taskID, err := parseStoredID(storedTask)
		if err != nil {
			return TaskRecord{}, false, err
		}
		task, err := taskInTx(ctx, tx, s.db.Backend(), scope, workspaceID, taskID, false)
		if err != nil {
			return TaskRecord{}, false, err
		}
		return task, false, tx.Commit()
	case !errors.Is(err, sql.ErrNoRows):
		return TaskRecord{}, false, err
	}
	if _, err := projectInTx(ctx, tx, scope, workspaceID, input.ProjectID, false); err != nil {
		return TaskRecord{}, false, err
	}
	if err := hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitTasks, 1); err != nil {
		return TaskRecord{}, false, err
	}
	statusID, err := defaultStatusIDInTx(ctx, tx, workspaceID, input.ProjectID)
	if err != nil {
		return TaskRecord{}, false, err
	}
	if statusID == nil {
		return TaskRecord{}, false, ErrNotFound
	}
	labelID, err := integrationLabelInTx(ctx, tx, workspaceID, actorID, account, input.ProjectID, "discord", "Discord",
		"#5865F2", requestID, now)
	if err != nil {
		return TaskRecord{}, false, err
	}
	taskID := id.New()
	var position int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(position) + 1, 0) FROM tasks WHERE workspace_id = $1 "+
		"AND project_id = $2 AND status_id = $3 AND deleted_at IS NULL", workspaceID, input.ProjectID, *statusID).Scan(&position); err != nil {
		return TaskRecord{}, false, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, description, "+
		"source_url, priority, position, creator_id, creator_service_account_id, version, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, 'none', $8, $9, $10, 0, $11, $12)",
		taskID, workspaceID, input.ProjectID, *statusID, input.Title, input.Description, input.SourceURL, position,
		actorID, serviceAccountID, now, now); err != nil {
		return TaskRecord{}, false, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO task_labels (task_id, label_id) VALUES ($1, $2)", taskID, labelID); err != nil {
		return TaskRecord{}, false, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO integration_events (workspace_id, provider, external_event_id, "+
		"payload_hash, task_id, created_at) VALUES ($1, 'discord', $2, $3, $4, $5)",
		workspaceID, input.EventID, input.PayloadHash[:], taskID, now); err != nil {
		return TaskRecord{}, false, err
	}
	if err := recordPrincipalMutation(ctx, tx, workspaceID, actorID, account, "task.created", "task", taskID,
		requestID, now); err != nil {
		return TaskRecord{}, false, err
	}
	task, err = taskInTx(ctx, tx, s.db.Backend(), scope, workspaceID, taskID, false)
	if err != nil {
		return TaskRecord{}, false, err
	}
	return task, true, tx.Commit()
}
