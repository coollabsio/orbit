// Package admin is the instance admin surface (the /api/v1/admin settings, users, alerts, update and backup
// routes), the admin alerts and the update check.
package admin

import (
	"context"
	"log/slog"

	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// AlertKind is admin_alerts::AlertKind: its JSON, path and column value.
type AlertKind string

const (
	// The daily renewal of the mail certificate failed. Emailed.
	CertificateRenewalFailed AlertKind = "certificate_renewal_failed"
	// The mail certificate expires within 14 days.
	CertificateExpiring AlertKind = "certificate_expiring"
	// Orbit could not delete its DNS-01 TXT record at Cloudflare. Only an admin can end it (dismiss).
	DnsRecordLeft AlertKind = "dns_record_left"
	// A scheduled backup failed. Emailed.
	BackupFailed AlertKind = "backup_failed"
)

var alertKinds = []AlertKind{CertificateRenewalFailed, CertificateExpiring, DnsRecordLeft, BackupFailed}

// ParseAlertKind is AlertKind::parse.
func ParseAlertKind(value string) (AlertKind, bool) {
	for _, kind := range alertKinds {
		if string(kind) == value {
			return kind, true
		}
	}
	return "", false
}

// emailSubject is the subject of the email to the admins; "" for a kind that shows only in the app.
func (k AlertKind) emailSubject() string {
	switch k {
	case CertificateRenewalFailed:
		return "Orbit could not renew the mail certificate"
	case BackupFailed:
		return "An Orbit backup failed"
	}
	return ""
}

// link is the page in the web app where the admin fixes it.
func (k AlertKind) link() string {
	if k == BackupFailed {
		return "/admin/backups"
	}
	return "/admin/mail/server"
}

// AdminAlert is an open alert.
type AdminAlert struct {
	Kind AlertKind `json:"kind"`
	// What happened, for the admin.
	Message string `json:"message"`
	// The web app path where the admin fixes it.
	Link string `json:"link"`
	// When the alert opened (Unix milliseconds).
	CreatedAt int64 `json:"created_at"`
	// When the problem was seen last (Unix milliseconds).
	UpdatedAt int64 `json:"updated_at"`
}

// AdminAlerts are the problems the instance admins must know about. Each kind has at most one open alert.
type AdminAlerts struct {
	db     *db.Database
	mailer *mailer.Mailer
}

func NewAdminAlerts(database *db.Database, m *mailer.Mailer) *AdminAlerts {
	return &AdminAlerts{db: database, mailer: m}
}

// Raise opens the alert of kind, or updates the message of the open one. The first time an alert of an emailing
// kind opens, the admins get an email (once over all servers). A failure is logged: an alert never changes the
// result of the work that raised it.
func (a *AdminAlerts) Raise(ctx context.Context, kind AlertKind, message string) {
	if err := a.tryRaise(ctx, kind, message); err != nil {
		slog.Warn("admin alert not saved", "kind", string(kind), "error", err.Error())
	}
}

func (a *AdminAlerts) tryRaise(ctx context.Context, kind AlertKind, message string) error {
	now := timestamp.Now().Int64()
	tx, err := a.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO instance_alerts (kind, message, link, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $4) "+
		"ON CONFLICT (kind) DO UPDATE SET message = excluded.message, link = excluded.link, "+
		"updated_at = excluded.updated_at, "+
		"created_at = CASE WHEN instance_alerts.resolved_at IS NULL THEN instance_alerts.created_at "+
		"ELSE excluded.created_at END, "+
		"emailed_at = CASE WHEN instance_alerts.resolved_at IS NULL THEN instance_alerts.emailed_at "+
		"ELSE NULL END, "+
		"resolved_at = NULL", string(kind), message, kind.link(), now); err != nil {
		return err
	}
	// one server claims the email of the open alert
	email := false
	if kind.emailSubject() != "" {
		result, err := tx.ExecContext(ctx,
			"UPDATE instance_alerts SET emailed_at = $2 WHERE kind = $1 AND emailed_at IS NULL", string(kind), now)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		email = affected == 1
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if email {
		return a.emailAdmins(ctx, kind, message)
	}
	return nil
}

func (a *AdminAlerts) emailAdmins(ctx context.Context, kind AlertKind, message string) error {
	subject := kind.emailSubject()
	if a.mailer == nil || subject == "" {
		return nil
	}
	enabled, err := a.mailer.Enabled(ctx)
	if err != nil || !enabled {
		return err
	}
	rows, err := a.db.Pool().QueryContext(ctx, "SELECT email FROM users WHERE installation_admin = 1 "+
		"AND suspended_at IS NULL AND deleted_at IS NULL ORDER BY email")
	if err != nil {
		return err
	}
	defer rows.Close()
	var emails []string
	for rows.Next() {
		var email string
		if err := rows.Scan(&email); err != nil {
			return err
		}
		emails = append(emails, email)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	url := a.mailer.Link(kind.link())
	for _, email := range emails {
		a.mailer.SendLater(mailer.AdminAlert(email, subject, message, url))
	}
	return nil
}

// Resolve ends the open alert of kind, when the problem ended. A failure is logged.
func (a *AdminAlerts) Resolve(ctx context.Context, kind AlertKind) {
	if _, err := a.TryResolve(ctx, kind); err != nil {
		slog.Warn("admin alert not resolved", "kind", string(kind), "error", err.Error())
	}
}

// TryResolve ends the open alert of kind (an admin dismissed it). Reports whether one was open.
func (a *AdminAlerts) TryResolve(ctx context.Context, kind AlertKind) (bool, error) {
	tx, err := a.db.ImmediateTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx,
		"UPDATE instance_alerts SET resolved_at = $2 WHERE kind = $1 AND resolved_at IS NULL",
		string(kind), timestamp.Now().Int64())
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 1, tx.Commit()
}

// Open is the open alerts, newest first.
func (a *AdminAlerts) Open(ctx context.Context) ([]AdminAlert, error) {
	rows, err := a.db.Pool().QueryContext(ctx, "SELECT kind, message, link, created_at, updated_at "+
		"FROM instance_alerts WHERE resolved_at IS NULL ORDER BY created_at DESC, kind")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	alerts := []AdminAlert{}
	for rows.Next() {
		var alert AdminAlert
		var kind string
		if err := rows.Scan(&kind, &alert.Message, &alert.Link, &alert.CreatedAt, &alert.UpdatedAt); err != nil {
			return nil, err
		}
		parsed, ok := ParseAlertKind(kind)
		if !ok {
			continue
		}
		alert.Kind = parsed
		alerts = append(alerts, alert)
	}
	return alerts, rows.Err()
}

// RaiseBackupFailed and ResolveBackupFailed make AdminAlerts the objectstorage.BackupAlerts of scheduled backups.
func (a *AdminAlerts) RaiseBackupFailed(ctx context.Context, message string) {
	a.Raise(ctx, BackupFailed, message)
}

func (a *AdminAlerts) ResolveBackupFailed(ctx context.Context) { a.Resolve(ctx, BackupFailed) }
