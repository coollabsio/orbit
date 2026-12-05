package mailstore

// Mail providers (provider intake design §3 P2). A provider receives mail for a
// domain and delivers it to Orbit over HTTPS. An instance provider (no workspace) belongs to the root user and
// every workspace may pick it; a workspace provider belongs to one workspace. Secrets are sealed with the app key
// (associated data mail-provider:<id>) and never leave the store except to the public intake route and, once, to
// whoever created them.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// RejectedRetentionMs is how long a rejected delivery stays in the Failed messages list.
const RejectedRetentionMs int64 = 30 * 24 * 60 * 60 * 1000

// ProviderKind is a provider that receives a domain's mail.
type ProviderKind string

const (
	ProviderKindPostshiba  ProviderKind = "postshiba"
	ProviderKindCloudflare ProviderKind = "cloudflare"
	ProviderKindPostmark   ProviderKind = "postmark"
	ProviderKindMailgun    ProviderKind = "mailgun"
	ProviderKindResend     ProviderKind = "resend"
	ProviderKindSes        ProviderKind = "ses"
)

// ParseProviderKind is FromStr for ProviderKind.
func ParseProviderKind(value string) (ProviderKind, bool) {
	switch kind := ProviderKind(value); kind {
	case ProviderKindPostshiba, ProviderKindCloudflare, ProviderKindPostmark, ProviderKindMailgun,
		ProviderKindResend, ProviderKindSes:
		return kind, true
	}
	return "", false
}

// UnmarshalJSON refuses an unknown kind.
func (k *ProviderKind) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	kind, ok := ParseProviderKind(value)
	if !ok {
		return errors.New("unknown variant")
	}
	*k = kind
	return nil
}

func (k ProviderKind) AsStr() string { return string(k) }

// DefaultMxHosts is the MX hosts the provider asks for. Resend has none to suggest: its value is per account.
func (k ProviderKind) DefaultMxHosts(region *string) []string {
	switch k {
	case ProviderKindPostshiba:
		return []string{"inbound.postshiba.com"}
	case ProviderKindCloudflare:
		return []string{"route1.mx.cloudflare.net", "route2.mx.cloudflare.net", "route3.mx.cloudflare.net"}
	case ProviderKindPostmark:
		return []string{"inbound.postmarkapp.com"}
	case ProviderKindMailgun:
		if region != nil && *region == "eu" {
			return []string{"mxa.eu.mailgun.org", "mxb.eu.mailgun.org"}
		}
		return []string{"mxa.mailgun.org", "mxb.mailgun.org"}
	case ProviderKindSes:
		name := "us-east-1"
		if region != nil {
			name = *region
		}
		return []string{"inbound-smtp." + name + ".amazonaws.com"}
	}
	return []string{}
}

// ProviderSecrets is the secrets of one provider (JSON tag "kind"); only the fields of Kind are set: postshiba
// and resend APIKey, WebhookSecret; cloudflare SigningSecret; postmark BasicUser, BasicPassword; mailgun
// SigningKey; ses AccessKeyID, SecretAccessKey. Orbit makes the Cloudflare and Postmark ones itself.
type ProviderSecrets struct {
	Kind            ProviderKind
	APIKey          string
	WebhookSecret   string
	SigningSecret   string
	BasicUser       string
	BasicPassword   string
	SigningKey      string
	AccessKeyID     string
	SecretAccessKey string
}

// fields is every secret of the kind as (name, pointer), in a fixed order.
func (s *ProviderSecrets) fields() []secretField {
	switch s.Kind {
	case ProviderKindPostshiba, ProviderKindResend:
		return []secretField{{"api_key", &s.APIKey}, {"webhook_secret", &s.WebhookSecret}}
	case ProviderKindCloudflare:
		return []secretField{{"signing_secret", &s.SigningSecret}}
	case ProviderKindPostmark:
		return []secretField{{"basic_user", &s.BasicUser}, {"basic_password", &s.BasicPassword}}
	case ProviderKindMailgun:
		return []secretField{{"signing_key", &s.SigningKey}}
	case ProviderKindSes:
		return []secretField{{"access_key_id", &s.AccessKeyID}, {"secret_access_key", &s.SecretAccessKey}}
	}
	return nil
}

func (s ProviderSecrets) MarshalJSON() ([]byte, error) {
	var b strings.Builder
	kind, _ := jsonx.Marshal(string(s.Kind))
	b.WriteString(`{"kind":`)
	b.Write(kind)
	for _, f := range s.fields() {
		value, _ := jsonx.Marshal(*f.value)
		b.WriteString(`,"` + f.name + `":`)
		b.Write(value)
	}
	b.WriteString("}")
	return []byte(b.String()), nil
}

func (s *ProviderSecrets) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var kindText string
	if err := json.Unmarshal(raw["kind"], &kindText); err != nil {
		return errors.New("missing kind")
	}
	kind, ok := ParseProviderKind(kindText)
	if !ok {
		return errors.New("unknown variant")
	}
	out := ProviderSecrets{Kind: kind}
	for _, f := range out.fields() {
		value, ok := raw[f.name]
		if !ok || string(value) == "null" {
			return errors.New("missing field " + f.name)
		}
		if err := json.Unmarshal(value, f.value); err != nil {
			return err
		}
	}
	*s = out
	return nil
}

// NamesSet is the names of the secrets that have a value (what the API shows instead of the values).
func (s ProviderSecrets) NamesSet() []string {
	names := []string{}
	for _, f := range s.fields() {
		if strings.TrimSpace(*f.value) != "" {
			names = append(names, f.name)
		}
	}
	return names
}

// GenerateProviderSecrets makes the secrets Orbit makes for kind (32 random bytes,
// base64url), or nil when the provider gives them.
func GenerateProviderSecrets(kind ProviderKind) *ProviderSecrets {
	switch kind {
	case ProviderKindCloudflare:
		return &ProviderSecrets{Kind: kind, SigningSecret: randomSecret()}
	case ProviderKindPostmark:
		return &ProviderSecrets{Kind: kind, BasicUser: "orbit-" + randomSecret()[:12], BasicPassword: randomSecret()}
	}
	return nil
}

func randomSecret() string {
	var bytes [32]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(bytes[:])
}

// givenComplete: every secret of a given set has a value.
func givenComplete(secrets *ProviderSecrets) bool {
	return len(secrets.NamesSet()) == len(secrets.fields())
}

// ProviderSettings is the settings JSON of a provider (each field may be absent).
type ProviderSettings struct {
	// MxHosts: the domain's MX must point to one of these for the route to work.
	MxHosts []string `json:"mx_hosts"`
	// Region: SES the AWS region; Mailgun eu for the EU region.
	Region *string `json:"region"`
	// Bucket and Prefix: SES, the S3 bucket of the receipt rule and its key prefix.
	Bucket *string `json:"bucket"`
	Prefix *string `json:"prefix"`
	// TopicArn: SES, the SNS topic of the receipt rule. Orbit refuses notifications of any other topic.
	TopicArn *string `json:"topic_arn"`
}

// ParseProviderSettings decodes settings JSON: every field may be absent, mx_hosts may not be null.
func ParseProviderSettings(data []byte) (ProviderSettings, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return ProviderSettings{}, err
	}
	if fields == nil {
		return ProviderSettings{}, errors.New("settings: null")
	}
	if raw, ok := fields["mx_hosts"]; ok && string(raw) == "null" {
		return ProviderSettings{}, errors.New("mx_hosts: null")
	}
	var settings ProviderSettings
	if err := json.Unmarshal(data, &settings); err != nil {
		return ProviderSettings{}, err
	}
	if settings.MxHosts == nil {
		settings.MxHosts = []string{}
	}
	return settings, nil
}

// cleaned trims the settings and lower-cases MX hosts without trailing dots; the provider's
// defaults when empty.
func (p ProviderSettings) cleaned(kind ProviderKind) (ProviderSettings, error) {
	clean := func(value *string) *string {
		if value == nil {
			return nil
		}
		trimmed := strings.TrimSpace(*value)
		if trimmed == "" {
			return nil
		}
		return &trimmed
	}
	p.Region = lowerASCII(clean(p.Region))
	p.Bucket = clean(p.Bucket)
	if p.Prefix = clean(p.Prefix); p.Prefix != nil {
		prefix := strings.Trim(*p.Prefix, "/")
		p.Prefix = &prefix
	}
	p.TopicArn = clean(p.TopicArn)
	hosts := []string{}
	for _, host := range p.MxHosts {
		host = *lowerASCII(&host)
		host = strings.TrimRight(strings.TrimSpace(host), ".")
		if host == "" {
			continue
		}
		normalized, err := mail.NormalizeDomain(host)
		if err != nil {
			return ProviderSettings{}, Invalid("mx_hosts")
		}
		seen := false
		for _, h := range hosts {
			seen = seen || h == normalized
		}
		if !seen {
			hosts = append(hosts, normalized)
		}
	}
	if len(hosts) == 0 {
		hosts = kind.DefaultMxHosts(p.Region)
	}
	p.MxHosts = hosts
	if kind == ProviderKindSes {
		if p.Bucket == nil || p.Region == nil {
			return ProviderSettings{}, Invalid("bucket")
		}
		if p.TopicArn == nil || !strings.HasPrefix(*p.TopicArn, "arn:aws:sns:") {
			return ProviderSettings{}, Invalid("topic_arn")
		}
	}
	return p, nil
}

// ProviderScope is whose providers (and send routes) a call is about: the instance (the route checks that the
// caller is the root user), or one workspace (its owners and admins, and for creating only while the instance
// switch is on).
type ProviderScope struct{ workspace *id.ID }

// ProviderScopeInstance is the scope of an instance provider.
var ProviderScopeInstance = ProviderScope{}

// ProviderScopeWorkspace is the scope of a workspace provider.
func ProviderScopeWorkspace(workspaceID id.ID) ProviderScope {
	return ProviderScope{workspace: &workspaceID}
}

// Workspace is the workspace of the scope; nil for the instance.
func (s ProviderScope) Workspace() *id.ID { return s.workspace }

func (s ProviderScope) IsInstance() bool { return s.workspace == nil }

// NewProvider is a provider to make. Secrets is required for PostShiba, Mailgun, Resend and SES, and ignored for
// Cloudflare and Postmark (Orbit makes them).
type NewProvider struct {
	Kind     ProviderKind
	Name     string
	Secrets  *ProviderSecrets
	Settings ProviderSettings
}

// ProviderChange is a change of a provider. Secrets replaces the secrets (of the same kind); Regenerate makes
// new secrets for a provider whose secrets Orbit makes.
type ProviderChange struct {
	Name       *string
	Secrets    *ProviderSecrets
	Settings   *ProviderSettings
	Regenerate bool
}

// MailProvider is a provider without its secret values.
type MailProvider struct {
	ID             id.ID
	WorkspaceID    *id.ID
	Kind           ProviderKind
	Name           string
	Settings       ProviderSettings
	SecretsSet     []string
	LastReceivedAt *timestamp.Millis
	LastError      *string
	// DomainCount is the domains whose mail arrives through it (of every workspace).
	DomainCount int64
	CreatedAt   timestamp.Millis
	UpdatedAt   timestamp.Millis
}

// CreatedProvider is a created or changed provider, with the secrets Orbit made for it (shown once).
type CreatedProvider struct {
	Provider  MailProvider
	Generated *ProviderSecrets
}

// NewRejection is mail a provider accepted that Orbit could not deliver (no body is kept). WorkspaceID is the
// workspace of the recipient's domain; nil when the domain is not on this instance.
type NewRejection struct {
	WorkspaceID *id.ID
	ProviderID  id.ID
	MailFrom    *string
	Recipient   string
	Reason      RejectReason
}

const providerColumns = "p.id, p.workspace_id, p.kind, p.name, p.secrets, p.settings, " +
	"p.last_received_at, p.last_error, p.created_at, p.updated_at, " +
	"(SELECT COUNT(*) FROM mail_domains d WHERE d.provider_id = p.id) AS domain_count"

// workspaceProviderColumns is providerColumns with the domain count of the workspace $1.
const workspaceProviderColumns = "p.id, p.workspace_id, p.kind, p.name, p.secrets, " +
	"p.settings, p.last_received_at, p.last_error, p.created_at, p.updated_at, " +
	"(SELECT COUNT(*) FROM mail_domains d WHERE d.provider_id = p.id AND d.workspace_id = $1) " +
	"AS domain_count"

// ProviderAAD is the associated data of a provider's sealed secrets.
func ProviderAAD(providerID id.ID) string { return "mail-provider:" + providerID.String() }

func (s *Store) sealProviderSecrets(providerID id.ID, secrets *ProviderSecrets) ([]byte, error) {
	plain, err := json.Marshal(secrets)
	if err != nil {
		return nil, ErrCrypto
	}
	sealed, err := secretbox.Seal(&s.appKey, []byte(ProviderAAD(providerID)), plain)
	if err != nil {
		return nil, ErrCrypto
	}
	return sealed, nil
}

func (s *Store) openProviderSecrets(providerID id.ID, sealed []byte) (ProviderSecrets, error) {
	plain, err := secretbox.Open(&s.appKey, []byte(ProviderAAD(providerID)), sealed)
	if err != nil {
		return ProviderSecrets{}, ErrCrypto
	}
	var secrets ProviderSecrets
	if err := json.Unmarshal(plain, &secrets); err != nil {
		return ProviderSecrets{}, ErrCrypto
	}
	return secrets, nil
}

// scanProvider is the provider and its secrets.
func (s *Store) scanProvider(row interface{ Scan(...any) error }) (MailProvider, ProviderSecrets, error) {
	var provider MailProvider
	var rawID, kind, settings string
	var workspaceID sql.NullString
	var sealed []byte
	var lastReceived sql.NullInt64
	var created, updated int64
	if err := row.Scan(&rawID, &workspaceID, &kind, &provider.Name, &sealed, &settings, &lastReceived,
		&provider.LastError, &created, &updated, &provider.DomainCount); err != nil {
		return MailProvider{}, ProviderSecrets{}, err
	}
	var err error
	if provider.ID, err = parseID(rawID); err != nil {
		return MailProvider{}, ProviderSecrets{}, err
	}
	secrets, err := s.openProviderSecrets(provider.ID, sealed)
	if err != nil {
		return MailProvider{}, ProviderSecrets{}, err
	}
	if provider.WorkspaceID, err = nullID(workspaceID); err != nil {
		return MailProvider{}, ProviderSecrets{}, err
	}
	parsed, ok := ParseProviderKind(kind)
	if !ok {
		return MailProvider{}, ProviderSecrets{}, Invalid("kind")
	}
	provider.Kind = parsed
	if provider.Settings, err = ParseProviderSettings([]byte(settings)); err != nil {
		return MailProvider{}, ProviderSecrets{}, Invalid("settings")
	}
	provider.SecretsSet = secrets.NamesSet()
	provider.LastReceivedAt = millisPtr(lastReceived)
	provider.CreatedAt, provider.UpdatedAt = timestamp.Millis(created), timestamp.Millis(updated)
	return provider, secrets, nil
}

// providerScope checks the caller for scope (owners and admins of the workspace; the instance scope is checked
// by the route).
func providerScope(ctx context.Context, tx *sql.Tx, scope ProviderScope, actorID id.ID) error {
	if workspaceID := scope.Workspace(); workspaceID != nil {
		_, err := manager(ctx, tx, *workspaceID, actorID)
		return err
	}
	return nil
}

func (s *Store) loadProviderInScope(ctx context.Context, tx *sql.Tx, scope ProviderScope,
	providerID id.ID) (MailProvider, ProviderSecrets, error) {
	row := tx.QueryRowContext(ctx, "SELECT "+providerColumns+" FROM mail_providers p "+
		"WHERE p.id = $1 AND p.workspace_id IS NOT DISTINCT FROM $2", providerID, scope.Workspace())
	provider, secrets, err := s.scanProvider(row)
	if errors.Is(err, sql.ErrNoRows) {
		return MailProvider{}, ProviderSecrets{}, ErrNotFound
	}
	return provider, secrets, err
}

func providerSettingsJSON(settings *ProviderSettings) (string, error) {
	data, err := jsonx.Marshal(settings)
	if err != nil {
		return "", Invalid("settings")
	}
	return string(data), nil
}

// CreateProvider makes a provider of scope.
func (s *Store) CreateProvider(ctx context.Context, scope ProviderScope, actorID id.ID, input NewProvider,
	requestID string) (CreatedProvider, error) {
	name, err := cleanName(input.Name)
	if err != nil {
		return CreatedProvider{}, err
	}
	settings, err := input.Settings.cleaned(input.Kind)
	if err != nil {
		return CreatedProvider{}, err
	}
	generated := GenerateProviderSecrets(input.Kind)
	var secrets ProviderSecrets
	switch {
	case generated != nil:
		secrets = *generated
	case input.Secrets != nil && input.Secrets.Kind == input.Kind && givenComplete(input.Secrets):
		secrets = *input.Secrets
	default:
		return CreatedProvider{}, Invalid("secrets")
	}
	now, err := s.databaseNow(ctx)
	if err != nil {
		return CreatedProvider{}, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return CreatedProvider{}, err
	}
	defer tx.Rollback()
	if err := providerScope(ctx, tx, scope, actorID); err != nil {
		return CreatedProvider{}, err
	}
	if !scope.IsInstance() {
		if err := requireWorkspaceProviders(ctx, tx); err != nil {
			return CreatedProvider{}, err
		}
	}
	providerID := id.New()
	sealed, err := s.sealProviderSecrets(providerID, &secrets)
	if err != nil {
		return CreatedProvider{}, err
	}
	settingsJSON, err := providerSettingsJSON(&settings)
	if err != nil {
		return CreatedProvider{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_providers (id, workspace_id, kind, name, secrets, settings, "+
		"created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $7)", providerID, scope.Workspace(),
		string(input.Kind), name, sealed, settingsJSON, int64(now)); err != nil {
		return CreatedProvider{}, err
	}
	if err := scopeAudit(ctx, tx, scope, actorID, "mail.provider_created", "mail_provider", providerID, requestID,
		map[string]any{"kind": string(input.Kind), "name": name}, now); err != nil {
		return CreatedProvider{}, err
	}
	provider, _, err := s.loadProviderInScope(ctx, tx, scope, providerID)
	if err != nil {
		return CreatedProvider{}, err
	}
	return CreatedProvider{Provider: provider, Generated: generated}, tx.Commit()
}

// UpdateProvider changes a provider of scope.
func (s *Store) UpdateProvider(ctx context.Context, scope ProviderScope, actorID, providerID id.ID,
	change ProviderChange, requestID string) (CreatedProvider, error) {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return CreatedProvider{}, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return CreatedProvider{}, err
	}
	defer tx.Rollback()
	if err := providerScope(ctx, tx, scope, actorID); err != nil {
		return CreatedProvider{}, err
	}
	current, currentSecrets, err := s.loadProviderInScope(ctx, tx, scope, providerID)
	if err != nil {
		return CreatedProvider{}, err
	}
	name := current.Name
	if change.Name != nil {
		if name, err = cleanName(*change.Name); err != nil {
			return CreatedProvider{}, err
		}
	}
	settings := current.Settings
	if change.Settings != nil {
		if settings, err = change.Settings.cleaned(current.Kind); err != nil {
			return CreatedProvider{}, err
		}
	}
	var generated *ProviderSecrets
	if change.Regenerate {
		if generated = GenerateProviderSecrets(current.Kind); generated == nil || change.Secrets != nil {
			return CreatedProvider{}, Invalid("regenerate_secrets")
		}
	}
	secrets := currentSecrets
	switch {
	case generated != nil:
		secrets = *generated
	case change.Secrets != nil:
		if change.Secrets.Kind != current.Kind || !givenComplete(change.Secrets) {
			return CreatedProvider{}, Invalid("secrets")
		}
		secrets = *change.Secrets
	}
	settingsJSON, err := providerSettingsJSON(&settings)
	if err != nil {
		return CreatedProvider{}, err
	}
	sealed, err := s.sealProviderSecrets(providerID, &secrets)
	if err != nil {
		return CreatedProvider{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE mail_providers SET name = $1, settings = $2, secrets = $3, "+
		"updated_at = $4 WHERE id = $5", name, settingsJSON, sealed, int64(now), providerID); err != nil {
		return CreatedProvider{}, err
	}
	if err := scopeAudit(ctx, tx, scope, actorID, "mail.provider_updated", "mail_provider", providerID, requestID,
		map[string]any{"name": name, "secrets_regenerated": generated != nil}, now); err != nil {
		return CreatedProvider{}, err
	}
	provider, _, err := s.loadProviderInScope(ctx, tx, scope, providerID)
	if err != nil {
		return CreatedProvider{}, err
	}
	return CreatedProvider{Provider: provider, Generated: generated}, tx.Commit()
}

// DeleteProvider refuses a provider that a domain still uses (Conflict("provider_in_use")).
func (s *Store) DeleteProvider(ctx context.Context, scope ProviderScope, actorID, providerID id.ID,
	requestID string) error {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := providerScope(ctx, tx, scope, actorID); err != nil {
		return err
	}
	provider, _, err := s.loadProviderInScope(ctx, tx, scope, providerID)
	if err != nil {
		return err
	}
	if provider.DomainCount > 0 {
		return Conflict("provider_in_use")
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM mail_providers WHERE id = $1", providerID); err != nil {
		return err
	}
	if err := scopeAudit(ctx, tx, scope, actorID, "mail.provider_deleted", "mail_provider", providerID, requestID,
		map[string]any{"kind": string(provider.Kind), "name": provider.Name}, now); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) queryProviders(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]MailProvider,
	error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	providers := []MailProvider{}
	for rows.Next() {
		provider, _, err := s.scanProvider(rows)
		if err != nil {
			return nil, err
		}
		providers = append(providers, provider)
	}
	return providers, rows.Err()
}

// ListProviders is the providers of scope by name.
func (s *Store) ListProviders(ctx context.Context, scope ProviderScope, actorID id.ID) ([]MailProvider, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := providerScope(ctx, tx, scope, actorID); err != nil {
		return nil, err
	}
	providers, err := s.queryProviders(ctx, tx, "SELECT "+providerColumns+" FROM mail_providers p "+
		"WHERE p.workspace_id IS NOT DISTINCT FROM $1 ORDER BY lower(p.name), p.id", scope.Workspace())
	if err != nil {
		return nil, err
	}
	return providers, tx.Commit()
}

// ProvidersForWorkspace is the providers a workspace may route a domain to: the instance ones and its own. The
// domain count is of this workspace's domains (an instance provider serves other workspaces too).
func (s *Store) ProvidersForWorkspace(ctx context.Context, workspaceID, actorID id.ID) ([]MailProvider, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	providers, err := s.queryProviders(ctx, tx, "SELECT "+workspaceProviderColumns+" FROM mail_providers p "+
		"WHERE p.workspace_id IS NULL OR p.workspace_id = $1 "+
		"ORDER BY p.workspace_id IS NULL, lower(p.name), p.id", workspaceID)
	if err != nil {
		return nil, err
	}
	return providers, tx.Commit()
}

// LoadProvider is a provider with its secrets, for the public intake route (no caller to check). nil: none.
func (s *Store) LoadProvider(ctx context.Context, providerID id.ID) (*MailProvider, *ProviderSecrets, error) {
	row := s.database.Pool().QueryRowContext(ctx,
		"SELECT "+providerColumns+" FROM mail_providers p WHERE p.id = $1", providerID)
	provider, secrets, err := s.scanProvider(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return &provider, &secrets, nil
}

// RecordProviderReceipt records the last delivery: its time on success, its error (nil: success) otherwise.
func (s *Store) RecordProviderReceipt(ctx context.Context, providerID id.ID, now timestamp.Millis,
	failure *string) error {
	var err error
	if failure == nil {
		_, err = s.database.Pool().ExecContext(ctx,
			"UPDATE mail_providers SET last_received_at = $1, last_error = NULL WHERE id = $2", int64(now),
			providerID)
	} else {
		_, err = s.database.Pool().ExecContext(ctx, "UPDATE mail_providers SET last_error = $1 WHERE id = $2",
			truncateChars(*failure, 500), providerID)
	}
	return err
}

// RecordRejected keeps a delivery Orbit could not store.
func (s *Store) RecordRejected(ctx context.Context, rejection NewRejection, now timestamp.Millis) error {
	_, err := s.database.Pool().ExecContext(ctx, "INSERT INTO mail_rejected_deliveries (id, workspace_id, "+
		"provider_id, mail_from, recipient, reason, received_at) VALUES ($1, $2, $3, $4, $5, $6, $7)",
		id.New(), rejection.WorkspaceID, rejection.ProviderID, rejection.MailFrom,
		truncateChars(rejection.Recipient, 320), string(rejection.Reason), int64(now))
	return err
}

// PurgeRejected removes rejected deliveries older than RejectedRetentionMs; returns how many.
func (s *Store) PurgeRejected(ctx context.Context, now timestamp.Millis) (uint64, error) {
	result, err := s.database.Pool().ExecContext(ctx,
		"DELETE FROM mail_rejected_deliveries WHERE received_at < $1", int64(now)-RejectedRetentionMs)
	if err != nil {
		return 0, err
	}
	removed, err := result.RowsAffected()
	return uint64(removed), err
}

// DomainRoute is the workspace of the domain name and its provider (nil: the SMTP route); found is false when no
// workspace has it.
func (s *Store) DomainRoute(ctx context.Context, name string) (workspaceID id.ID, providerID *id.ID, found bool,
	err error) {
	var workspace string
	var provider sql.NullString
	err = s.database.Pool().QueryRowContext(ctx,
		"SELECT workspace_id, provider_id FROM mail_domains WHERE lower(name) = lower($1)",
		strings.TrimRight(name, ".")).Scan(&workspace, &provider)
	if errors.Is(err, sql.ErrNoRows) {
		return id.ID{}, nil, false, nil
	}
	if err != nil {
		return id.ID{}, nil, false, err
	}
	if workspaceID, err = parseID(workspace); err != nil {
		return id.ID{}, nil, false, err
	}
	if providerID, err = nullID(provider); err != nil {
		return id.ID{}, nil, false, err
	}
	return workspaceID, providerID, true, nil
}

// SetDomainRoute routes the domain's mail through providerID (an instance provider or one of the workspace), or
// through Orbit's own listener with nil.
func (s *Store) SetDomainRoute(ctx context.Context, workspaceID, actorID, domainID id.ID, providerID *id.ID,
	requestID string) error {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return err
	}
	if providerID != nil {
		var found string
		err := tx.QueryRowContext(ctx, "SELECT id FROM mail_providers WHERE id = $1 "+
			"AND (workspace_id IS NULL OR workspace_id = $2)", *providerID, workspaceID).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return Invalid("provider_id")
		}
		if err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, "UPDATE mail_domains SET provider_id = $1, updated_at = $2 "+
		"WHERE id = $3 AND workspace_id = $4", providerID, int64(now), domainID, workspaceID)
	if err != nil {
		return err
	}
	if updated, err := result.RowsAffected(); err != nil {
		return err
	} else if updated == 0 {
		return ErrNotFound
	}
	if err := recordMailAudit(ctx, tx, workspaceID, actorID, "mail.domain_updated", "mail_domain", domainID,
		requestID, map[string]any{"provider_id": idText(providerID)}, now); err != nil {
		return err
	}
	return tx.Commit()
}
