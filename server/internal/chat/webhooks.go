package chat

// webhooks.go: incoming webhooks, a secret URL that posts messages into one
// channel as an integration (routes_hooks.go). Only a SHA-256 hash of the secret is stored, so the URL is shown
// once, when the webhook is made or its secret rotated. The channel's creator and the workspace's owners and
// admins manage them; a webhook keeps working when the member who made it leaves.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/linkpreview"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// maxWebhooksPerChannel is the live webhooks in one channel.
	maxWebhooksPerChannel = 10
	botNameMaxChars       = 80
	iconURLMaxChars       = 2048
	// maxDeliveries is the deliveries kept for each webhook.
	maxDeliveries = 20
)

const webhookColumns = "id, conversation_id, name, icon_url, created_by, created_at, rotated_at, last_used_at, " +
	"request_url, events"

type WebhookRecord struct {
	ID             id.ID `json:"id"`
	ConversationID id.ID `json:"conversation_id"`
	// The author name of its messages, unless a message sets `username`.
	Name string `json:"name"`
	// An https image for the avatar of its messages; null for the default one.
	IconURL    *string           `json:"icon_url"`
	CreatedBy  id.ID             `json:"created_by"`
	CreatedAt  timestamp.Millis  `json:"created_at"`
	RotatedAt  *timestamp.Millis `json:"rotated_at"`
	LastUsedAt *timestamp.Millis `json:"last_used_at"`
	// Where clicks on its buttons go; null when its buttons are not interactive.
	RequestURL *string `json:"request_url"`
	// Members' messages in the channel are sent to the request URL, and the webhook's secret can read the
	// channel. Always false without a request URL.
	Events bool `json:"events"`
}

// DeliveryRecord is one click (or event) that Orbit sent to a webhook's request URL.
type DeliveryRecord struct {
	ID       id.ID  `json:"id"`
	ActionID string `json:"action_id"`
	// The HTTP status of the answer; null when there was none.
	Status *int64 `json:"status"`
	// Why there was no good answer: timeout, refused, blocked_address, …
	Error      *string          `json:"error"`
	DurationMs int64            `json:"duration_ms"`
	CreatedAt  timestamp.Millis `json:"created_at"`
}

// WebhookWithSecret is a webhook and the secret of its URL, which no later read returns.
type WebhookWithSecret struct {
	Webhook WebhookRecord
	Secret  string
}

// WebhookInput is the name and icon of a webhook.
type WebhookInput struct {
	Name    string
	IconURL *string
}

// BotSender is the integration a bot message is posted as, and the member who set it up (the message's
// author_id).
type BotSender struct {
	WebhookID id.ID
	CreatedBy id.ID
	Name      string
	IconURL   *string
}

// HookTarget is where a webhook whose secret matched posts.
type HookTarget struct {
	WorkspaceID    id.ID
	ConversationID id.ID
	Sender         BotSender
	// Events are on: the secret may also read the channel.
	Events bool
}

// EventTarget is a webhook that gets the events of a channel, with its decrypted signing secret.
type EventTarget struct {
	WebhookID id.ID
	// The webhook's name: a message that contains @name is an app_mention.
	Name          string
	RequestURL    string
	SigningSecret string
}

func trimSpace(s string) string { return strings.TrimFunc(s, unicode.IsSpace) }

// cleanBotName is a trimmed name of 1 to 80 characters. field names the input in the error.
func cleanBotName(name, field string) (string, error) {
	name = trimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > botNameMaxChars {
		return "", invalid(field)
	}
	return name, nil
}

// cleanIconURL is an absolute https URL: the production CSP loads no plain http images.
func cleanIconURL(url, field string) (string, error) {
	url = trimSpace(url)
	if utf8.RuneCountInString(url) > iconURLMaxChars || !urlSchemeIs(url, "https") {
		return "", invalid(field)
	}
	return url, nil
}

func cleanWebhookInput(input WebhookInput) (WebhookInput, error) {
	name, err := cleanBotName(input.Name, "name")
	if err != nil {
		return input, err
	}
	cleaned := WebhookInput{Name: name}
	if input.IconURL != nil && trimSpace(*input.IconURL) != "" {
		url, err := cleanIconURL(*input.IconURL, "icon_url")
		if err != nil {
			return input, err
		}
		cleaned.IconURL = &url
	}
	return cleaned, nil
}

func newSecret() (string, []byte) {
	secret := identity.GenerateOpaqueToken()
	hash := sha256.Sum256([]byte(secret))
	return secret, hash[:]
}

func scanWebhook(row interface{ Scan(...any) error }) (WebhookRecord, error) {
	var (
		w                     WebhookRecord
		createdAt             int64
		rotatedAt, lastUsedAt *int64
		events                int64
	)
	if err := row.Scan(&w.ID, &w.ConversationID, &w.Name, &w.IconURL, &w.CreatedBy, &createdAt, &rotatedAt,
		&lastUsedAt, &w.RequestURL, &events); err != nil {
		return w, err
	}
	w.CreatedAt = timestamp.FromMillis(createdAt)
	w.RotatedAt, w.LastUsedAt = millisPtr(rotatedAt), millisPtr(lastUsedAt)
	w.Events = events != 0
	return w, nil
}

// cleanRequestURL is a request URL Orbit may send clicks to: https on a public host. development also takes
// http and local hosts, so a receiver on the developer's machine can be tested. The address of a name is checked
// again for each click (the public dialer).
func cleanRequestURL(url string, development bool) (string, error) {
	url = trimSpace(url)
	if utf8.RuneCountInString(url) > 2048 {
		return "", invalid("request_url")
	}
	scheme, host, ip, ok := linkpreview.ParseWebURL(url)
	if !ok {
		return "", invalid("request_url")
	}
	schemeOK := scheme == "https" || development && scheme == "http"
	var public bool
	if ip.IsValid() {
		public = files.IsPublicIP(ip)
	} else {
		name := asciiLower(host)
		public = strings.Contains(name, ".")
		for _, suffix := range []string{".localhost", ".local", ".internal", ".lan", ".home.arpa"} {
			if strings.HasSuffix(name, suffix) {
				public = false
			}
		}
	}
	if !schemeOK || !(public || development) {
		return "", invalid("request_url")
	}
	return url, nil
}

func encryptSigningSecret(key *[32]byte, secret string) ([]byte, error) {
	sealed, err := secretbox.EncryptSecret(key, secret)
	if err != nil {
		return nil, conflict("The signing secret could not be stored.")
	}
	return sealed, nil
}

func decryptSigningSecret(key *[32]byte, stored []byte) (string, error) {
	secret, err := secretbox.DecryptSecret(key, stored)
	if err != nil {
		return "", conflict("The signing secret cannot be read with this server's app key. Rotate it.")
	}
	return secret, nil
}

func loadWebhook(ctx context.Context, q db.Querier, conversationID, webhookID id.ID) (WebhookRecord, error) {
	webhook, err := scanWebhook(q.QueryRowContext(ctx, "SELECT "+webhookColumns+" FROM chat_webhooks "+
		"WHERE id = $1 AND conversation_id = $2 AND revoked_at IS NULL AND NOT EXISTS (SELECT 1 FROM app_incoming WHERE id=$1)", webhookID, conversationID))
	if errors.Is(err, sql.ErrNoRows) {
		return webhook, ErrNotFound
	}
	return webhook, err
}

// manageWebhooks is the caller's access to a channel whose webhooks it manages.
func manageWebhooks(ctx context.Context, q db.Querier, workspaceID, actorID, conversationID id.ID, open bool) (*accessInfo, error) {
	a, err := loadAccess(ctx, q, workspaceID, actorID, conversationID)
	if err != nil {
		return nil, err
	}
	if err := a.requireManage(); err != nil {
		return nil, err
	}
	if open {
		if err := a.requireOpen(); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// ListWebhooks is the live webhooks of a channel, oldest first. Managers of the channel only.
func (s *Store) ListWebhooks(ctx context.Context, workspaceID, actorID, conversationID id.ID) ([]WebhookRecord, error) {
	pool := s.db.Pool()
	a, err := manageWebhooks(ctx, pool, workspaceID, actorID, conversationID, false)
	if err != nil {
		return nil, err
	}
	rows, err := pool.QueryContext(ctx, "SELECT "+webhookColumns+" FROM chat_webhooks "+
		"WHERE conversation_id = $1 AND revoked_at IS NULL AND NOT EXISTS (SELECT 1 FROM app_incoming i WHERE i.id=chat_webhooks.id) ORDER BY created_at, id", a.conversation.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	webhooks := []WebhookRecord{}
	for rows.Next() {
		webhook, err := scanWebhook(rows)
		if err != nil {
			return nil, err
		}
		webhooks = append(webhooks, webhook)
	}
	return webhooks, rows.Err()
}

func (s *Store) CreateWebhook(ctx context.Context, workspaceID, actorID, conversationID id.ID, input WebhookInput) (*WebhookWithSecret, error) {
	input, err := cleanWebhookInput(input)
	if err != nil {
		return nil, err
	}
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := manageWebhooks(ctx, tx, workspaceID, actorID, conversationID, true); err != nil {
		return nil, err
	}
	var live int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM chat_webhooks WHERE conversation_id = $1 AND revoked_at IS NULL",
		conversationID).Scan(&live); err != nil {
		return nil, err
	}
	if live >= maxWebhooksPerChannel {
		return nil, conflict("A channel can have at most 10 incoming webhooks.")
	}
	webhookID := id.New()
	secret, hash := newSecret()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO chat_webhooks (id, workspace_id, conversation_id, name, icon_url, "+
			"secret_hash, created_by, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)",
		webhookID, workspaceID, conversationID, input.Name, input.IconURL, hash, actorID, now); err != nil {
		return nil, err
	}
	webhook, err := loadWebhook(ctx, tx, conversationID, webhookID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &WebhookWithSecret{Webhook: webhook, Secret: secret}, nil
}

// UpdateWebhook renames a webhook or changes its icon. Messages it posted keep their name and icon.
func (s *Store) UpdateWebhook(ctx context.Context, workspaceID, actorID, conversationID, webhookID id.ID, input WebhookInput) (WebhookRecord, error) {
	input, err := cleanWebhookInput(input)
	if err != nil {
		return WebhookRecord{}, err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return WebhookRecord{}, err
	}
	defer tx.Rollback()
	if _, err := manageWebhooks(ctx, tx, workspaceID, actorID, conversationID, true); err != nil {
		return WebhookRecord{}, err
	}
	if _, err := loadWebhook(ctx, tx, conversationID, webhookID); err != nil {
		return WebhookRecord{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE chat_webhooks SET name = $1, icon_url = $2 WHERE id = $3",
		input.Name, input.IconURL, webhookID); err != nil {
		return WebhookRecord{}, err
	}
	webhook, err := loadWebhook(ctx, tx, conversationID, webhookID)
	if err != nil {
		return WebhookRecord{}, err
	}
	return webhook, tx.Commit()
}

// RotateWebhook is a new secret for the same webhook. The old URL stops working at once.
func (s *Store) RotateWebhook(ctx context.Context, workspaceID, actorID, conversationID, webhookID id.ID) (*WebhookWithSecret, error) {
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := manageWebhooks(ctx, tx, workspaceID, actorID, conversationID, true); err != nil {
		return nil, err
	}
	if _, err := loadWebhook(ctx, tx, conversationID, webhookID); err != nil {
		return nil, err
	}
	secret, hash := newSecret()
	if _, err := tx.ExecContext(ctx, "UPDATE chat_webhooks SET secret_hash = $1, rotated_at = $2 WHERE id = $3",
		hash, now, webhookID); err != nil {
		return nil, err
	}
	webhook, err := loadWebhook(ctx, tx, conversationID, webhookID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &WebhookWithSecret{Webhook: webhook, Secret: secret}, nil
}

// SetRequestURL sets where clicks on the webhook's buttons go (nil turns clicks and events off), and whether
// members' messages are sent there too. The first URL makes the signing secret, which stays when the URL changes.
func (s *Store) SetRequestURL(ctx context.Context, workspaceID, actorID, conversationID, webhookID id.ID, url *string,
	eventsOn bool, key *[32]byte, development bool) (WebhookRecord, error) {
	var cleaned *string
	if url != nil && trimSpace(*url) != "" {
		value, err := cleanRequestURL(*url, development)
		if err != nil {
			return WebhookRecord{}, err
		}
		cleaned = &value
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return WebhookRecord{}, err
	}
	defer tx.Rollback()
	if _, err := manageWebhooks(ctx, tx, workspaceID, actorID, conversationID, false); err != nil {
		return WebhookRecord{}, err
	}
	if _, err := loadWebhook(ctx, tx, conversationID, webhookID); err != nil {
		return WebhookRecord{}, err
	}
	var secret []byte
	if err := tx.QueryRowContext(ctx, "SELECT signing_secret FROM chat_webhooks WHERE id = $1",
		webhookID).Scan(&secret); err != nil {
		return WebhookRecord{}, err
	}
	if secret == nil {
		if secret, err = encryptSigningSecret(key, identity.GenerateOpaqueToken()); err != nil {
			return WebhookRecord{}, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE chat_webhooks SET request_url = $1, signing_secret = $2, events = $3 WHERE id = $4",
		cleaned, secret, db.Flag(cleaned != nil && eventsOn), webhookID); err != nil {
		return WebhookRecord{}, err
	}
	webhook, err := loadWebhook(ctx, tx, conversationID, webhookID)
	if err != nil {
		return WebhookRecord{}, err
	}
	return webhook, tx.Commit()
}

// SigningSecret is the signing secret of a webhook, for its managers. rotate makes a new one first: the
// integration must then check clicks with the new secret.
func (s *Store) SigningSecret(ctx context.Context, workspaceID, actorID, conversationID, webhookID id.ID, key *[32]byte,
	rotate bool) (string, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := manageWebhooks(ctx, tx, workspaceID, actorID, conversationID, false); err != nil {
		return "", err
	}
	if _, err := loadWebhook(ctx, tx, conversationID, webhookID); err != nil {
		return "", err
	}
	var stored []byte
	if err := tx.QueryRowContext(ctx, "SELECT signing_secret FROM chat_webhooks WHERE id = $1",
		webhookID).Scan(&stored); err != nil {
		return "", err
	}
	var secret string
	switch {
	case stored != nil && !rotate:
		if secret, err = decryptSigningSecret(key, stored); err != nil {
			return "", err
		}
	case stored == nil && !rotate:
		return "", conflict("Set a request URL first.")
	default:
		secret = identity.GenerateOpaqueToken()
		sealed, err := encryptSigningSecret(key, secret)
		if err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE chat_webhooks SET signing_secret = $1 WHERE id = $2",
			sealed, webhookID); err != nil {
			return "", err
		}
	}
	return secret, tx.Commit()
}

// ListDeliveries is the newest clicks sent to a webhook, newest first.
func (s *Store) ListDeliveries(ctx context.Context, workspaceID, actorID, conversationID, webhookID id.ID) ([]DeliveryRecord, error) {
	pool := s.db.Pool()
	if _, err := manageWebhooks(ctx, pool, workspaceID, actorID, conversationID, false); err != nil {
		return nil, err
	}
	if _, err := loadWebhook(ctx, pool, conversationID, webhookID); err != nil {
		return nil, err
	}
	rows, err := pool.QueryContext(ctx,
		"SELECT id, action_id, status, error, duration_ms, created_at FROM chat_webhook_deliveries "+
			"WHERE webhook_id = $1 ORDER BY created_at DESC, id DESC LIMIT $2", webhookID, int64(maxDeliveries))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	deliveries := []DeliveryRecord{}
	for rows.Next() {
		var (
			d         DeliveryRecord
			createdAt int64
		)
		if err := rows.Scan(&d.ID, &d.ActionID, &d.Status, &d.Error, &d.DurationMs, &createdAt); err != nil {
			return nil, err
		}
		d.CreatedAt = timestamp.FromMillis(createdAt)
		deliveries = append(deliveries, d)
	}
	return deliveries, rows.Err()
}

// RecordDelivery keeps the result of one click for the webhook's list, and drops the ones past the newest 20.
func (s *Store) RecordDelivery(ctx context.Context, webhookID id.ID, actionID string, status *int64, failure *string,
	durationMs int64) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO chat_webhook_deliveries (id, webhook_id, action_id, status, error, duration_ms, "+
			"created_at) VALUES ($1, $2, $3, $4, $5, $6, $7)",
		id.New(), webhookID, actionID, status, failure, durationMs, timestamp.Now()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM chat_webhook_deliveries WHERE webhook_id = $1 AND id NOT IN "+
			"(SELECT id FROM chat_webhook_deliveries WHERE webhook_id = $1 "+
			"ORDER BY created_at DESC, id DESC LIMIT $2)", webhookID, int64(maxDeliveries)); err != nil {
		return err
	}
	return tx.Commit()
}

// RevokeWebhook deletes a webhook for good. The messages it posted stay.
func (s *Store) RevokeWebhook(ctx context.Context, workspaceID, actorID, conversationID, webhookID id.ID) error {
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := manageWebhooks(ctx, tx, workspaceID, actorID, conversationID, false); err != nil {
		return err
	}
	if _, err := loadWebhook(ctx, tx, conversationID, webhookID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE chat_webhooks SET revoked_at = $1 WHERE id = $2",
		now, webhookID); err != nil {
		return err
	}
	return tx.Commit()
}

// FindWebhook is the live webhook whose id and secret match, in a workspace that is not trashed. nil for an
// unknown id, a wrong secret and a revoked webhook alike.
func (s *Store) FindWebhook(ctx context.Context, webhookID id.ID, secret string) (*HookTarget, error) {
	var (
		target HookTarget
		hash   []byte
		events int64
	)
	err := s.db.Pool().QueryRowContext(ctx,
		"SELECT h.workspace_id, h.conversation_id, h.name, h.icon_url, h.created_by, "+
			"h.secret_hash, h.events FROM chat_webhooks h JOIN workspaces w ON w.id = h.workspace_id "+
			"WHERE h.id = $1 AND h.revoked_at IS NULL AND w.deleted_at IS NULL", webhookID).
		Scan(&target.WorkspaceID, &target.ConversationID, &target.Sender.Name, &target.Sender.IconURL,
			&target.Sender.CreatedBy, &hash, &events)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	supplied := sha256.Sum256([]byte(secret))
	if subtle.ConstantTimeCompare(hash, supplied[:]) != 1 {
		return nil, nil
	}
	target.Sender.WebhookID = webhookID
	target.Events = events != 0
	return &target, nil
}

// DisplayNames is the display names of these users, for integrations that show who wrote a message.
func (s *Store) DisplayNames(ctx context.Context, userIDs []id.ID) (map[id.ID]string, error) {
	names := map[id.ID]string{}
	if len(userIDs) == 0 {
		return names, nil
	}
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT id, display_name FROM users WHERE id "+s.inIDs(1),
		idList(userIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			userID id.ID
			name   string
		)
		if err := rows.Scan(&userID, &name); err != nil {
			return nil, err
		}
		names[userID] = name
	}
	return names, rows.Err()
}

// EventTargets is the live webhooks of a channel that get its events. A webhook whose signing secret this
// server's app key cannot read is left out.
func (s *Store) EventTargets(ctx context.Context, conversationID id.ID, key *[32]byte) ([]EventTarget, error) {
	rows, err := s.db.Pool().QueryContext(ctx,
		"SELECT id, name, request_url, signing_secret FROM chat_webhooks "+
			"WHERE conversation_id = $1 AND revoked_at IS NULL AND events = 1 "+
			"AND request_url IS NOT NULL AND signing_secret IS NOT NULL", conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var targets []EventTarget
	for rows.Next() {
		var (
			target EventTarget
			stored []byte
		)
		if err := rows.Scan(&target.WebhookID, &target.Name, &target.RequestURL, &stored); err != nil {
			return nil, err
		}
		secret, err := decryptSigningSecret(key, stored)
		if err != nil {
			continue
		}
		target.SigningSecret = secret
		targets = append(targets, target)
	}
	return targets, rows.Err()
}
