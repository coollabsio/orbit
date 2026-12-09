package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/backup"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/imagecompression"
	"github.com/coollabsio/orbit/server/internal/platform/objectstorage"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// The operations commands: config check/show, attachments compress/forget-bucket,
// db-reset, seed, db, and migrate run --reset/--seed.

// runDataCommand runs path and prints the output on stdout, a failure with its recovery hint on
// stderr and exit code 1.
func runDataCommand(path string, c *cli) int {
	ctx := context.Background()
	output, err := dataCommand(ctx, path, c)
	if err != nil {
		fmt.Fprintln(os.Stderr, failureMessage(err.Error()))
		return 1
	}
	if output != "" {
		fmt.Println(output)
	}
	return 0
}

func dataCommand(ctx context.Context, path string, c *cli) (string, error) {
	cfg, err := effectiveConfig(c)
	if err != nil {
		return "", err
	}
	switch path {
	case "config check":
		lines := []string{"configuration is valid"}
		for _, warning := range cfg.Warnings() {
			lines = append(lines, "warning: "+warning)
		}
		return strings.Join(lines, "\n"), nil
	case "config show":
		return redactedConfig(cfg), nil
	case "attachments compress", "attachments forget-bucket":
		return attachments(ctx, cfg, path, c.flags)
	case "db-reset":
		if !c.flags["--yes"] {
			return "", errors.New("db-reset requires --yes because it destroys all current data")
		}
		if err := requireDevelopment(cfg); err != nil {
			return "", err
		}
		if err := resetData(ctx, cfg); err != nil {
			return "", err
		}
		database, err := openDatabase(ctx, cfg.Data, db.Shared)
		if err != nil {
			return "", err
		}
		defer database.Close()
		if err := migrateImplicitly(ctx, cfg, database); err != nil {
			return "", err
		}
		return "database reset complete", nil
	case "seed":
		if err := requireDevelopment(cfg); err != nil {
			return "", err
		}
		database, err := openDatabase(ctx, cfg.Data, db.Shared)
		if err != nil {
			return "", err
		}
		defer database.Close()
		if err := migrateImplicitly(ctx, cfg, database); err != nil {
			return "", err
		}
		return installSeedData(ctx, database, cfg)
	case "db":
		return "", databaseShell(cfg.Data)
	case "migrate run":
		return migrateRun(ctx, c, cfg)
	}
	return "", fmt.Errorf("unknown command %s", path)
}

// migrateRun is `migrate run` with --reset or --seed.
func migrateRun(ctx context.Context, c *cli, cfg config.Config) (string, error) {
	reset, seed := c.flags["--reset"], c.flags["--seed"]
	if err := requireDevelopment(cfg); err != nil {
		return "", err
	}
	if reset && !c.flags["--yes"] {
		return "", errors.New("migrate run --reset requires --yes because it destroys all current data")
	}
	if reset {
		if err := resetData(ctx, cfg); err != nil {
			return "", err
		}
	}
	output, err := migrate(ctx, c, false)
	if err != nil || !seed {
		return output, err
	}
	database, err := openDatabase(ctx, cfg.Data, db.Shared)
	if err != nil {
		return "", err
	}
	defer database.Close()
	installed, err := installSeedData(ctx, database, cfg)
	if err != nil {
		return "", err
	}
	return output + "\n" + installed, nil
}

func requireDevelopment(cfg config.Config) error {
	if cfg.Environment != config.EnvironmentDevelopment {
		return errors.New("this destructive data command is available only in development mode")
	}
	return nil
}

func migrateImplicitly(ctx context.Context, cfg config.Config, database *db.Database) error {
	runner, err := db.Embedded(version)
	if err != nil {
		return err
	}
	_, err = db.RunGuarded(ctx, database, runner.WithPreMigrationBackup(backup.PreMigrationBackup(cfg, version)))
	return err
}

func attachments(ctx context.Context, cfg config.Config, path string, flags map[string]bool) (string, error) {
	if path == "attachments forget-bucket" && !flags["--yes"] {
		return "", errors.New("forget-bucket requires --yes: attachment files still in the bucket are not used again")
	}
	database, err := openDatabase(ctx, cfg.Data, db.Exclusive)
	if errors.Is(err, db.ErrOwned) {
		return "", errors.New("Orbit is running: stop it first (to compress images while it runs, use Admin → " +
			"Storage → Compress images)")
	}
	if err != nil {
		return "", err
	}
	defer database.Close()
	if err := migrateImplicitly(ctx, cfg, database); err != nil {
		return "", err
	}
	if path == "attachments forget-bucket" {
		location, err := forgetFilesBucket(ctx, database, "cli", timestamp.Now())
		if err != nil {
			return "", err
		}
		if location == nil {
			return "no bucket of attachment files is recorded", nil
		}
		return fmt.Sprintf("forgot the %s: Orbit starts with another bucket, and does not read the files in this one again",
			location), nil
	}
	// Offline, only the local attachment directory is readable; blobs in S3 are skipped.
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(cfg.Data.Attachments),
		files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
	dryRun := flags["--dry-run"]
	summary, err := imagecompression.CompressImages(ctx, database, uploads, dryRun, func(imagecompression.CompressSummary) {})
	if err != nil {
		return "", err
	}
	return summary.Report(dryRun), nil
}

// forgetFilesBucket is InstanceSettingsRepository::forget_files_bucket.
func forgetFilesBucket(ctx context.Context, database *db.Database, requestID string,
	now timestamp.Millis) (*objectstorage.BucketLocation, error) {
	var endpoint, bucket, prefix sql.NullString
	if err := database.Pool().QueryRowContext(ctx, "SELECT files_s3_endpoint, files_s3_bucket, files_s3_prefix FROM "+
		"instance_settings WHERE id = 1").Scan(&endpoint, &bucket, &prefix); err != nil {
		return nil, err
	}
	if !endpoint.Valid || !bucket.Valid {
		return nil, nil
	}
	location := objectstorage.BucketLocation{Endpoint: endpoint.String, Bucket: bucket.String, Prefix: prefix.String}
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET files_s3_endpoint = NULL, files_s3_bucket = NULL, "+
		"files_s3_prefix = NULL WHERE id = 1"); err != nil {
		return nil, err
	}
	if err := audit.RecordGlobal(ctx, tx, audit.Entry{Action: "instance.files_bucket_forgotten", Outcome: audit.Success,
		ResourceType: "installation", RequestID: requestID, Now: now, Metadata: map[string]any{
			"endpoint": location.Endpoint, "bucket": location.Bucket, "prefix": location.Prefix}}); err != nil {
		return nil, err
	}
	return &location, tx.Commit()
}

// resetData is reset_data: drops the schema (Postgres) or empties the file (SQLite), and deletes the attachments.
func resetData(ctx context.Context, cfg config.Config) error {
	if err := validateResetPaths(cfg); err != nil {
		return err
	}
	if cfg.Data.DatabaseURL != "" {
		// Opening takes the exclusive ownership lock, so a serving Orbit blocks the reset.
		database, err := openDatabase(ctx, cfg.Data, db.Exclusive)
		if err != nil {
			return err
		}
		defer database.Close()
		for _, statement := range []string{"DROP SCHEMA public CASCADE", "CREATE SCHEMA public"} {
			if _, err := database.Pool().ExecContext(ctx, statement); err != nil {
				return err
			}
		}
	} else if err := resetSQLiteFile(cfg.Data.Database); err != nil {
		return err
	}
	if err := os.RemoveAll(cfg.Data.Attachments); err != nil {
		return err
	}
	return nil
}

func resetSQLiteFile(path string) error {
	if err := os.MkdirAll(parentDirectory(path), 0o755); err != nil {
		return err
	}
	lock, err := db.LockDatabaseOwnership(path)
	if errors.Is(err, db.ErrOwned) {
		return fmt.Errorf("database is owned by a serving Orbit process: %s", path)
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := file.Truncate(0); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// validateResetPaths refuses a reset that would delete the database, the backups or the working directory with
// the attachments.
func validateResetPaths(cfg config.Config) error {
	unsafe := fmt.Errorf("unsafe attachment path for reset: %s", cfg.Data.Attachments)
	database, err := canonicalizeFuturePath(cfg.Data.Database)
	if err != nil {
		return err
	}
	attachments, err := canonicalizeFuturePath(cfg.Data.Attachments)
	if err != nil {
		return err
	}
	backups, err := canonicalizeFuturePath(cfg.Data.Backups)
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	if cwd, err = filepath.EvalSymlinks(cwd); err != nil {
		return err
	}
	if attachments == "/" || within(cwd, attachments) || within(database, attachments) || attachments == backups ||
		within(attachments, backups) || within(backups, attachments) {
		return unsafe
	}
	return nil
}

// within is Path::starts_with: path is base or below it.
func within(path, base string) bool {
	return path == base || strings.HasPrefix(path, strings.TrimSuffix(base, "/")+"/")
}

// canonicalizeFuturePath resolves path like canonicalize_future_path: the existing part through its symlinks,
// the missing rest as written. A ".." above the root is unsafe.
func canonicalizeFuturePath(path string) (string, error) {
	unsafe := fmt.Errorf("unsafe attachment path for reset: %s", path)
	absolute := path
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		absolute = cwd + "/" + path
	}
	var parts []string
	for _, part := range strings.Split(absolute, "/") {
		switch part {
		case "", ".":
		case "..":
			if len(parts) == 0 {
				return "", unsafe
			}
			parts = parts[:len(parts)-1]
		default:
			parts = append(parts, part)
		}
	}
	var missing []string
	for {
		existing := "/" + strings.Join(parts, "/")
		if _, err := os.Lstat(existing); err == nil {
			resolved, err := filepath.EvalSymlinks(existing)
			if err != nil {
				return "", err
			}
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return resolved, nil
		}
		if len(parts) == 0 {
			return "", unsafe
		}
		missing = append(missing, parts[len(parts)-1])
		parts = parts[:len(parts)-1]
	}
}

// databaseShell replaces this process with sqlite3 or psql, so Ctrl+C reaches only the shell. The Postgres
// password goes in PGPASSWORD, not the arguments, so other users cannot read it from the process list.
func databaseShell(data config.DataConfig) error {
	program, args, env := "sqlite3", []string{"sqlite3", data.Database}, os.Environ()
	if data.DatabaseURL != "" {
		u, err := url.Parse(data.DatabaseURL)
		if err != nil {
			return err
		}
		if password, set := u.User.Password(); set {
			env = append(env, "PGPASSWORD="+password)
			u.User = url.User(u.User.Username())
		}
		program, args = "psql", []string{"psql", u.String()}
	}
	failed := func(err error) error {
		return fmt.Errorf("could not start %s: %s. Is it installed?", program, err)
	}
	binary, err := exec.LookPath(program)
	if err != nil {
		return failed(errors.New("No such file or directory (os error 2)"))
	}
	err = syscall.Exec(binary, args, env)
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return failed(fmt.Errorf("%s (os error %d)", osErrorText(errno), int(errno)))
	}
	return failed(err)
}

// osErrorText is the error text for errno: the C strerror text with a capital first letter.
func osErrorText(errno syscall.Errno) string {
	text := errno.Error()
	if text == "" {
		return "errno " + strconv.Itoa(int(errno))
	}
	return strings.ToUpper(text[:1]) + text[1:]
}

func redactedConfig(cfg config.Config) string {
	proxies := make([]string, len(cfg.HTTP.TrustedProxies))
	for i, proxy := range cfg.HTTP.TrustedProxies {
		proxies[i] = proxy.String()
	}
	lines := []string{
		"ORBIT_ENV=" + cfg.Environment.String(),
		"ORBIT_BIND=" + cfg.HTTP.Bind.String(),
		fmt.Sprintf("ORBIT_PORT=%d", cfg.HTTP.Port),
		"ORBIT_PUBLIC_ORIGIN=" + cfg.HTTP.PublicOrigin,
		"ORBIT_TRUSTED_PROXIES=" + strings.Join(proxies, ","),
		fmt.Sprintf("ORBIT_SHUTDOWN_DELAY_SECONDS=%d", cfg.HTTP.ShutdownDelaySeconds),
		"ORBIT_DATABASE_PATH=" + cfg.Data.Database,
	}
	if cfg.Data.DatabaseURL != "" {
		lines = append(lines, "ORBIT_DATABASE_URL="+config.RedactDatabaseURL(cfg.Data.DatabaseURL))
	}
	r := cfg.RateLimits
	lines = append(lines,
		"ORBIT_ATTACHMENTS_PATH="+cfg.Data.Attachments,
		"ORBIT_BACKUPS_PATH="+cfg.Data.Backups,
		fmt.Sprintf("ORBIT_JOBS_CONCURRENCY=%d", cfg.Jobs.Concurrency),
		fmt.Sprintf("ORBIT_UPLOAD_MAX_FILE_BYTES=%d", cfg.Uploads.MaxFileBytes),
		fmt.Sprintf("ORBIT_UPLOAD_MAX_REQUEST_BYTES=%d", cfg.Uploads.MaxRequestBytes),
		fmt.Sprintf("ORBIT_RATE_LIMIT_AUTHENTICATION_PER_MINUTE=%d", r.AuthenticationPerMinute),
		fmt.Sprintf("ORBIT_RATE_LIMIT_RECOVERY_PER_MINUTE=%d", r.RecoveryPerMinute),
		fmt.Sprintf("ORBIT_RATE_LIMIT_INVITATION_PER_MINUTE=%d", r.InvitationPerMinute),
		fmt.Sprintf("ORBIT_RATE_LIMIT_UPLOAD_PER_MINUTE=%d", r.UploadPerMinute),
		fmt.Sprintf("ORBIT_RATE_LIMIT_GENERAL_PER_MINUTE=%d", r.GeneralPerMinute),
		fmt.Sprintf("ORBIT_RATE_LIMIT_WORKSPACE_MULTIPLIER=%d", r.WorkspaceMultiplier),
		fmt.Sprintf("ORBIT_RATE_LIMIT_ACCOUNT_EMAIL_COOLDOWN_SECONDS=%d", r.AccountEmailCooldownSeconds),
		fmt.Sprintf("ORBIT_RATE_LIMIT_ACCOUNT_EMAILS_PER_DAY=%d", r.AccountEmailsPerDay),
		fmt.Sprintf("ORBIT_RATE_LIMIT_INVITATION_EMAILS_PER_WORKSPACE_PER_DAY=%d", r.InvitationEmailsPerWorkspacePerDay),
		fmt.Sprintf("ORBIT_RATE_LIMIT_INVITATION_EMAILS_PER_INVITER_PER_DAY=%d", r.InvitationEmailsPerInviterPerDay),
	)
	if cfg.Metrics.Listen.IsValid() {
		lines = append(lines, "ORBIT_METRICS_LISTEN="+cfg.Metrics.Listen.String())
	} else {
		lines = append(lines, "# ORBIT_METRICS_LISTEN is not set: metrics are disabled")
	}
	lines = append(lines, "ORBIT_UPDATE_CHECK="+strconv.FormatBool(!cfg.NoUpdateCheck))
	lines = append(lines, redactedMailConfig(cfg.Mail)...)
	if cfg.AppKey != nil {
		lines = append(lines, "ORBIT_APP_KEY=[REDACTED]")
	}
	if b := cfg.Billing; b != nil {
		prices := make([]string, len(b.Plans))
		for i, plan := range b.Plans {
			prices[i] = plan.Key + ":" + plan.PriceID
		}
		lines = append(lines, "ORBIT_CLOUD=true", "ORBIT_STRIPE_SECRET_KEY=[REDACTED]",
			"ORBIT_STRIPE_WEBHOOK_SECRET=[REDACTED]", "ORBIT_STRIPE_PRICES="+strings.Join(prices, ","),
			fmt.Sprintf("ORBIT_TRIAL_DAYS=%d", b.Trial.Days), fmt.Sprintf("ORBIT_TRIAL_TASKS=%d", b.Trial.Tasks),
			fmt.Sprintf("ORBIT_TRIAL_PAGES=%d", b.Trial.Pages), fmt.Sprintf("ORBIT_TRIAL_MEMBERS=%d", b.Trial.Members))
	} else {
		lines = append(lines, "ORBIT_CLOUD=false")
	}
	if a := cfg.APNS; a != nil {
		lines = append(lines, "ORBIT_APNS_KEY=[REDACTED]", "ORBIT_APNS_KEY_ID="+a.KeyID, "ORBIT_APNS_TEAM_ID="+a.TeamID,
			"ORBIT_APNS_TOPIC="+a.Topic)
	} else {
		lines = append(lines, "# ORBIT_APNS_KEY is not set: no native iOS pushes")
	}
	if cfg.FCM != nil {
		lines = append(lines, "ORBIT_FCM_SERVICE_ACCOUNT=[REDACTED]")
	} else {
		lines = append(lines, "# ORBIT_FCM_SERVICE_ACCOUNT is not set: no native Android pushes")
	}
	instance := cfg.Instance.RedactedLines()
	if len(instance) == 0 {
		lines = append(lines, "# No instance settings are set by variables: Admin saves them")
	}
	return strings.Join(append(lines, instance...), "\n")
}

func redactedMailConfig(mail config.MailConfig) []string {
	cidrs := func(list []netip.Prefix) string {
		texts := make([]string, len(list))
		for i, prefix := range list {
			texts[i] = prefix.String()
		}
		return strings.Join(texts, ",")
	}
	lines := []string{
		"ORBIT_MAIL_ENABLED=" + strconv.FormatBool(mail.Enabled),
		"ORBIT_MAIL_SMTP_BIND=" + mail.SMTPBind.String(),
		fmt.Sprintf("ORBIT_MAIL_SMTP_PORT=%d", mail.SMTPPort),
		"ORBIT_MAIL_MODE=" + mail.Mode.String(),
		"ORBIT_MAIL_RELAY_CIDRS=" + cidrs(mail.RelayCIDRs),
		"ORBIT_MAIL_PROXY_CIDRS=" + cidrs(mail.ProxyCIDRs),
		fmt.Sprintf("ORBIT_MAIL_MAX_MESSAGE_BYTES=%d", mail.MaxMessageBytes),
		"ORBIT_MAIL_ACME_DIRECTORY=" + mail.ACMEDirectory,
	}
	optional := func(key string, value *string) {
		if value != nil {
			lines = append(lines, key+"="+*value)
		}
	}
	text := func(value string) *string {
		if value == "" {
			return nil
		}
		return &value
	}
	optional("ORBIT_MAIL_HOSTNAME", text(mail.Hostname))
	optional("ORBIT_MAIL_RELAY_AUTHSERV_ID", mail.RelayAuthservID)
	optional("ORBIT_MAIL_TLS_CERT", mail.TLSCert)
	optional("ORBIT_MAIL_TLS_KEY", mail.TLSKey)
	if mail.DNSResolver.IsValid() {
		optional("ORBIT_MAIL_DNS_RESOLVER", text(mail.DNSResolver.String()))
	}
	optional("ORBIT_MAIL_CONTENT_ORIGIN", mail.ContentOrigin)
	optional("ORBIT_MAIL_ACME_ROOT_CA", text(mail.ACMERootCA))
	return lines
}
