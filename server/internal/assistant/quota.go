package assistant

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Quota scopes: which limit a quota is.
const (
	QuotaUser      = "user"
	QuotaWorkspace = "workspace"
)

// Quota is how many runs on the instance key the member or the workspace used this UTC month, of its limit.
type Quota struct {
	Used  int64 `json:"used"`
	Limit int64 `json:"limit"`
	// user or workspace.
	Scope    string `json:"scope"`
	ResetsAt int64  `json:"resets_at"`
}

func (q Quota) spent() bool { return q.Used >= q.Limit }

// QuotaError refuses a run past its quota, with the sentence the member reads.
type QuotaError struct{ Quota Quota }

func (e *QuotaError) Error() string {
	resets := time.UnixMilli(e.Quota.ResetsAt).UTC()
	month := resets.AddDate(0, -1, 0).Month()
	messages := fmt.Sprintf("%d assistant messages", e.Quota.Limit)
	if e.Quota.Limit == 1 {
		messages = "1 assistant message"
	}
	if e.Quota.Limit == 0 {
		if e.Quota.Scope == QuotaUser {
			return fmt.Sprintf("You have no assistant messages for %s. Resets on %s 1.", month, resets.Month())
		}
		return fmt.Sprintf("This workspace has no assistant messages for %s. Resets on %s 1.", month, resets.Month())
	}
	if e.Quota.Scope == QuotaUser {
		return fmt.Sprintf("You used your %s for %s. Resets on %s 1.", messages, month, resets.Month())
	}
	return fmt.Sprintf("This workspace used its %s for %s. Resets on %s 1.", messages, month, resets.Month())
}

// month is the UTC calendar month of now: its first and the next month's first millisecond.
func month(now time.Time) (start, next int64) {
	now = now.UTC()
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	return first.UnixMilli(), first.AddDate(0, 1, 0).UnixMilli()
}

// limits are the run limits of ws: the instance's, with an instance admin's override of the workspace limit.
func (s *Settings) limits(ctx context.Context, ws id.ID) (user, workspace, override *int64, err error) {
	_, instance, err := s.instanceRow(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	var saved sql.NullInt64
	err = s.db.Pool().QueryRowContext(ctx, "SELECT runs_per_month_override FROM assistant_workspace_settings WHERE "+
		"workspace_id = $1", ws).Scan(&saved)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil, err
	}
	user, workspace = instance.UserRunsPerMonth, instance.WorkspaceRunsPerMonth
	if saved.Valid {
		override = &saved.Int64
		workspace = override
	}
	return user, workspace, override, nil
}

// Quota is the limit closest to its end for user in ws this month, or nil when none applies: no limit is set, or
// the workspace uses its own key.
func (s *Settings) Quota(ctx context.Context, ws, user id.ID, now time.Time) (*Quota, error) {
	resolved, err := s.Resolve(ctx, ws)
	if err != nil {
		return nil, nil
	}
	limits, err := s.quotaLimits(ctx, ws, resolved.KeySource)
	if err != nil {
		return nil, err
	}
	return limits.quota(ctx, s.db.Pool(), ws, user, now)
}

// quotaLimits are the monthly run limits of a member and of a workspace; nil is no limit.
type quotaLimits struct{ user, workspace *int64 }

// quotaLimits are the limits of runs in ws with a key of keySource: none on the workspace's own key.
func (s *Settings) quotaLimits(ctx context.Context, ws id.ID, keySource string) (quotaLimits, error) {
	if keySource != KeyInstance {
		return quotaLimits{}, nil
	}
	user, workspace, _, err := s.limits(ctx, ws)
	return quotaLimits{user: user, workspace: workspace}, err
}

// quota counts the instance-key runs of this month with q: the limit closest to its end, or nil.
func (l quotaLimits) quota(ctx context.Context, q db.Querier, ws, user id.ID, now time.Time) (*Quota, error) {
	start, next := month(now)
	var closest *Quota
	consider := func(limit *int64, scope, query string, args ...any) error {
		if limit == nil {
			return nil
		}
		got := Quota{Limit: *limit, Scope: scope, ResetsAt: next}
		if err := q.QueryRowContext(ctx, query, args...).Scan(&got.Used); err != nil {
			return err
		}
		if closest == nil || (got.spent() && !closest.spent()) || (got.spent() == closest.spent() && fraction(got) > fraction(*closest)) {
			closest = &got
		}
		return nil
	}
	const runs = "SELECT COUNT(*) FROM assistant_quota_runs WHERE workspace_id = $1 AND key_source = 'instance' AND started_at >= $2"
	if err := consider(l.user, QuotaUser, runs+" AND user_id = $3", ws, start, user); err != nil {
		return nil, err
	}
	if err := consider(l.workspace, QuotaWorkspace, runs, ws, start); err != nil {
		return nil, err
	}
	return closest, nil
}

func fraction(q Quota) float64 {
	if q.Limit == 0 {
		return 1
	}
	return float64(q.Used) / float64(q.Limit)
}

// check refuses a run of user in ws that the limits do not allow. q is the transaction that saves the run, under
// the workspace's write lock: runs that start together are counted one after the other.
func (l quotaLimits) check(ctx context.Context, q db.Querier, ws, user id.ID, now time.Time) error {
	got, err := l.quota(ctx, q, ws, user, now)
	if err != nil {
		return err
	}
	if got != nil && got.spent() {
		return &QuotaError{Quota: *got}
	}
	return nil
}

// SetWorkspaceLimit sets an instance admin's monthly run limit for ws, in place of the instance's workspace limit;
// nil clears it.
func (s *Settings) SetWorkspaceLimit(ctx context.Context, ws id.ID, limit *int64) error {
	if limit != nil && *limit < 0 {
		return invalid("runs_per_month_override", "The limit cannot be negative.")
	}
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO assistant_workspace_settings (workspace_id, runs_per_month_override, "+
		"updated_at) VALUES ($1, $2, $3) ON CONFLICT (workspace_id) DO UPDATE SET runs_per_month_override = $2, updated_at = $3",
		ws, limit, int64(timestamp.Now())); err != nil {
		return err
	}
	return tx.Commit()
}

// MemberUsage is one member's runs and tokens this month.
type MemberUsage struct {
	UserID       id.ID  `json:"user_id"`
	DisplayName  string `json:"display_name"`
	Runs         int64  `json:"runs"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
}

// Usage is Workspace settings → AI's usage this month: every run, whichever key it used, and the limits of runs on
// the instance key.
type Usage struct {
	MonthStart     int64  `json:"month_start"`
	ResetsAt       int64  `json:"resets_at"`
	Runs           int64  `json:"runs"`
	UserLimit      *int64 `json:"user_limit"`
	WorkspaceLimit *int64 `json:"workspace_limit"`
	// An instance admin's limit for this workspace, in place of the instance's.
	Override    *int64        `json:"override"`
	CanOverride bool          `json:"can_override"`
	Members     []MemberUsage `json:"members"`
}

// Usage counts the runs and tokens of ws this UTC month, per member, most runs first.
func (s *Settings) Usage(ctx context.Context, ws id.ID, now time.Time) (Usage, error) {
	start, next := month(now)
	out := Usage{MonthStart: start, ResetsAt: next, Members: []MemberUsage{}}
	var err error
	if out.UserLimit, out.WorkspaceLimit, out.Override, err = s.limits(ctx, ws); err != nil {
		return out, err
	}
	// a deleted account's runs still count, under no name
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT r.user_id, COALESCE(u.display_name, 'Deleted account'), COUNT(*) "+
		"FROM assistant_quota_runs r LEFT JOIN users u ON u.id = r.user_id WHERE r.workspace_id = $1 AND r.started_at >= $2 "+
		"GROUP BY r.user_id, u.display_name ORDER BY COUNT(*) DESC, COALESCE(u.display_name, 'Deleted account')", ws, start)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	at := map[id.ID]int{}
	for rows.Next() {
		var m MemberUsage
		if err := rows.Scan(&m.UserID, &m.DisplayName, &m.Runs); err != nil {
			return out, err
		}
		at[m.UserID] = len(out.Members)
		out.Members = append(out.Members, m)
		out.Runs += m.Runs
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	tokens, err := s.db.Pool().QueryContext(ctx, "SELECT user_id, CAST(SUM(input_tokens) AS BIGINT), "+
		"CAST(SUM(output_tokens) AS BIGINT) FROM assistant_usage WHERE workspace_id = $1 AND created_at >= $2 GROUP BY user_id",
		ws, start)
	if err != nil {
		return out, err
	}
	defer tokens.Close()
	for tokens.Next() {
		var (
			user          id.ID
			input, output int64
		)
		if err := tokens.Scan(&user, &input, &output); err != nil {
			return out, err
		}
		if i, ok := at[user]; ok {
			out.Members[i].InputTokens, out.Members[i].OutputTokens = input, output
		}
	}
	return out, tokens.Err()
}

// WorkspaceLimit is one workspace in Admin → AI: its messages on the instance model this month, and the limit an
// instance admin set for it (nil: the instance's workspace limit).
type WorkspaceLimit struct {
	WorkspaceID          id.ID  `json:"workspace_id"`
	WorkspaceName        string `json:"workspace_name"`
	Used                 int64  `json:"used"`
	RunsPerMonthOverride *int64 `json:"runs_per_month_override"`
}

// maxWorkspaceLimits is the most workspaces WorkspaceLimits lists.
const maxWorkspaceLimits = 500

// WorkspaceLimits is the workspaces of the instance, the busiest on the instance model this month first.
func (s *Settings) WorkspaceLimits(ctx context.Context) ([]WorkspaceLimit, error) {
	start, _ := month(s.now())
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT w.id, w.name, COALESCE(r.used, 0), o.runs_per_month_override "+
		"FROM workspaces w LEFT JOIN (SELECT workspace_id, COUNT(*) AS used FROM assistant_quota_runs WHERE key_source = "+
		"'instance' AND started_at >= $1 GROUP BY workspace_id) r ON r.workspace_id = w.id "+
		"LEFT JOIN assistant_workspace_settings o ON o.workspace_id = w.id WHERE w.deleted_at IS NULL "+
		"ORDER BY COALESCE(r.used, 0) DESC, lower(w.name), w.id LIMIT $2", start, maxWorkspaceLimits)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WorkspaceLimit{}
	for rows.Next() {
		var (
			item     WorkspaceLimit
			override sql.NullInt64
		)
		if err := rows.Scan(&item.WorkspaceID, &item.WorkspaceName, &item.Used, &override); err != nil {
			return nil, err
		}
		if override.Valid {
			item.RunsPerMonthOverride = &override.Int64
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
