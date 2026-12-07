package mailstore

// Send limits (spec §5.8), the numbers of a workspace's tier and the sliding windows they apply to.
//
// The limits and the pause cover only mail through a shared route: an instance route (the default route of every
// workspace without its own) or a Direct route (the server's own IP). A workspace's own relay or API provider
// enforces its own limits, so Orbit adds none.
//
// A recipient counts (Bcc included) when its message is released (mail_outbound_recipients.released_at). Release
// inserts those rows, so a message that is `held` and already due but not yet released has no rows: the gate
// counts the recipients of such a message from its draft (release_at inside the window, up to now), so two due
// messages cannot both pass on the same free room. A message held for later (undo time, scheduled) is not counted
// now; it is checked again when it is released.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	hourMs int64 = 3_600_000
	dayMs        = 24 * hourMs
	weekMs       = 7 * dayMs
	// SendPolicyJob is the recurring job that promotes `new` workspaces (spec §5.8), daily.
	SendPolicyJob = "mail.send_policy"
	// A `new` workspace is promoted when its first release is this old.
	promoteAfterMs = 14 * dayMs
	// Recipients in the last 7 days needed before the rates can pause a workspace.
	pauseMinRecipients int64 = 100
	// Rates are parts per 10,000 of the released recipients (a hundredth of a percent).
	pauseHardBp        int64 = 500
	pauseComplaintBp   int64 = 30
	promoteHardBp      int64 = 200
	promoteComplaintBp int64 = 10
	adminListMax       int64 = 500
)

// sharedRoute is whether the route in column is shared, as SQL. A message without a route counts as shared.
func sharedRoute(column string) string {
	return "(" + column + " IS NULL OR " + column + " IN (SELECT id FROM mail_send_routes " +
		"WHERE workspace_id IS NULL OR kind = 'direct'))"
}

// routeLimited is whether the limits and the pause cover a message through routeID: it is shared (see the file
// comment), or unknown (nil).
func routeLimited(ctx context.Context, q db.Querier, routeID *id.ID) (bool, error) {
	if routeID == nil {
		return true, nil
	}
	var own string
	err := q.QueryRowContext(ctx, "SELECT id FROM mail_send_routes WHERE id = $1 AND workspace_id IS NOT NULL "+
		"AND kind <> 'direct'", routeID.String()).Scan(&own)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return false, err
}

// paused is whether sending through shared routes is paused for the workspace.
func paused(ctx context.Context, q db.Querier, workspaceID id.ID) (bool, error) {
	var at sql.NullInt64
	err := q.QueryRowContext(ctx, "SELECT paused_at FROM mail_send_policies WHERE workspace_id = $1",
		workspaceID.String()).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return at.Valid, err
}

// SendPolicyKind is mail.send_policy: one run at a time on the cluster.
func SendPolicyKind() jobs.JobKind {
	return jobs.NewJobKind(SendPolicyJob).WithConcurrencyLimit(1)
}

// defaultTier is the tier a workspace without a policy row has: `new` on Orbit Cloud, else `unlimited`.
func defaultTier(cloud bool) string {
	if cloud {
		return "new"
	}
	return "unlimited"
}

// SendTier is a send tier (spec §5.8).
type SendTier string

const (
	SendTierNew       SendTier = "new"
	SendTierStandard  SendTier = "standard"
	SendTierCustom    SendTier = "custom"
	SendTierUnlimited SendTier = "unlimited"
)

func (t SendTier) AsStr() string { return string(t) }

// ParseSendTier parses a SendTier name.
func ParseSendTier(value string) (SendTier, bool) {
	switch SendTier(value) {
	case SendTierNew, SendTierStandard, SendTierCustom, SendTierUnlimited:
		return SendTier(value), true
	}
	return "", false
}

// UnmarshalJSON accepts only the four tiers.
func (t *SendTier) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	tier, ok := ParseSendTier(value)
	if !ok {
		return fmt.Errorf("unknown variant `%s`", value)
	}
	*t = tier
	return nil
}

// SendPolicyView is a workspace's send policy with its use and rates (the last 7 days for the rates).
type SendPolicyView struct {
	WorkspaceID   id.ID
	WorkspaceName string
	Tier          SendTier
	// Limits is nil on the `unlimited` tier.
	Limits *Limits
	// UseHour and UseDay are the recipients released by the workspace through shared routes in the last hour and
	// day.
	UseHour int64
	UseDay  int64
	// Percent of the recipients released in 7 days that bounced hard / complained.
	HardBounceRate7d float64
	ComplaintRate7d  float64
	// Recipients released in 7 days.
	Recipients7d   int64
	PausedAt       *timestamp.Millis
	PauseReason    *string
	FirstReleaseAt *timestamp.Millis
	// The workspace's domains that send through a shared route: the limits cover only these.
	SharedDomains int64
}

// rates is the hard bounces and complaints among the recipients released through a shared route in the 7 days up
// to now: (recipients, hard bounces, complaints). A complaint is a recipient a provider reported a complaint about
// (complained_at) in the window, also when its address was on the suppression list already. After a resume
// (mail_send_policies.resumed_at) only recipients released after it count, so the bounces that paused the
// workspace cannot pause it again at once. Vacation replies (mail_outbound.automatic) never count.
func rates(ctx context.Context, q db.Querier, workspaceID id.ID, now int64) (int64, int64, int64, error) {
	var resumed sql.NullInt64
	err := q.QueryRowContext(ctx, "SELECT resumed_at FROM mail_send_policies WHERE workspace_id = $1",
		workspaceID.String()).Scan(&resumed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, 0, 0, err
	}
	since := now - weekMs
	if resumed.Valid {
		since = max(since, resumed.Int64)
	}
	shared := sharedRoute("o.route_id")
	var total, hard int64
	if err := q.QueryRowContext(ctx, "SELECT COUNT(*) AS total, "+
		"CAST(COALESCE(SUM(CASE WHEN r.bounce_kind = 'hard' THEN 1 ELSE 0 END), 0) AS BIGINT) AS hard "+
		"FROM mail_outbound_recipients r JOIN mail_outbound o ON o.id = r.outbound_id "+
		"WHERE r.workspace_id = $1 AND o.automatic = 0 AND r.released_at > $2 "+
		"AND r.released_at <= $3 AND "+shared, workspaceID.String(), since, now).Scan(&total, &hard); err != nil {
		return 0, 0, 0, err
	}
	query := "SELECT COUNT(*) FROM mail_outbound_recipients r " +
		"JOIN mail_outbound o ON o.id = r.outbound_id WHERE r.workspace_id = $1 " +
		"AND o.automatic = 0 AND r.complained_at > $2 AND r.complained_at <= $3 AND " + shared
	args := []any{workspaceID.String(), now - weekMs, now}
	if resumed.Valid {
		query += " AND r.released_at > $4"
		args = append(args, resumed.Int64)
	}
	var complaints int64
	if err := q.QueryRowContext(ctx, query, args...).Scan(&complaints); err != nil {
		return 0, 0, 0, err
	}
	return total, hard, complaints, nil
}

func percent(part, total int64) float64 {
	if total == 0 {
		return 0
	}
	return float64(part) * 100 / float64(total)
}

// Limits is the numbers of one tier.
type Limits struct {
	PerUserHour   int64 `json:"per_user_hour"`
	PerUserDay    int64 `json:"per_user_day"`
	PerWsHour     int64 `json:"per_ws_hour"`
	PerWsDay      int64 `json:"per_ws_day"`
	MaxRecipients int64 `json:"max_recipients"`
}

var (
	LimitsNew      = Limits{PerUserHour: 30, PerUserDay: 100, PerWsHour: 60, PerWsDay: 200, MaxRecipients: 50}
	LimitsStandard = Limits{PerUserHour: 500, PerUserDay: 2_000, PerWsHour: 2_000, PerWsDay: 10_000,
		MaxRecipients: 100}
)

// UnmarshalJSON reads strictly: every field is required, not null, and no other field
// is allowed.
func (l *Limits) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if fields == nil {
		return errors.New("invalid type: null, expected struct Limits")
	}
	targets := map[string]*int64{"per_user_hour": &l.PerUserHour, "per_user_day": &l.PerUserDay,
		"per_ws_hour": &l.PerWsHour, "per_ws_day": &l.PerWsDay, "max_recipients": &l.MaxRecipients}
	for name := range fields {
		if _, ok := targets[name]; !ok {
			return fmt.Errorf("unknown field `%s`", name)
		}
	}
	for name, target := range targets {
		raw, ok := fields[name]
		if !ok {
			return fmt.Errorf("missing field `%s`", name)
		}
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return fmt.Errorf("invalid type: null for `%s`", name)
		}
		if err := json.Unmarshal(raw, target); err != nil {
			return err
		}
	}
	return nil
}

// limitsMetadata is a Limits as a JSON object with sorted keys.
func limitsMetadata(l *Limits) any {
	if l == nil {
		return nil
	}
	return map[string]any{"per_user_hour": l.PerUserHour, "per_user_day": l.PerUserDay,
		"per_ws_hour": l.PerWsHour, "per_ws_day": l.PerWsDay, "max_recipients": l.MaxRecipients}
}

func (l Limits) valid() bool {
	for _, number := range []int64{l.PerUserHour, l.PerUserDay, l.PerWsHour, l.PerWsDay, l.MaxRecipients} {
		if number < 1 || number > 10_000_000 {
			return false
		}
	}
	return true
}

// tiers is the stored mail_send_tiers (unknown fields are allowed, each tier is optional).
type tiers struct {
	New      *Limits `json:"new"`
	Standard *Limits `json:"standard"`
}

// parseTiers decodes the tiers JSON; ok false for text that does not decode.
func parseTiers(text string) (tiers, bool) {
	var parsed tiers
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		return tiers{}, false
	}
	return parsed, true
}

// TierLimits is the instance's numbers of the `new` and `standard` tiers.
type TierLimits struct {
	New      Limits `json:"new"`
	Standard Limits `json:"standard"`
}

// SendTiers is the instance's tier defaults (root user).
func (s *Store) SendTiers(ctx context.Context) (TierLimits, error) {
	var stored sql.NullString
	err := s.database.Pool().QueryRowContext(ctx, "SELECT mail_send_tiers FROM instance_settings WHERE id = 1").
		Scan(&stored)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return TierLimits{}, err
	}
	result := TierLimits{New: LimitsNew, Standard: LimitsStandard}
	if stored.Valid {
		if parsed, ok := parseTiers(stored.String); ok {
			if parsed.New != nil {
				result.New = *parsed.New
			}
			if parsed.Standard != nil {
				result.Standard = *parsed.Standard
			}
		}
	}
	return result, nil
}

// SetSendTiers sets the instance's tier defaults (root user); every number is 1 to 10,000,000.
func (s *Store) SetSendTiers(ctx context.Context, actorID id.ID, limits TierLimits, requestID string) (TierLimits, error) {
	if !limits.New.valid() || !limits.Standard.valid() {
		return TierLimits{}, Invalid("tiers")
	}
	text, err := jsonx.Marshal(limits)
	if err != nil {
		return TierLimits{}, Invalid("tiers")
	}
	now, err := s.databaseNow(ctx)
	if err != nil {
		return TierLimits{}, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return TierLimits{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET mail_send_tiers = $1, updated_at = $2 WHERE id = 1",
		string(text), now.Int64()); err != nil {
		return TierLimits{}, err
	}
	if err := audit.RecordGlobal(ctx, tx, audit.Entry{ActorID: &actorID, Action: "instance.mail_send_tiers_updated",
		Outcome: audit.Success, ResourceType: "mail_send_tiers", RequestID: requestID,
		Metadata: map[string]any{"new": limitsMetadata(&limits.New), "standard": limitsMetadata(&limits.Standard)},
		Now:      now}); err != nil {
		return TierLimits{}, err
	}
	if err := tx.Commit(); err != nil {
		return TierLimits{}, err
	}
	return limits, nil
}

// loadLimits is the limits of the workspace: its tier's numbers from the instance settings, its own when the tier
// is `custom`, or nil when the tier is `unlimited`. A workspace without a policy row is `new` on Orbit Cloud
// (cloud), else `unlimited`. Numbers that cannot be read fail closed to the `new` tier.
func loadLimits(ctx context.Context, q db.Querier, workspaceID id.ID, cloud bool) (*Limits, error) {
	var tier string
	var custom sql.NullString
	err := q.QueryRowContext(ctx, "SELECT tier, custom_limits FROM mail_send_policies WHERE workspace_id = $1",
		workspaceID.String()).Scan(&tier, &custom)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		tier = defaultTier(cloud)
	case err != nil:
		return nil, err
	}
	if tier == "unlimited" {
		return nil, nil
	}
	if tier == "custom" {
		var limits Limits
		if !custom.Valid || json.Unmarshal([]byte(custom.String), &limits) != nil {
			slog.Warn("custom mail send limits are missing or malformed", "workspace_id", workspaceID.String())
			limits = LimitsNew
		}
		return &limits, nil
	}
	var stored sql.NullString
	err = q.QueryRowContext(ctx, "SELECT mail_send_tiers FROM instance_settings WHERE id = 1").Scan(&stored)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	parsed, ok := tiers{}, false
	if stored.Valid {
		parsed, ok = parseTiers(stored.String)
	}
	if !ok {
		slog.Warn("mail_send_tiers is missing or malformed")
		limits := LimitsNew
		return &limits, nil
	}
	limits := LimitsNew
	if tier == "new" {
		if parsed.New != nil {
			limits = *parsed.New
		}
	} else if parsed.Standard != nil {
		limits = *parsed.Standard
	}
	return &limits, nil
}

// windowEntry is (time, recipients) of one released recipient or one due held message.
type windowEntry struct{ at, n int64 }

// dueHeld is the recipients of due, unreleased messages in the window (they have no recipient rows yet), counted
// like Send: distinct normalized addresses of each message.
func dueHeld(ctx context.Context, tx *sql.Tx, workspaceID id.ID, membershipID *id.ID, since, now int64,
	exclude *id.ID) ([]windowEntry, error) {
	due := db.NewSqlBuilder("SELECT o.release_at, d.to_addrs, d.cc_addrs, d.bcc_addrs FROM mail_outbound o " +
		"JOIN mail_drafts d ON d.id = o.draft_id WHERE o.status = 'held' AND o.release_at > ")
	due.PushBind(since)
	due.Push(" AND o.release_at <= ")
	due.PushBind(now)
	due.Push(" AND o.workspace_id = ")
	due.PushBind(workspaceID.String())
	due.Push(" AND ")
	due.Push(sharedRoute("o.route_id"))
	if membershipID != nil {
		due.Push(" AND o.membership_id = ")
		due.PushBind(membershipID.String())
	}
	if exclude != nil {
		due.Push(" AND o.id <> ")
		due.PushBind(exclude.String())
	}
	rows, err := tx.QueryContext(ctx, due.SQL(), due.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []windowEntry{}
	for rows.Next() {
		var releaseAt int64
		var columns [3]string
		if err := rows.Scan(&releaseAt, &columns[0], &columns[1], &columns[2]); err != nil {
			return nil, err
		}
		distinct := map[string]struct{}{}
		for _, column := range columns {
			var addresses []string
			if json.Unmarshal([]byte(column), &addresses) != nil {
				addresses = nil
			}
			for _, address := range addresses {
				if normalized, err := mail.NormalizeAddress(strings.TrimSpace(address)); err == nil {
					distinct[normalized.String()] = struct{}{}
				} else {
					distinct[address] = struct{}{}
				}
			}
		}
		list = append(list, windowEntry{at: releaseAt, n: int64(len(distinct))})
	}
	return list, rows.Err()
}

// releasedFilter is the filter of the recipients of a scope released through a shared route in a window, without
// those of exclude.
func releasedFilter(head string, workspaceID id.ID, membershipID *id.ID, since, now int64,
	exclude *id.ID) *db.SqlBuilder {
	sql := db.NewSqlBuilder(head)
	sql.PushBind(since)
	sql.Push(" AND released_at <= ")
	sql.PushBind(now)
	sql.Push(" AND workspace_id = ")
	sql.PushBind(workspaceID.String())
	sql.Push(" AND outbound_id IN (SELECT o.id FROM mail_outbound o WHERE ")
	sql.Push(sharedRoute("o.route_id"))
	sql.Push(")")
	if membershipID != nil {
		sql.Push(" AND membership_id = ")
		sql.PushBind(membershipID.String())
	}
	if exclude != nil {
		sql.Push(" AND outbound_id <> ")
		sql.PushBind(exclude.String())
	}
	return sql
}

// scopeAllows is the first time count more recipients fit in one window of one scope: nil when they fit now. The
// count is aggregated in SQL; the individual times are only read when the window is over its limit.
func scopeAllows(ctx context.Context, tx *sql.Tx, workspaceID id.ID, membershipID *id.ID, window, limit, count,
	now int64, exclude *id.ID) (*int64, error) {
	since := now - window
	held, err := dueHeld(ctx, tx, workspaceID, membershipID, since, now, exclude)
	if err != nil {
		return nil, err
	}
	counted := releasedFilter("SELECT COUNT(*) AS n FROM mail_outbound_recipients WHERE released_at > ",
		workspaceID, membershipID, since, now, exclude)
	var released int64
	if err := tx.QueryRowContext(ctx, counted.SQL(), counted.Args()...).Scan(&released); err != nil {
		return nil, err
	}
	used := released
	for _, entry := range held {
		used += entry.n
	}
	if used == 0 || used+count <= limit {
		return nil, nil
	}
	list := held
	times := releasedFilter("SELECT released_at FROM mail_outbound_recipients WHERE released_at > ",
		workspaceID, membershipID, since, now, exclude)
	rows, err := tx.QueryContext(ctx, times.SQL(), times.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var at int64
		if err := rows.Scan(&at); err != nil {
			return nil, err
		}
		list = append(list, windowEntry{at: at, n: 1})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].at != list[j].at {
			return list[i].at < list[j].at
		}
		return list[i].n < list[j].n
	})
	return nextOK(list, now, window, limit, count), nil
}

// nextOK is when count more recipients fit under limit in a window of window ms: nil now, else the time the
// oldest entries leave the window. A window that holds nothing allows any message, else one bigger than the limit
// would never go.
func nextOK(list []windowEntry, now, window, limit, count int64) *int64 {
	var inside []windowEntry
	var used int64
	for _, entry := range list {
		if entry.at > now-window {
			inside = append(inside, entry)
			used += entry.n
		}
	}
	if used == 0 || used+count <= limit {
		return nil
	}
	remaining := used
	for _, entry := range inside {
		remaining -= entry.n
		if remaining == 0 || remaining+count <= limit {
			at := entry.at + window
			return &at
		}
	}
	return nil
}

// LimitsFor is the limits that apply to the workspace: nil when it has none.
func (s *Store) LimitsFor(ctx context.Context, workspaceID id.ID) (*Limits, error) {
	return loadLimits(ctx, s.database.Pool(), workspaceID, s.cloud)
}

// WindowAllows is whether count more recipients fit in the hour and day windows of the member and of the workspace
// at now: nil when they do, else the first time they would (the latest of the four windows). exclude is the
// outbound row being checked: neither its draft (a held, due row) nor its own recipient rows (a released row that
// delivery checks) count. Without a member (nil: the author left the workspace) only the workspace's windows apply.
func (s *Store) WindowAllows(ctx context.Context, tx *sql.Tx, workspaceID id.ID, membershipID *id.ID, count int64,
	now timestamp.Millis, exclude *id.ID) (*timestamp.Millis, error) {
	limits, err := loadLimits(ctx, tx, workspaceID, s.cloud)
	if err != nil || limits == nil {
		return nil, err
	}
	nowMs := now.Int64()
	var later *int64
	for _, window := range []struct {
		member        bool
		window, limit int64
	}{
		{true, hourMs, limits.PerUserHour},
		{true, dayMs, limits.PerUserDay},
		{false, hourMs, limits.PerWsHour},
		{false, dayMs, limits.PerWsDay},
	} {
		var scope *id.ID
		if window.member {
			if membershipID == nil {
				continue
			}
			scope = membershipID
		}
		next, err := scopeAllows(ctx, tx, workspaceID, scope, window.window, window.limit, count, nowMs, exclude)
		if err != nil {
			return nil, err
		}
		if next != nil && (later == nil || *next > *later) {
			later = next
		}
	}
	if later == nil {
		return nil, nil
	}
	at := timestamp.Millis(*later)
	return &at, nil
}

// formatPercent formats a float with N decimals.
func formatPercent(value float64, decimals int) string {
	if math.IsNaN(value) {
		return "NaN"
	}
	return fmt.Sprintf("%.*f", decimals, value)
}

// CheckPause runs after a hard bounce or a complaint, in the same transaction: it pauses the workspace's sending
// when it has at least 100 recipients released in the last 7 days and more than 5 % of them bounced hard or more
// than 0.3 % complained (spec §5.8). A new Send is then refused (sending_paused) and released messages wait with
// `paused`. Returns whether it paused the workspace now. A workspace without a policy row gets one (default tier)
// first.
func (s *Store) CheckPause(ctx context.Context, tx *sql.Tx, workspaceID id.ID, now timestamp.Millis) (bool, error) {
	nowMs := now.Int64()
	total, hard, complaints, err := rates(ctx, tx, workspaceID, nowMs)
	if err != nil {
		return false, err
	}
	if total < pauseMinRecipients {
		return false, nil
	}
	var reason string
	switch {
	case hard*10_000 > pauseHardBp*total:
		reason = fmt.Sprintf("Hard bounces: %d of %d recipients in 7 days (%s %%, the limit is 5 %%).", hard, total,
			formatPercent(percent(hard, total), 1))
	case complaints*10_000 > pauseComplaintBp*total:
		reason = fmt.Sprintf("Complaints: %d of %d recipients in 7 days (%s %%, the limit is 0.3 %%).", complaints,
			total, formatPercent(percent(complaints, total), 2))
	default:
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_send_policies (workspace_id, tier, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $3) ON CONFLICT (workspace_id) DO NOTHING",
		workspaceID.String(), defaultTier(s.cloud), nowMs); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, "UPDATE mail_send_policies SET paused_at = $1, pause_reason = $2, "+
		"resumed_by = NULL, first_paused_at = COALESCE(first_paused_at, $1), updated_at = $1 "+
		"WHERE workspace_id = $3 AND paused_at IS NULL", nowMs, reason, workspaceID.String())
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

// RunSendPolicy is mail.send_policy: it moves a `new` workspace to `standard` when its first release is at least
// 14 days old, it was never paused (first_paused_at stays after a resume), and over the last 7 days its hard
// bounce rate is under 2 % and its complaint rate under 0.1 %. Returns how many were promoted.
func (s *Store) RunSendPolicy(ctx context.Context, now timestamp.Millis) (uint64, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT workspace_id FROM mail_send_policies WHERE tier = 'new' "+
		"AND first_release_at IS NOT NULL AND first_release_at <= $1 "+
		"AND first_paused_at IS NULL AND paused_at IS NULL AND pause_reason IS NULL ORDER BY workspace_id",
		now.Int64()-promoteAfterMs)
	if err != nil {
		return 0, err
	}
	ids, err := scanStrings(rows)
	if err != nil {
		return 0, err
	}
	var promoted uint64
	for _, raw := range ids {
		workspaceID, err := parseID(raw)
		if err != nil {
			return 0, err
		}
		total, hard, complaints, err := rates(ctx, tx, workspaceID, now.Int64())
		if err != nil {
			return 0, err
		}
		clean := total == 0 || (hard*10_000 < promoteHardBp*total && complaints*10_000 < promoteComplaintBp*total)
		if !clean {
			continue
		}
		result, err := tx.ExecContext(ctx, "UPDATE mail_send_policies SET tier = 'standard', updated_at = $1 "+
			"WHERE workspace_id = $2 AND tier = 'new'", now.Int64(), workspaceID.String())
		if err != nil {
			return 0, err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		promoted += uint64(changed)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return promoted, nil
}

func (s *Store) policyView(ctx context.Context, q db.Querier, workspaceID id.ID, now timestamp.Millis) (SendPolicyView, error) {
	var name string
	err := q.QueryRowContext(ctx, "SELECT name FROM workspaces WHERE id = $1 AND deleted_at IS NULL",
		workspaceID.String()).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return SendPolicyView{}, ErrNotFound
	}
	if err != nil {
		return SendPolicyView{}, err
	}
	var tier string
	var pausedAt, firstReleaseAt sql.NullInt64
	var pauseReason sql.NullString
	err = q.QueryRowContext(ctx, "SELECT tier, paused_at, pause_reason, first_release_at FROM mail_send_policies "+
		"WHERE workspace_id = $1", workspaceID.String()).Scan(&tier, &pausedAt, &pauseReason, &firstReleaseAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		tier = defaultTier(s.cloud)
	case err != nil:
		return SendPolicyView{}, err
	}
	limits, err := loadLimits(ctx, q, workspaceID, s.cloud)
	if err != nil {
		return SendPolicyView{}, err
	}
	nowMs := now.Int64()
	shared := sharedRoute("o.route_id")
	var used [2]int64
	for slot, window := range []int64{hourMs, dayMs} {
		if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM mail_outbound_recipients WHERE workspace_id = $1 "+
			"AND released_at > $2 AND released_at <= $3 "+
			"AND outbound_id IN (SELECT o.id FROM mail_outbound o WHERE "+shared+")",
			workspaceID.String(), nowMs-window, nowMs).Scan(&used[slot]); err != nil {
			return SendPolicyView{}, err
		}
	}
	route := sharedRoute("COALESCE(d.send_route_id, " +
		"(SELECT s.mail_send_route_id FROM instance_settings s WHERE s.id = 1))")
	var sharedDomains int64
	if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM mail_domains d WHERE d.workspace_id = $1 AND "+route,
		workspaceID.String()).Scan(&sharedDomains); err != nil {
		return SendPolicyView{}, err
	}
	total, hard, complaints, err := rates(ctx, q, workspaceID, nowMs)
	if err != nil {
		return SendPolicyView{}, err
	}
	parsedTier, ok := ParseSendTier(tier)
	if !ok {
		parsedTier = SendTierNew
	}
	view := SendPolicyView{WorkspaceID: workspaceID, WorkspaceName: name, Tier: parsedTier, Limits: limits,
		UseHour: used[0], UseDay: used[1], HardBounceRate7d: percent(hard, total),
		ComplaintRate7d: percent(complaints, total), Recipients7d: total, PausedAt: millisPtr(pausedAt),
		FirstReleaseAt: millisPtr(firstReleaseAt), SharedDomains: sharedDomains}
	if pausedAt.Valid && pauseReason.Valid {
		reason := pauseReason.String
		view.PauseReason = &reason
	}
	return view, nil
}

// WorkspaceSendPolicy is the workspace's policy with its use and rates (owners and admins).
func (s *Store) WorkspaceSendPolicy(ctx context.Context, workspaceID, actorID id.ID, now timestamp.Millis) (SendPolicyView, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return SendPolicyView{}, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return SendPolicyView{}, err
	}
	view, err := s.policyView(ctx, tx, workspaceID, now)
	if err != nil {
		return SendPolicyView{}, err
	}
	return view, tx.Commit()
}

// SendPolicy is the policy of any workspace (instance admins, checked by the caller).
func (s *Store) SendPolicy(ctx context.Context, workspaceID id.ID, now timestamp.Millis) (SendPolicyView, error) {
	return s.policyView(ctx, s.database.Pool(), workspaceID, now)
}

// ListSendPolicies is the policies of all workspaces, paused ones first (instance admins), up to 500.
func (s *Store) ListSendPolicies(ctx context.Context, now timestamp.Millis) ([]SendPolicyView, error) {
	rows, err := s.database.Pool().QueryContext(ctx, "SELECT w.id FROM workspaces w "+
		"LEFT JOIN mail_send_policies p ON p.workspace_id = w.id WHERE w.deleted_at IS NULL "+
		"ORDER BY CASE WHEN p.paused_at IS NULL THEN 1 ELSE 0 END, w.name, w.id LIMIT $1", adminListMax)
	if err != nil {
		return nil, err
	}
	ids, err := scanStrings(rows)
	if err != nil {
		return nil, err
	}
	list := make([]SendPolicyView, 0, len(ids))
	for _, raw := range ids {
		workspaceID, err := parseID(raw)
		if err != nil {
			return nil, err
		}
		view, err := s.policyView(ctx, s.database.Pool(), workspaceID, now)
		if err != nil {
			return nil, err
		}
		list = append(list, view)
	}
	return list, nil
}

// SetSendPolicy sets the workspace's tier (instance admins). `custom` needs custom limits (all numbers at least 1);
// the other tiers drop them. `unlimited` removes every limit. Makes the policy row when there is none.
func (s *Store) SetSendPolicy(ctx context.Context, workspaceID, actorID id.ID, tier SendTier, custom *Limits,
	requestID string, now timestamp.Millis) (SendPolicyView, error) {
	var customJSON *string
	if tier == SendTierCustom {
		if custom == nil || !custom.valid() {
			return SendPolicyView{}, Invalid("custom_limits")
		}
		text, err := jsonx.Marshal(custom)
		if err != nil {
			return SendPolicyView{}, Invalid("custom_limits")
		}
		value := string(text)
		customJSON = &value
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return SendPolicyView{}, err
	}
	defer tx.Rollback()
	var exists string
	err = tx.QueryRowContext(ctx, "SELECT id FROM workspaces WHERE id = $1 AND deleted_at IS NULL",
		workspaceID.String()).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return SendPolicyView{}, ErrNotFound
	}
	if err != nil {
		return SendPolicyView{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_send_policies (workspace_id, tier, custom_limits, created_at, "+
		"updated_at) VALUES ($1, $2, $3, $4, $4) ON CONFLICT (workspace_id) DO UPDATE SET "+
		"tier = $2, custom_limits = $3, updated_at = $4",
		workspaceID.String(), tier.AsStr(), customJSON, now.Int64()); err != nil {
		return SendPolicyView{}, err
	}
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID,
		Action: "instance.mail_send_policy_updated", Outcome: audit.Success, ResourceType: "mail_send_policy",
		ResourceID: &workspaceID, RequestID: requestID,
		Metadata: map[string]any{"tier": tier.AsStr(), "custom_limits": limitsMetadata(custom)}, Now: now}); err != nil {
		return SendPolicyView{}, err
	}
	view, err := s.policyView(ctx, tx, workspaceID, now)
	if err != nil {
		return SendPolicyView{}, err
	}
	return view, tx.Commit()
}

// ResumeSending resumes a paused workspace (instance admins): it clears the pause and records who did it and when
// (resumed_at: the rates count only recipients released after it). The reason stays, so the workspace is never
// promoted. mail.send_sweep queues the held `paused` messages again. ErrNotFound for a workspace without a policy.
func (s *Store) ResumeSending(ctx context.Context, workspaceID, by id.ID, requestID string, now timestamp.Millis) (SendPolicyView, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return SendPolicyView{}, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE mail_send_policies SET paused_at = NULL, resumed_by = $1, "+
		"resumed_at = $2, updated_at = $2 WHERE workspace_id = $3", by.String(), now.Int64(), workspaceID.String())
	if err != nil {
		return SendPolicyView{}, err
	}
	found, err := result.RowsAffected()
	if err != nil {
		return SendPolicyView{}, err
	}
	if found == 0 {
		return SendPolicyView{}, ErrNotFound
	}
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &by, Action: "instance.mail_sending_resumed",
		Outcome: audit.Success, ResourceType: "mail_send_policy", ResourceID: &workspaceID, RequestID: requestID,
		Metadata: map[string]any{}, Now: now}); err != nil {
		return SendPolicyView{}, err
	}
	view, err := s.policyView(ctx, tx, workspaceID, now)
	if err != nil {
		return SendPolicyView{}, err
	}
	return view, tx.Commit()
}
