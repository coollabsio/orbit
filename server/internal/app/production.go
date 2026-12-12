package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/platform/integrity"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/objectstorage"
)

// The built-in maintenance jobs of initialize_production_services. WorkspaceRetention and ImportCleanup run the
// steps that domains add with Mount.MaintenanceStep.
const (
	// WorkspaceRetention runs daily: expired workspace exports (D10), workspace retention (D2), OAuth clients
	// (D1).
	WorkspaceRetention = "workspace.retention"
	// ImportCleanup runs hourly: it expires and fails stale imports of every source (D9a, D9b). Its stored kind
	// keeps the old name notion.cleanup.
	ImportCleanup   = "notion.cleanup"
	integrityWeekly = "integrity.weekly"
	scheduledBackup = "backup.scheduled"
	searchTextFill  = databases.SearchTextJob
	cellKeysFill    = databases.CellKeysJob
	computedFill    = databases.ComputedValuesJob
	// searchIndexFill indexes items written before the unified search indexes existed (hourly, and first at
	// startup), until every source is done.
	searchIndexFill = "search.index_fill"
	// SQLite planner statistics of the tables whose size moved (db.Database.RefreshStatistics); nothing on
	// Postgres.
	statisticsRefresh = "database.statistics"
)

// schedules are the instance-wide schedules that every server ensures at startup, in this order. The
// handlers of the mail and search kinds come from their domains (Mount.Job with maintenanceKind).
var schedules = []struct {
	kind    string
	cadence time.Duration
}{
	{WorkspaceRetention, 24 * time.Hour},
	{integrityWeekly, 7 * 24 * time.Hour},
	{scheduledBackup, time.Hour},
	{ImportCleanup, time.Hour},
	{"mail.dns_check", 10 * time.Minute},
	{"mail.send_sweep", 5 * time.Minute},
	{"mail.send_policy", 24 * time.Hour},
	{"mail.purge", 24 * time.Hour},
	{"mail.certificate.renew", 24 * time.Hour},
	{searchTextFill, time.Hour},
	{searchIndexFill, time.Hour},
	{cellKeysFill, time.Hour},
	{computedFill, time.Hour},
	{statisticsRefresh, time.Hour},
}

// maintenanceKind is the policy of every scheduled maintenance job: one at a time on the cluster.
func maintenanceKind(name string) jobs.JobKind { return jobs.NewJobKind(name).WithConcurrencyLimit(1) }

func integrityKind() jobs.JobKind {
	return jobs.NewJobKind(integrityWeekly).WithRetryPolicy(1, nil).WithConcurrencyLimit(1)
}

// registerBuiltinJobs adds the handlers that app owns. integrityFailed is closed when the weekly full check
// finds damage: the server then stops.
func (a *App) registerBuiltinJobs(m *Mount, integrityFailed func()) error {
	checks := integrity.NewService(a.database)
	alerts := m.BackupAlerts
	if alerts == nil {
		alerts = loggedBackupAlerts{}
	}
	retention, err := m.orderedSteps(WorkspaceRetention)
	if err != nil {
		return err
	}
	importCleanup, err := m.orderedSteps(ImportCleanup)
	if err != nil {
		return err
	}
	register := []struct {
		kind    jobs.JobKind
		handler jobs.Handler
	}{
		{maintenanceKind(WorkspaceRetention), steps(retention)},
		{integrityKind(), func(ctx context.Context, _ jobs.JobContext) error {
			err := checks.Full(ctx)
			if err == nil {
				return nil
			}
			var checkError *integrity.Error
			if errors.As(err, &checkError) && checkError.Busy {
				return jobs.Retryable(err.Error())
			}
			integrityFailed()
			return jobs.Permanent(err.Error())
		}},
		{maintenanceKind(ImportCleanup), steps(importCleanup)},
		{maintenanceKind(statisticsRefresh), func(ctx context.Context, _ jobs.JobContext) error {
			tables, err := a.database.RefreshStatistics(ctx)
			if err != nil {
				return jobs.Retryable("refreshing planner statistics failed: " + err.Error())
			}
			if len(tables) > 0 {
				slog.InfoContext(ctx, "refreshed planner statistics", "tables", tables)
			}
			return nil
		}},
		{maintenanceKind(scheduledBackup), func(ctx context.Context, _ jobs.JobContext) error {
			if err := objectstorage.RunScheduledBackup(ctx, a.database, m.Backups, &a.config.Instance,
				alerts); err != nil {
				return jobs.Retryable(err.Error())
			}
			return nil
		}},
	}
	for _, r := range register {
		if err := m.Job(r.kind, r.handler); err != nil {
			return err
		}
	}
	return nil
}

func steps(list []maintenanceStep) jobs.Handler {
	return func(ctx context.Context, _ jobs.JobContext) error {
		for _, s := range list {
			if err := s.run(ctx); err != nil {
				return jobs.Retryable(s.failure)
			}
		}
		return nil
	}
}

// ensureSchedules adds the built-in schedules unless they exist, retires the old backup.daily schedule, and
// decodes every enabled schedule.
func (a *App) ensureSchedules(ctx context.Context) error {
	now, err := a.jobs.DatabaseNow(ctx)
	if err != nil {
		return err
	}
	for i, s := range schedules {
		kind := maintenanceKind(s.kind)
		if s.kind == integrityWeekly {
			kind = integrityKind()
		}
		if err := a.scheduler.Ensure(ctx, jobs.IntervalSchedule(kind, json.RawMessage("{}"), s.cadence, now)); err != nil {
			return err
		}
		// After the first schedule: backups now run from backup.scheduled.
		if i == 0 {
			pool := a.database.Pool()
			if _, err := pool.ExecContext(ctx, "UPDATE schedules SET enabled = 0 WHERE job_kind = 'backup.daily'"); err != nil {
				return err
			}
			if _, err := pool.ExecContext(ctx, "DELETE FROM jobs WHERE kind = 'backup.daily'"); err != nil {
				return err
			}
		}
	}
	return a.scheduler.ValidateEnabled(ctx)
}

// loggedBackupAlerts stands in for the admin alerts until D1 sets Mount.BackupAlerts.
type loggedBackupAlerts struct{}

func (loggedBackupAlerts) RaiseBackupFailed(_ context.Context, message string) {
	slog.Warn("scheduled backup failed", "error", message)
}

func (loggedBackupAlerts) ResolveBackupFailed(context.Context) {}

var errStoppedEarly = errors.New("background service stopped after shutdown")

// serviceError is joined_service_error: a service that ended before shutdown stops the server.
func serviceError(name string, err error) error {
	if err == nil {
		return errStoppedEarly
	}
	return fmt.Errorf("%s: %w", name, err)
}
