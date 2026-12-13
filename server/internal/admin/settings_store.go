package admin

// The writes of the instance settings and of the sign-in providers that the Admin settings routes make.

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/objectstorage"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

var (
	// ErrEmailNotConfigured: registration needs a configured mail server.
	ErrEmailNotConfigured = errors.New("registration needs a configured mail server")
	// ErrSMTPRequired: Orbit Cloud needs a mail server.
	ErrSMTPRequired = errors.New("Orbit Cloud needs a mail server")
	// ErrOIDCNotConfigured: OpenID Connect is not set up.
	ErrOIDCNotConfigured = errors.New("OpenID Connect is not set up")
	// ErrStorageNotConfigured: save a bucket first.
	ErrStorageNotConfigured = errors.New("save a bucket first")
	// ErrSecretRequired: a provider saved for the first time needs its client secret.
	ErrSecretRequired = errors.New("the client secret is required")
)

// SettingsStore writes instance_settings, job_limits and sign_in_providers.
type SettingsStore struct {
	db *db.Database
	// billing: Orbit Cloud (billing::enabled).
	billing bool
	// environment is the ORBIT_* instance settings.
	environment *config.InstanceConfig
}

func NewSettingsStore(database *db.Database, billing bool, environment *config.InstanceConfig) *SettingsStore {
	if environment == nil {
		environment = &config.InstanceConfig{}
	}
	return &SettingsStore{db: database, billing: billing, environment: environment}
}

func recordInstallation(ctx context.Context, tx *sql.Tx, actorID id.ID, action, requestID string, metadata any,
	now timestamp.Millis) error {
	return audit.RecordGlobal(ctx, tx, audit.Entry{ActorID: &actorID, Action: action, Outcome: audit.Success,
		ResourceType: "installation", RequestID: requestID, Metadata: metadata, Now: now})
}

func flag(on bool) int64 {
	if on {
		return 1
	}
	return 0
}

func (s *SettingsStore) count(ctx context.Context, q db.Querier, query string, args ...any) (int64, error) {
	var n int64
	err := q.QueryRowContext(ctx, query, args...).Scan(&n)
	return n, err
}

// canConfirmSignUp: sign-up needs a way to prove the email, an emailed link or a sign-in provider that verified
// it. Orbit Cloud needs the mail server even with a provider.
func canConfirmSignUp(billing, smtp, signInProvider bool) bool {
	return smtp || (signInProvider && !billing)
}

// SetRegistrationOpen opens or closes registration; opening needs a way to confirm the email of a new account.
func (s *SettingsStore) SetRegistrationOpen(ctx context.Context, actorID id.ID, open bool, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	env := instance.EnvironmentOf(s.db)
	setByEnvironment := canConfirmSignUp(s.billing, env.SMTP != nil, len(env.SignInProviders) > 0)
	if open && !setByEnvironment {
		query := "SELECT (SELECT COUNT(*) FROM instance_settings WHERE id = 1 AND smtp_host IS NOT NULL) " +
			"+ (SELECT COUNT(*) FROM sign_in_providers)"
		if s.billing {
			query = "SELECT COUNT(*) FROM instance_settings WHERE id = 1 AND smtp_host IS NOT NULL"
		}
		configured, err := s.count(ctx, tx, query)
		if err != nil {
			return err
		}
		if configured == 0 {
			return ErrEmailNotConfigured
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET registration_open = $1, updated_at = $2 WHERE id = 1",
		flag(open), now); err != nil {
		return err
	}
	action := "instance.registration_closed"
	if open {
		action = "instance.registration_opened"
	}
	if err := recordInstallation(ctx, tx, actorID, action, requestID, nil, now); err != nil {
		return err
	}
	return tx.Commit()
}

// SetOIDCProvision turns on or off that a first OpenID Connect sign-in creates an account; on needs the provider.
func (s *SettingsStore) SetOIDCProvision(ctx context.Context, actorID id.ID, on bool, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if on && instance.EnvironmentOf(s.db).SignInProvider(instance.OIDC) == nil {
		saved, err := s.count(ctx, tx, "SELECT COUNT(*) FROM sign_in_providers WHERE provider = 'oidc'")
		if err != nil {
			return err
		}
		if saved == 0 {
			return ErrOIDCNotConfigured
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET oidc_provision = $1, updated_at = $2 WHERE id = 1",
		flag(on), now); err != nil {
		return err
	}
	action := "instance.oidc_provision_disabled"
	if on {
		action = "instance.oidc_provision_enabled"
	}
	if err := recordInstallation(ctx, tx, actorID, action, requestID, nil, now); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveKlipyAPIKey saves the KLIPY API key, sealed under the app key; nil removes it.
func (s *SettingsStore) SaveKlipyAPIKey(ctx context.Context, actorID id.ID, sealed []byte, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var value any
	action := "instance.klipy_removed"
	if sealed != nil {
		value, action = sealed, "instance.klipy_updated"
	}
	if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET klipy_api_key = $1, updated_at = $2 WHERE id = 1",
		value, now); err != nil {
		return err
	}
	if err := recordInstallation(ctx, tx, actorID, action, requestID, nil, now); err != nil {
		return err
	}
	return tx.Commit()
}

// SetCustomPagePolicy saves the custom page policy (origins already checked).
func (s *SettingsStore) SetCustomPagePolicy(ctx context.Context, actorID id.ID, mode string, origins []string,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET custom_page_mode = $1, frame_origins = $2, "+
		"updated_at = $3 WHERE id = 1", mode, strings.Join(origins, "\n"), now); err != nil {
		return err
	}
	if err := recordInstallation(ctx, tx, actorID, "instance.custom_page_policy_changed", requestID,
		map[string]any{"mode": mode, "origins": origins}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// PasswordChange is what a save does with the stored SMTP password.
type PasswordChange struct {
	Keep  bool
	Clear bool
	// Set is the sealed new password when neither Keep nor Clear.
	Set []byte
}

// SaveSMTP saves the mail server.
func (s *SettingsStore) SaveSMTP(ctx context.Context, actorID id.ID, smtp instance.SMTPSettings, password PasswordChange,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var sealed []byte
	switch {
	case password.Keep:
		if err := tx.QueryRowContext(ctx, "SELECT smtp_password FROM instance_settings WHERE id = 1").
			Scan(&sealed); err != nil {
			return err
		}
	case password.Clear:
	default:
		sealed = password.Set
	}
	var storedPassword any // NULL, not an empty blob
	if sealed != nil {
		storedPassword = sealed
	}
	if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET smtp_host = $1, smtp_port = $2, smtp_security = $3, "+
		"smtp_username = $4, smtp_password = $5, smtp_from_address = $6, smtp_from_name = $7, updated_at = $8 "+
		"WHERE id = 1", smtp.Host, int64(smtp.Port), string(smtp.Security), smtp.Username, storedPassword, smtp.FromAddress,
		smtp.FromName, now); err != nil {
		return err
	}
	if err := recordInstallation(ctx, tx, actorID, "instance.smtp_updated", requestID,
		map[string]any{"host": smtp.Host, "port": smtp.Port}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// ClearSMTP removes the mail server; registration closes with it. Orbit Cloud refuses.
func (s *SettingsStore) ClearSMTP(ctx context.Context, actorID id.ID, requestID string, now timestamp.Millis) error {
	if s.billing {
		return ErrSMTPRequired
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET smtp_host = NULL, smtp_port = NULL, "+
		"smtp_security = NULL, smtp_username = NULL, smtp_password = NULL, smtp_from_address = NULL, "+
		"smtp_from_name = NULL, registration_open = 0, updated_at = $1 WHERE id = 1", now); err != nil {
		return err
	}
	if err := recordInstallation(ctx, tx, actorID, "instance.smtp_removed", requestID, nil, now); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveLimits saves the limits of a shared installation; nil is unlimited (stored as 0).
func (s *SettingsStore) SaveLimits(ctx context.Context, actorID id.ID, limits instance.Limits, requestID string,
	now timestamp.Millis) error {
	var maxOwned, quota int64
	if limits.MaxOwnedWorkspaces != nil {
		maxOwned = int64(*limits.MaxOwnedWorkspaces)
	}
	if limits.WorkspaceStorageQuotaBytes != nil {
		quota = int64(min(*limits.WorkspaceStorageQuotaBytes, 1<<63-1))
	}
	// A value that ORBIT_IMAGE_PROXY_FETCHES sets is not saved: the saved one comes back when it goes.
	var fetches *int64
	if instance.EnvironmentOf(s.db).ImageProxyFetches == nil {
		value := int64(limits.ImageProxyFetches)
		fetches = &value
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET max_owned_workspaces = $1, "+
		"workspace_storage_quota_bytes = $2, image_proxy_fetches = COALESCE($3, image_proxy_fetches), "+
		"chat_message_max_chars = $4, updated_at = $5 WHERE id = 1",
		maxOwned, quota, fetches, int64(limits.ChatMessageMaxChars), now); err != nil {
		return err
	}
	if err := recordInstallation(ctx, tx, actorID, "instance.limits_updated", requestID, map[string]any{
		"max_owned_workspaces":          maxOwned,
		"workspace_storage_quota_bytes": quota,
		"image_proxy_fetches":           fetches,
		"chat_message_max_chars":        limits.ChatMessageMaxChars,
	}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveS3 saves the bucket. The caller has checked that Orbit can write to it.
func (s *SettingsStore) SaveS3(ctx context.Context, actorID id.ID, s3 *objectstorage.S3Settings, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET s3_endpoint = $1, s3_region = $2, s3_bucket = $3, "+
		"s3_prefix = $4, s3_access_key_id = $5, s3_secret_access_key = $6, s3_path_style = $7, updated_at = $8 "+
		"WHERE id = 1", s3.Endpoint, s3.Region, s3.Bucket, s3.Prefix, s3.AccessKeyID, s3.SecretAccessKey,
		flag(s3.PathStyle), now); err != nil {
		return err
	}
	// The caller found no attachment files left in a bucket at another location.
	if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET files_s3_endpoint = NULL, files_s3_bucket = NULL, "+
		"files_s3_prefix = NULL WHERE id = 1 AND NOT (files_s3_endpoint = $1 AND files_s3_bucket = $2 "+
		"AND files_s3_prefix = $3)", s3.Endpoint, s3.Bucket, s3.Prefix); err != nil {
		return err
	}
	if err := recordInstallation(ctx, tx, actorID, "instance.storage_updated", requestID,
		map[string]any{"endpoint": s3.Endpoint, "bucket": s3.Bucket, "prefix": s3.Prefix}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// ClearS3 removes the bucket and turns off everything that used it.
func (s *SettingsStore) ClearS3(ctx context.Context, actorID id.ID, requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET s3_endpoint = NULL, s3_region = NULL, "+
		"s3_bucket = NULL, s3_prefix = '', s3_access_key_id = NULL, s3_secret_access_key = NULL, s3_path_style = 0, "+
		"attachments_in_s3 = 0, backups_in_s3 = 0, files_s3_endpoint = NULL, files_s3_bucket = NULL, "+
		"files_s3_prefix = NULL, updated_at = $1 WHERE id = 1", now); err != nil {
		return err
	}
	if err := recordInstallation(ctx, tx, actorID, "instance.storage_removed", requestID, nil, now); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveStorageOptions saves where attachments and backups go, and how often Orbit backs up by itself.
func (s *SettingsStore) SaveStorageOptions(ctx context.Context, actorID id.ID, attachmentsInS3, backupsInS3 bool,
	schedule config.BackupSchedule, keepDeletedDays *uint32, requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	env := s.environment
	if (attachmentsInS3 || backupsInS3) && env.S3 == nil {
		configured, err := s.count(ctx, tx,
			"SELECT COUNT(*) FROM instance_settings WHERE id = 1 AND s3_endpoint IS NOT NULL")
		if err != nil {
			return err
		}
		if configured == 0 {
			return ErrStorageNotConfigured
		}
	}
	// The saved value of a setting from the environment stays, for when its variable is removed.
	saved := func(set bool, value int64) *int64 {
		if set {
			return nil
		}
		return &value
	}
	var savedSchedule *string
	if env.BackupSchedule == nil {
		value := string(schedule)
		savedSchedule = &value
	}
	var savedDays *int64
	if keepDeletedDays != nil && env.S3KeepDeletedDays == nil {
		value := int64(*keepDeletedDays)
		savedDays = &value
	}
	if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET attachments_in_s3 = COALESCE($1, attachments_in_s3), "+
		"backups_in_s3 = COALESCE($2, backups_in_s3), backup_schedule = COALESCE($3, backup_schedule), "+
		"s3_keep_deleted_days = COALESCE($4, s3_keep_deleted_days), updated_at = $5 WHERE id = 1",
		saved(env.AttachmentsInS3 != nil, flag(attachmentsInS3)), saved(env.BackupsInS3 != nil, flag(backupsInS3)),
		savedSchedule, savedDays, now); err != nil {
		return err
	}
	if attachmentsInS3 {
		if s3 := env.S3; s3 != nil {
			if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET files_s3_endpoint = $1, "+
				"files_s3_bucket = $2, files_s3_prefix = $3 WHERE id = 1", s3.Endpoint, s3.Bucket, s3.Prefix); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET files_s3_endpoint = s3_endpoint, "+
			"files_s3_bucket = s3_bucket, files_s3_prefix = s3_prefix WHERE id = 1"); err != nil {
			return err
		}
	}
	var days any
	if keepDeletedDays != nil {
		days = *keepDeletedDays
	}
	if err := recordInstallation(ctx, tx, actorID, "instance.storage_options_updated", requestID, map[string]any{
		"attachments_in_s3":    attachmentsInS3,
		"backups_in_s3":        backupsInS3,
		"backup_schedule":      string(schedule),
		"s3_keep_deleted_days": days,
	}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// adjustableJobKinds are the job kinds whose limits the root user can change in Admin: the work that customers
// start (adjustable_job_kinds). Each has a limit of 2 on the cluster and 1 per workspace.
func adjustableJobKinds() []jobs.JobKind {
	names := []string{"notion.scan", "notion.import", "asana.scan", "asana.import", "linear.scan", "linear.import",
		"trello.scan", "trello.import", "obsidian.scan", "obsidian.import", "workspace.export"}
	kinds := make([]jobs.JobKind, len(names))
	for i, name := range names {
		kinds[i] = jobs.NewJobKind(name).WithConcurrencyLimit(2).WithWorkspaceLimit(1)
	}
	return kinds
}

// JobKindLimits is the limits in use for one adjustable job kind, and the code defaults.
type JobKindLimits struct {
	Kind     string
	Limits   jobs.JobLimits
	Defaults jobs.JobLimits
}

func (s *SettingsStore) JobLimits(ctx context.Context) ([]JobKindLimits, error) {
	overrides, err := jobs.LoadLimitOverrides(ctx, s.db.Pool())
	if err != nil {
		return nil, err
	}
	var kinds []JobKindLimits
	for _, kind := range adjustableJobKinds() {
		limits, ok := overrides[kind.Name()]
		if !ok {
			limits = kind.DefaultLimits()
		}
		kinds = append(kinds, JobKindLimits{Kind: kind.Name(), Limits: limits, Defaults: kind.DefaultLimits()})
	}
	return kinds, nil
}

type jobKindChange struct {
	kind   jobs.JobKind
	limits jobs.JobLimits
}

func equalLimit(a, b *uint32) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// SaveJobLimits saves the limits of adjustable job kinds; limits equal to the defaults remove the kind's row.
func (s *SettingsStore) SaveJobLimits(ctx context.Context, actorID id.ID, changes []jobKindChange, requestID string,
	now timestamp.Millis) error {
	limit := func(value *uint32) *int64 {
		if value == nil {
			return nil
		}
		v := int64(*value)
		return &v
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	kinds := []any{}
	for _, change := range changes {
		defaults := change.kind.DefaultLimits()
		if equalLimit(change.limits.Concurrency, defaults.Concurrency) &&
			equalLimit(change.limits.WorkspaceConcurrency, defaults.WorkspaceConcurrency) {
			if _, err := tx.ExecContext(ctx, "DELETE FROM job_limits WHERE kind = $1", change.kind.Name()); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, "INSERT INTO job_limits (kind, concurrency, workspace_concurrency, "+
			"updated_at) VALUES ($1, $2, $3, $4) ON CONFLICT (kind) DO UPDATE SET "+
			"concurrency = excluded.concurrency, workspace_concurrency = excluded.workspace_concurrency, "+
			"updated_at = excluded.updated_at", change.kind.Name(), limit(change.limits.Concurrency),
			limit(change.limits.WorkspaceConcurrency), now); err != nil {
			return err
		}
		kinds = append(kinds, map[string]any{"kind": change.kind.Name(), "concurrency": change.limits.Concurrency,
			"workspace_concurrency": change.limits.WorkspaceConcurrency})
	}
	if err := recordInstallation(ctx, tx, actorID, "instance.job_limits_updated", requestID,
		map[string]any{"kinds": kinds}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveSignInProvider saves the OAuth client of a provider. A nil clientSecret keeps the saved one; oidc is set for
// OpenID Connect only.
func (s *SettingsStore) SaveSignInProvider(ctx context.Context, actorID id.ID, provider instance.Provider,
	clientID string, clientSecret []byte, oidc *instance.OIDCSettings, requestID string, now timestamp.Millis) error {
	var issuer, displayName *string
	if oidc != nil {
		trimmed := strings.TrimRight(oidc.Issuer, "/")
		issuer, displayName = &trimmed, &oidc.DisplayName
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if clientSecret != nil {
		if _, err := tx.ExecContext(ctx, "INSERT INTO sign_in_providers (provider, client_id, client_secret, issuer, "+
			"display_name, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $6) ON CONFLICT (provider) DO UPDATE SET "+
			"client_id = excluded.client_id, client_secret = excluded.client_secret, "+
			"issuer = excluded.issuer, display_name = excluded.display_name, "+
			"updated_at = excluded.updated_at", string(provider), clientID, clientSecret, issuer, displayName, now); err != nil {
			return err
		}
	} else {
		result, err := tx.ExecContext(ctx, "UPDATE sign_in_providers SET client_id = $1, issuer = $2, display_name = $3, "+
			"updated_at = $4 WHERE provider = $5", clientID, issuer, displayName, now, string(provider))
		if err != nil {
			return err
		}
		if updated, err := result.RowsAffected(); err != nil {
			return err
		} else if updated == 0 {
			return ErrSecretRequired
		}
	}
	if err := recordInstallation(ctx, tx, actorID, "instance.sign_in_provider_saved", requestID,
		map[string]any{"provider": string(provider)}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveSignInProvider stops offering the provider. Connected identities stay.
func (s *SettingsStore) RemoveSignInProvider(ctx context.Context, actorID id.ID, provider instance.Provider,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "DELETE FROM sign_in_providers WHERE provider = $1", string(provider))
	if err != nil {
		return err
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if deleted > 0 {
		if err := recordInstallation(ctx, tx, actorID, "instance.sign_in_provider_removed", requestID,
			map[string]any{"provider": string(provider)}, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}
