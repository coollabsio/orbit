// Package realtime sends workspace invalidations. HTTP remains authoritative for resource data.
//
// Nothing here publishes: the trigger audit_workspace_realtime (migration 0011, Postgres baseline) numbers every
// successful audit row of a workspace in realtime_sequences and writes it to outbox_events, in the writer's own
// transaction. A write that records its audit row (audit.Record, audit.RecordMutation) thus reaches every
// /events socket of the workspace, on every server: each socket reads the table once a second.
package realtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// retentionMS is how long a cursor can be replayed; an older one gets resync_required.
const retentionMS = 7 * 24 * 60 * 60 * 1000

// Events is one coalesced notification: every change in (after, sequence].
type Events struct {
	Version int    `json:"version"`
	Kind    string `json:"kind"`
	// Strings avoid losing precision in browser JSON numbers.
	Sequence          string `json:"sequence"`
	WorkspacesChanged bool   `json:"workspaces_changed"`
	ProfileChanged    bool   `json:"profile_changed"`
	// Every change in the range is a saved-view write, so clients refresh only their views.
	ViewsOnly bool `json:"views_only"`
	// GitHub pull requests that changed in the range (owner/repo#12): open viewers refetch them.
	GithubPulls []string `json:"github_pulls"`
	// Every change in the range is a GitHub pull request change: clients refetch only those pull requests.
	GithubOnly bool `json:"github_only"`
}

const (
	kindChanged = "workspace.changed"
	kindResync  = "resync_required"
)

// Replay gives the notification for a client that has seen the events up to after (nil: none).
// A cursor that is negative, ahead of the workspace, or older than the kept events gets resync_required.
func Replay(ctx context.Context, database *db.Database, workspaceID id.ID, after *int64) (*Events, error) {
	// One transaction for the cursor check and the reads (a snapshot on SQLite; on Postgres each
	// statement reads committed rows).
	tx, err := database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var latest int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE((SELECT sequence FROM realtime_sequences WHERE workspace_id=$1),0)", workspaceID).
		Scan(&latest); err != nil {
		return nil, err
	}
	var oldest sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		"SELECT MIN(sequence) FROM outbox_events WHERE workspace_id=$1 AND created_at>=$2",
		workspaceID, timestamp.Now().Int64()-retentionMS).Scan(&oldest); err != nil {
		return nil, err
	}
	valid := after != nil && *after >= 0 && *after <= latest &&
		(*after == latest || (oldest.Valid && *after >= oldest.Int64-1))
	events := &Events{Version: 1, Kind: kindResync, Sequence: strconv.FormatInt(latest, 10), GithubPulls: []string{}}
	switch {
	case !valid:
		events.WorkspacesChanged, events.ProfileChanged = true, true
	case *after == latest:
		events.Kind = kindChanged
	default:
		events.Kind = kindChanged
		if err := readRange(ctx, tx, workspaceID, *after, latest, events); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return events, nil
}

// readRange fills events with what changed in (after, latest].
func readRange(ctx context.Context, tx *sql.Tx, workspaceID id.ID, after, latest int64, events *Events) error {
	rows, err := tx.QueryContext(ctx, "SELECT a.metadata_json FROM outbox_events e JOIN audit_events a ON a.id = e.id "+
		"WHERE e.scope = $1 AND e.sequence > $2 AND e.sequence <= $3 AND a.resource_type = 'github_pull' LIMIT 200",
		workspaceID, after, latest)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var metadata string
		if err := rows.Scan(&metadata); err != nil {
			return err
		}
		var value struct {
			Pull any `json:"pull"`
		}
		if json.Unmarshal([]byte(metadata), &value) != nil {
			continue
		}
		if pull, ok := value.Pull.(string); ok {
			events.GithubPulls = append(events.GithubPulls, pull)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Sorted, each once.
	slices.Sort(events.GithubPulls)
	events.GithubPulls = slices.Compact(events.GithubPulls)
	var others int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM outbox_events e LEFT JOIN audit_events a ON a.id = e.id "+
		"WHERE e.scope = $1 AND e.sequence > $2 AND e.sequence <= $3 "+
		"AND (a.resource_type IS NULL OR a.resource_type <> 'github_pull')", workspaceID, after, latest).
		Scan(&others); err != nil {
		return err
	}
	events.GithubOnly = len(events.GithubPulls) > 0 && others == 0
	// LEFT JOIN: an event without its audit row counts as "not a view change".
	var workspace, profile, views int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(CASE WHEN a.resource_type IN ('workspace', 'membership') "+
		"THEN 1 ELSE 0 END), 0), "+
		"COALESCE(MAX(CASE WHEN a.resource_type = 'user' THEN 1 ELSE 0 END), 0), "+
		"COALESCE(MIN(CASE WHEN a.resource_type = 'saved_view' THEN 1 ELSE 0 END), 0) "+
		"FROM outbox_events e LEFT JOIN audit_events a ON a.id = e.id "+
		"WHERE e.scope = $1 AND e.sequence > $2 AND e.sequence <= $3", workspaceID, after, latest).
		Scan(&workspace, &profile, &views); err != nil {
		return err
	}
	events.WorkspacesChanged, events.ProfileChanged, events.ViewsOnly = workspace != 0, profile != 0, views != 0
	return nil
}

// VisiblePulls gives the pull requests (owner/repo#n) of repositories connected to a
// project that the session's user sees. The others stay hidden: a private project's repository and pull request
// numbers are not for every member of the workspace.
func VisiblePulls(ctx context.Context, database *db.Database, workspaceID, sessionID id.ID, pulls []string) ([]string, error) {
	if len(pulls) == 0 {
		return pulls, nil
	}
	rows, err := database.Pool().QueryContext(ctx, "SELECT DISTINCT lower(c.repository) FROM github_project_connections c "+
		"JOIN projects p ON p.id = c.project_id JOIN sessions s ON s.id = $2 WHERE c.workspace_id = $1 "+
		"AND p.deleted_at IS NULL AND "+access.UserSeesProjectSQL("p.id", "s.user_id"), workspaceID, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var repositories []string
	for rows.Next() {
		var repository string
		if err := rows.Scan(&repository); err != nil {
			return nil, err
		}
		repositories = append(repositories, repository)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	visible := []string{}
	for _, pull := range pulls {
		repository, _, _ := strings.Cut(pull, "#")
		if slices.Contains(repositories, repository) {
			visible = append(visible, pull)
		}
	}
	return visible, nil
}
