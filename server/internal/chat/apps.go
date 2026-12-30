package chat

import (
	"context"
	"database/sql"
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

type appChoice struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Group string `json:"group"`
}
type appEndpoint struct {
	Auth         string            `json:"auth,omitempty" default:""`
	Header       string            `json:"header,omitempty" default:""`
	FilterField  string            `json:"filter_field,omitempty" default:""`
	Description  string            `json:"description_template,omitempty" default:""`
	ID           string            `json:"id"`
	Account      string            `json:"account_id"`
	Channel      string            `json:"channel_id"`
	Status       string            `json:"status_id"`
	Assignee     string            `json:"assignee_id"`
	Mode         string            `json:"mode"`
	Title        string            `json:"title_field"`
	External     string            `json:"id_field"`
	URL          string            `json:"url_field"`
	Filter       string            `json:"event_filter"`
	Enabled      bool              `json:"enabled"`
	LastReceived *timestamp.Millis `json:"last_received_at,omitempty"`
	Sample       string            `json:"sample"`
}
type appCommand struct {
	Action   string      `json:"action"`
	Name     string      `json:"name"`
	Endpoint appEndpoint `json:"endpoint"`
}

func appManager(ctx context.Context, q db.Querier, k call) error {
	if _, err := access.RequirePermission(ctx, q, k.workspaceID, k.actorID, policy.IntegrationsManage); err != nil {
		return forbidden("Only integration managers can configure integrations.")
	}
	return nil
}

// Project and channel choices use the manager's actual access, including private resources.
func (h *routes) listApps(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	ctx, q := c.Context(), h.store.db.Pool()
	if err = appManager(ctx, q, k); err != nil {
		return problem(err)
	}
	result := map[string]any{}
	for _, query := range []struct {
		key, sql string
		args     []any
	}{
		{"accounts", "SELECT id,name,CASE WHEN lower(name)='github' THEN 'Built-in' WHEN disabled_at IS NOT NULL THEN 'Tokens disabled' ELSE 'Integration' END FROM service_accounts WHERE workspace_id=$1 ORDER BY lower(name)", []any{k.workspaceID}},
		{"channels", "SELECT c.id,c.name,c.kind FROM chat_conversations c JOIN chat_members m ON m.conversation_id=c.id WHERE c.workspace_id=$1 AND m.user_id=$2 AND c.archived_at IS NULL AND c.kind IN ('public','private') ORDER BY c.name", []any{k.workspaceID, k.actorID}},
		{"statuses", "SELECT s.id,s.name,p.name FROM task_statuses s JOIN projects p ON p.id=s.project_id WHERE p.workspace_id=$1 AND p.deleted_at IS NULL AND s.category <> 'duplicate' AND " + access.UserSeesProjectSQL("p.id", "$2") + " ORDER BY p.name,s.position", []any{k.workspaceID, k.actorID}},
		{"activity", "SELECT a.hook_id,a.title,a.state || ' · ' || CAST(a.occurrences AS TEXT) || '×' FROM app_alerts a JOIN app_sources w ON w.id=a.hook_id LEFT JOIN chat_members m ON m.conversation_id=w.conversation_id AND m.user_id=$2 WHERE w.workspace_id=$1 AND (m.user_id IS NOT NULL OR (w.conversation_id IS NULL AND w.created_by=$2)) ORDER BY COALESCE(a.last_received_at,a.created_at) DESC LIMIT 50", []any{k.workspaceID, k.actorID}},
		{"companions", "SELECT a.id,u.display_name,u.id FROM service_accounts a JOIN memberships m ON m.id=a.companion_membership_id JOIN users u ON u.id=m.user_id WHERE a.workspace_id=$1 AND m.workspace_id=a.workspace_id AND u.agent=1", []any{k.workspaceID}},
	} {
		rows, err := q.QueryContext(ctx, query.sql, query.args...)
		if err != nil {
			return err
		}
		items := []appChoice{}
		for rows.Next() {
			var item appChoice
			if err = rows.Scan(&item.ID, &item.Name, &item.Group); err != nil {
				rows.Close()
				return err
			}
			items = append(items, item)
		}
		if err = rows.Err(); err != nil {
			return err
		}
		result[query.key] = items
	}
	rows, err := q.QueryContext(ctx, "SELECT i.id,i.settings,i.enabled,COALESCE(i.sample,''),w.last_used_at FROM app_incoming i JOIN app_sources w ON w.id=i.id LEFT JOIN chat_members m ON m.conversation_id=w.conversation_id AND m.user_id=$2 WHERE w.workspace_id=$1 AND (m.user_id IS NOT NULL OR (w.conversation_id IS NULL AND w.created_by=$2)) AND w.revoked_at IS NULL ORDER BY w.created_at", k.workspaceID, k.actorID)
	if err != nil {
		return err
	}
	defer rows.Close()
	incoming := []appEndpoint{}
	for rows.Next() {
		var raw, key, sample string
		var enabled int64
		var last *timestamp.Millis
		if err = rows.Scan(&key, &raw, &enabled, &sample, &last); err != nil {
			return err
		}
		var e appEndpoint
		if err = json.Unmarshal([]byte(raw), &e); err != nil {
			return err
		}
		e.ID = key
		e.Sample = sample
		e.LastReceived = last
		e.Enabled = enabled == 1
		incoming = append(incoming, e)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	result["incoming"] = incoming
	return c.OK(result)
}

func (h *routes) configureApp(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	var body appCommand
	if err = c.DecodeJSON(&body); err != nil {
		return err
	}
	ctx := c.Context()
	tx, err := h.store.db.WorkspaceTransaction(ctx, k.workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = appManager(ctx, tx, k); err != nil {
		return problem(err)
	}
	now := timestamp.Now()
	key := id.New()
	var secret string
	c.W.Header().Set("Cache-Control", "no-store")
	if body.Action == "link" {
		key, err = id.Parse(body.Endpoint.Account)
		if err != nil {
			return httpx.Validation("account_id")
		}
		var membership *id.ID
		if body.Endpoint.Assignee != "" {
			err = tx.QueryRowContext(ctx, "SELECT m.id FROM memberships m JOIN users u ON u.id=m.user_id WHERE m.workspace_id=$1 AND u.id=$2 AND u.agent=1", k.workspaceID, body.Endpoint.Assignee).Scan(&membership)
			if err == sql.ErrNoRows {
				return httpx.Validation("assignee_id")
			}
			if err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, "UPDATE service_accounts SET companion_membership_id=$1 WHERE id=$2 AND workspace_id=$3 AND lower(name)<>'github'", membership, key, k.workspaceID)
		if err != nil {
			return err
		}
		if count, err := res.RowsAffected(); err != nil {
			return err
		} else if count != 1 {
			return problem(ErrNotFound)
		}
	} else if body.Action == "create" {
		name := strings.TrimSpace(body.Name)
		if name == "" || utf8.RuneCountInString(name) > 80 || strings.EqualFold(name, "GitHub") {
			return httpx.Validation("name")
		}
		res, err := tx.ExecContext(ctx, "INSERT INTO service_accounts(id,workspace_id,name,created_by,created_at) SELECT $1,$2,$3,$4,$5 WHERE NOT EXISTS (SELECT 1 FROM users u JOIN memberships m ON m.user_id=u.id WHERE m.workspace_id=$2 AND u.agent=1 AND lower(u.display_name)=lower($3)) ON CONFLICT DO NOTHING", key, k.workspaceID, name, k.actorID, now)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return problem(conflict("An integration with this name already exists."))
		}
	} else {
		key, secret, err = h.configureIncoming(ctx, tx, k, body)
		if err != nil {
			return problem(err)
		}
	}
	if err = audit.Record(ctx, tx, k.workspaceID, audit.Entry{ActorID: &k.actorID, Action: "app." + body.Action, Outcome: audit.Success, ResourceType: "app", ResourceID: &key, RequestID: c.RequestID(), Now: now}); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	return c.OK(map[string]string{"id": key.String(), "secret": secret})
}

func (h *routes) configureIncoming(ctx context.Context, tx *sql.Tx, k call, body appCommand) (id.ID, string, error) {
	e := body.Endpoint
	var key id.ID
	var name string
	var err error
	if body.Action == "incoming" || body.Action == "capture" {
		key = id.New()
		err = tx.QueryRowContext(ctx, "SELECT name FROM service_accounts WHERE workspace_id=$1 AND id=$2 AND lower(name)<>'github'", k.workspaceID, e.Account).Scan(&name)
	} else {
		key, err = id.Parse(e.ID)
		if err != nil {
			return key, "", invalid("id")
		}
		err = tx.QueryRowContext(ctx, "SELECT w.name FROM app_sources w JOIN app_incoming i ON w.id=i.id WHERE w.workspace_id=$1 AND w.id=$2 AND COALESCE(w.conversation_id,'')=$3 AND w.revoked_at IS NULL AND i.service_account_id=$4 AND (w.conversation_id IS NOT NULL OR w.created_by=$5)", k.workspaceID, key, e.Channel, e.Account, k.actorID).Scan(&name)
	}
	if err == sql.ErrNoRows {
		return key, "", ErrNotFound
	}
	if err != nil {
		return key, "", err
	}
	var channel id.ID
	if e.Channel != "" {
		channel, err = id.Parse(e.Channel)
		if err != nil {
			return key, "", invalid("channel_id")
		}
		a, err := manageWebhooks(ctx, tx, k.workspaceID, k.actorID, channel, true)
		if err != nil {
			return key, "", err
		}
		if _, err = a.requireMember(); err != nil {
			return key, "", err
		}
	}
	switch body.Action {
	case "pause", "resume", "listen":
		enabled := int64(1)
		if body.Action == "pause" {
			enabled = 0
		}
		var sample *string
		if body.Action == "listen" {
			s := waitingSample
			sample = &s
		}
		_, err = tx.ExecContext(ctx, "UPDATE app_incoming SET enabled=$1,sample=$2 WHERE id=$3", enabled, sample, key)
		return key, "", err
	case "revoke":
		_, err = tx.ExecContext(ctx, "UPDATE app_incoming SET revoked_at=$1,enabled=0 WHERE id=$2", timestamp.Now(), key)
		if err == nil && e.Channel != "" {
			_, err = tx.ExecContext(ctx, "UPDATE chat_webhooks SET revoked_at=$1 WHERE id=$2", timestamp.Now(), key)
		}
		return key, "", err
	case "mapping":
		var raw string
		if err = tx.QueryRowContext(ctx, "SELECT settings FROM app_incoming WHERE id=$1", key).Scan(&raw); err != nil {
			return key, "", err
		}
		var old appEndpoint
		if err = json.Unmarshal([]byte(raw), &old); err != nil {
			return key, "", err
		}
		if !e.validMapping() {
			return key, "", invalid("mapping")
		}
		old.Title, old.External, old.URL, old.Filter = e.Title, e.External, e.URL, e.Filter
		old.Description, old.FilterField = e.Description, e.FilterField
		encoded, err := json.Marshal(old)
		if err != nil {
			return key, "", err
		}
		_, err = tx.ExecContext(ctx, "UPDATE app_incoming SET settings=$1,sample=NULL WHERE id=$2", string(encoded), key)
		return key, "", err
	case "rotate", "incoming", "capture":
	default:
		return key, "", invalid("action")
	}
	appKey, err := h.appKey()
	if err != nil {
		return key, "", err
	}
	secret, _ := newSecret()
	sealed, err := encryptSigningSecret(appKey, secret)
	if err != nil {
		return key, "", err
	}
	if body.Action == "rotate" {
		_, err = tx.ExecContext(ctx, "UPDATE app_incoming SET signing_key=$1 WHERE id=$2", sealed, key)
		return key, secret, err
	}
	if e.Mode != "notify" && e.Mode != "review" && e.Mode != "automatic" {
		return key, "", invalid("mode")
	}
	if !e.validMapping() {
		return key, "", invalid("mapping")
	}
	if e.Mode != "notify" {
		if _, err = alertTaskInput(ctx, tx, k, e); err != nil {
			return key, "", err
		}
	}
	if e.Channel == "" && e.Mode != "automatic" {
		return key, "", invalid("channel_id")
	}
	if !e.validAuth() {
		return key, "", invalid("auth")
	}
	var chatID *id.ID
	if e.Channel != "" {
		chatID = &key
		var count int
		if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM chat_webhooks WHERE conversation_id=$1 AND revoked_at IS NULL", channel).Scan(&count); err != nil {
			return key, "", err
		}
		if count >= maxWebhooksPerChannel {
			return key, "", conflict("A channel can have at most 10 incoming webhooks.")
		}
		_, hash := newSecret()
		_, err = tx.ExecContext(ctx, "INSERT INTO chat_webhooks(id,workspace_id,conversation_id,name,secret_hash,created_by,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)", key, k.workspaceID, channel, cut(name, 80), hash, k.actorID, timestamp.Now())
		if err != nil {
			return key, "", err
		}
	}
	e.ID = key.String()
	e.Enabled = true
	e.Sample = ""
	e.LastReceived = nil
	raw, err := json.Marshal(e)
	if err != nil {
		return key, "", err
	}
	var sample *string
	if body.Action == "capture" {
		marker := waitingSetup
		sample = &marker
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO app_incoming(id,service_account_id,signing_key,settings,created_by,created_at,chat_id,sample) VALUES($1,$2,$3,$4,$5,$6,$7,$8)", key, e.Account, sealed, string(raw), k.actorID, timestamp.Now(), chatID, sample)
	return key, secret, err
}

var secretHeader = regexp.MustCompile(`(?i)^x-[a-z0-9-]{1,60}$`)

func (e appEndpoint) validAuth() bool {
	switch e.Auth {
	case "", "hmac", "bearer":
		return true
	case "header":
		// Request metadata can be recorded or echoed by Orbit and reverse proxies.
		name := strings.ToLower(e.Header)
		return secretHeader.MatchString(name) && !strings.HasPrefix(name, "x-forwarded-") &&
			name != "x-request-id" && name != "x-real-ip" && name != "x-orbit-contract" && name != "x-correlation-id"
	}
	return false
}

func (e appEndpoint) validMapping() bool {
	return strings.TrimSpace(e.Title) != "" && len(e.Title)+len(e.External)+len(e.URL)+len(e.Filter)+len(e.FilterField) <= 1024 && len(e.Description) <= 4096 && validTemplate(e.Title) && validTemplate(e.Description)
}
