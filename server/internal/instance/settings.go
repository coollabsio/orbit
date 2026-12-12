// Package instance holds the settings of the whole installation (stored and from the environment), the account
// mailer, admin alerts and the update check, with their Admin routes.
package instance

import (
	"context"
	"database/sql"
	"sync"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
)

// Provider is a sign-in provider: its path, JSON and column value.
type Provider string

const (
	Google Provider = "google"
	GitHub Provider = "github"
	OIDC   Provider = "oidc"
)

// Providers is Provider::ALL, in its order.
var Providers = []Provider{Google, GitHub, OIDC}

// ParseProvider is Provider::parse.
func ParseProvider(value string) (Provider, bool) {
	for _, p := range Providers {
		if string(p) == value {
			return p, true
		}
	}
	return "", false
}

// OIDCSettings is the OpenID Connect provider's settings besides its client.
type OIDCSettings struct {
	Issuer      string
	DisplayName string
}

// SavedSignInProvider is an OAuth client an admin saved or the environment set; the secret is sealed under
// the app key.
type SavedSignInProvider struct {
	Provider     Provider
	ClientID     string
	ClientSecret []byte
	OIDC         *OIDCSettings
}

// SMTPSettings is the saved mail server. Password is sealed under the app key.
type SMTPSettings struct {
	Host        string
	Port        uint16
	Security    config.SMTPSecurity
	Username    *string
	Password    []byte
	FromAddress string
	FromName    *string
}

// Settings is InstanceSettings.
type Settings struct {
	RegistrationOpen bool
	// A first OpenID Connect sign-in creates an account, also when registration is closed.
	OIDCProvision bool
	SMTP          *SMTPSettings
}

// Environment is EnvironmentSettings: the ORBIT_* instance settings that replace the saved ones on every read.
type Environment struct {
	RegistrationOpen  *bool
	SMTP              *SMTPSettings
	ImageProxyFetches *uint32
	SignInProviders   []SavedSignInProvider
	OIDCProvision     *bool
	// The rest of config.InstanceConfig (S3, backups, frame policy) as the environment gave it.
	Config config.InstanceConfig
}

// SignInProvider is the provider the environment sets, if any.
func (e *Environment) SignInProvider(p Provider) *SavedSignInProvider {
	for i := range e.SignInProviders {
		if e.SignInProviders[i].Provider == p {
			return &e.SignInProviders[i]
		}
	}
	return nil
}

// EnvironmentFromConfig is EnvironmentSettings::from_config: secrets are sealed under appKey, as saved ones are.
func EnvironmentFromConfig(c config.InstanceConfig, appKey *[32]byte) (*Environment, error) {
	env := &Environment{RegistrationOpen: c.RegistrationOpen, ImageProxyFetches: c.ImageProxyFetches,
		OIDCProvision: c.OIDCProvision, Config: c}
	seal := func(secret string) ([]byte, error) { return secretbox.EncryptSecret(appKey, secret) }
	if s := c.SMTP; s != nil {
		smtp := &SMTPSettings{Host: s.Host, Port: s.Port, Security: s.Security, FromAddress: s.FromAddress}
		if s.Username != "" {
			smtp.Username = &s.Username
		}
		if s.FromName != "" {
			smtp.FromName = &s.FromName
		}
		if s.Password != nil {
			sealed, err := seal(s.Password.Expose())
			if err != nil {
				return nil, err
			}
			smtp.Password = sealed
		}
		env.SMTP = smtp
	}
	for _, client := range []struct {
		provider Provider
		config   *config.OAuthClientConfig
	}{{Google, c.Google}, {GitHub, c.GitHub}} {
		if client.config == nil {
			continue
		}
		sealed, err := seal(client.config.ClientSecret.Expose())
		if err != nil {
			return nil, err
		}
		env.SignInProviders = append(env.SignInProviders, SavedSignInProvider{Provider: client.provider,
			ClientID: client.config.ClientID, ClientSecret: sealed})
	}
	if o := c.OIDC; o != nil {
		sealed, err := seal(o.Client.ClientSecret.Expose())
		if err != nil {
			return nil, err
		}
		env.SignInProviders = append(env.SignInProviders, SavedSignInProvider{Provider: OIDC,
			ClientID: o.Client.ClientID, ClientSecret: sealed,
			OIDC: &OIDCSettings{Issuer: o.Issuer, DisplayName: o.DisplayName}})
	}
	return env, nil
}

var environments sync.Map // *db.Database -> *Environment

// Install makes every read of database's settings use env (EnvironmentSettings::install).
func (e *Environment) Install(database *db.Database) { environments.Store(database, e) }

// EnvironmentOf is EnvironmentSettings::of: empty when Install did not run.
func EnvironmentOf(database *db.Database) *Environment {
	if env, ok := environments.Load(database); ok {
		return env.(*Environment)
	}
	return &Environment{}
}

// Store reads and writes instance_settings (InstanceSettingsRepository).
type Store struct{ db *db.Database }

func NewStore(database *db.Database) *Store { return &Store{db: database} }

func (s *Store) Database() *db.Database { return s.db }

// Get is InstanceSettingsRepository::get.
func (s *Store) Get(ctx context.Context) (Settings, error) {
	var (
		registrationOpen, oidcProvision int64
		host, security, username, from  sql.NullString
		fromName                        sql.NullString
		port                            sql.NullInt64
		password                        []byte
	)
	err := s.db.Pool().QueryRowContext(ctx, "SELECT registration_open, oidc_provision, smtp_host, smtp_port, "+
		"smtp_security, smtp_username, smtp_password, smtp_from_address, smtp_from_name FROM instance_settings WHERE id = 1").
		Scan(&registrationOpen, &oidcProvision, &host, &port, &security, &username, &password, &from, &fromName)
	if err != nil {
		return Settings{}, err
	}
	var smtp *SMTPSettings
	if sec, ok := parseSecurity(security.String); host.Valid && port.Valid && security.Valid && ok && from.Valid {
		p := uint16(25)
		if port.Int64 >= 0 && port.Int64 <= 65535 {
			p = uint16(port.Int64)
		}
		smtp = &SMTPSettings{Host: host.String, Port: p, Security: sec, Username: nullable(username),
			Password: password, FromAddress: from.String, FromName: nullable(fromName)}
	}
	env := EnvironmentOf(s.db)
	settings := Settings{RegistrationOpen: registrationOpen == 1, OIDCProvision: oidcProvision == 1, SMTP: smtp}
	if env.RegistrationOpen != nil {
		settings.RegistrationOpen = *env.RegistrationOpen
	}
	if env.OIDCProvision != nil {
		settings.OIDCProvision = *env.OIDCProvision
	}
	if env.SMTP != nil {
		settings.SMTP = env.SMTP
	}
	return settings, nil
}

func parseSecurity(value string) (config.SMTPSecurity, bool) {
	switch config.SMTPSecurity(value) {
	case config.SMTPSecurityTLS, config.SMTPSecurityStartTLS, config.SMTPSecurityNone:
		return config.SMTPSecurity(value), true
	}
	return "", false
}

func nullable(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}
	return &s.String
}

// MailEnabled: mail is on for this installation (Admin → Inbound mail).
func (s *Store) MailEnabled(ctx context.Context) (bool, error) {
	var enabled int64
	err := s.db.Pool().QueryRowContext(ctx, "SELECT mail_enabled FROM instance_settings WHERE id = 1").Scan(&enabled)
	return enabled == 1, err
}

// Image proxy fetch bounds.
const (
	ImageProxyMaxFetches     = 256
	ImageProxyDefaultFetches = 32
)

// Drive's per-file limit: at least 1 MiB, at most 5 TB (the S3 object maximum).
const (
	DriveMaxFileBytesMin uint64 = 1_048_576
	DriveMaxFileBytesMax uint64 = 5_000_000_000_000
)

// Limits is InstanceLimits; nil is unlimited (stored as 0).
type Limits struct {
	MaxOwnedWorkspaces         *uint32
	WorkspaceStorageQuotaBytes *uint64
	// DriveMaxFileBytes is the largest file Drive accepts (an upload, a download or a file saved from mail).
	DriveMaxFileBytes   uint64
	ImageProxyFetches   uint32
	ChatMessageMaxChars uint32
}

// Limits is InstanceSettingsRepository::limits.
func (s *Store) Limits(ctx context.Context) (Limits, error) {
	var owned, quota, drive, fetches, chat int64
	err := s.db.Pool().QueryRowContext(ctx, "SELECT max_owned_workspaces, workspace_storage_quota_bytes, "+
		"drive_max_file_bytes, image_proxy_fetches, chat_message_max_chars FROM instance_settings WHERE id = 1").
		Scan(&owned, &quota, &drive, &fetches, &chat)
	if err != nil {
		return Limits{}, err
	}
	var l Limits
	l.DriveMaxFileBytes = uint64(max(drive, 0))
	if owned > 0 && owned <= 1<<32-1 {
		v := uint32(owned)
		l.MaxOwnedWorkspaces = &v
	}
	if quota > 0 {
		v := uint64(quota)
		l.WorkspaceStorageQuotaBytes = &v
	}
	if env := EnvironmentOf(s.db); env.ImageProxyFetches != nil {
		l.ImageProxyFetches = *env.ImageProxyFetches
	} else if fetches >= 1 && fetches <= ImageProxyMaxFetches {
		l.ImageProxyFetches = uint32(fetches)
	} else {
		l.ImageProxyFetches = ImageProxyDefaultFetches
	}
	switch {
	case chat < 0 || chat > 1<<32-1:
		l.ChatMessageMaxChars = 1<<32 - 1
	default:
		l.ChatMessageMaxChars = uint32(chat)
	}
	return l, nil
}

// DriveMaxFileBytes is the largest file Drive accepts (`instance_settings.drive_max_file_bytes`, set in Admin →
// Settings → Limits), read with q (the pool or the caller's transaction).
func DriveMaxFileBytes(ctx context.Context, q db.Querier) (uint64, error) {
	var bytes int64
	if err := q.QueryRowContext(ctx, "SELECT drive_max_file_bytes FROM instance_settings WHERE id = 1").
		Scan(&bytes); err != nil {
		return 0, err
	}
	return uint64(max(bytes, 0)), nil
}

// RegistrationOpenIn is whether registration is open, read in the caller's transaction unless
// ORBIT_OPEN_REGISTRATION sets it.
func RegistrationOpenIn(ctx context.Context, database *db.Database, q db.Querier) (bool, error) {
	if env := EnvironmentOf(database); env.RegistrationOpen != nil {
		return *env.RegistrationOpen, nil
	}
	var open int64
	err := q.QueryRowContext(ctx, "SELECT registration_open FROM instance_settings WHERE id = 1").Scan(&open)
	return open == 1, err
}

// OIDCProvisionIn is whether a first OpenID Connect sign-in creates an account, read in the caller's transaction
// unless ORBIT_OIDC_PROVISION sets it.
func OIDCProvisionIn(ctx context.Context, database *db.Database, q db.Querier) (bool, error) {
	if env := EnvironmentOf(database); env.OIDCProvision != nil {
		return *env.OIDCProvision, nil
	}
	var provision int64
	err := q.QueryRowContext(ctx, "SELECT oidc_provision FROM instance_settings WHERE id = 1").Scan(&provision)
	return provision == 1, err
}
