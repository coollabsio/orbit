package app

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
)

// health is the readiness registry with the checks of the server. Every check must pass
// for /health/ready to answer 200.
type health struct {
	checks map[string]func(ctx context.Context) error
}

type checkResult struct {
	Ready bool `json:"ready"`
}

// readinessReport is the /health/ready body: checks sorted by name (encoding/json sorts map keys).
type readinessReport struct {
	Ready  bool                   `json:"ready"`
	Checks map[string]checkResult `json:"checks"`
}

func (r readinessReport) failed() string {
	var names []string
	for name, check := range r.Checks {
		if !check.Ready {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// checkNames are all the readiness checks; a check that is not registered fails.
var checkNames = []string{"migrations", "database", "writable_storage", "scheduler", "critical_config", "accepting"}

func newHealth(cfg config.Config, database *db.Database, runner *db.Runner, draining *atomic.Bool) *health {
	return &health{checks: map[string]func(ctx context.Context) error{
		"migrations": func(ctx context.Context) error {
			pending, err := runner.Pending(ctx, database)
			// A newer release migrated the database during a rolling upgrade; this server serves until it is
			// replaced.
			var newer *db.SchemaNewerError
			if errors.As(err, &newer) {
				return nil
			}
			if err != nil {
				return err
			}
			if len(pending) > 0 {
				return errors.New("pending migrations")
			}
			return nil
		},
		"database": func(ctx context.Context) error {
			var one int64
			return database.Pool().QueryRowContext(ctx, "SELECT 1").Scan(&one)
		},
		"writable_storage": func(context.Context) error {
			if err := ensureWritableDirectory(cfg.Data.Attachments); err != nil {
				return err
			}
			return ensureWritableDirectory(cfg.Data.Backups)
		},
		"scheduler": func(ctx context.Context) error {
			var count int64
			if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(DISTINCT job_kind) FROM schedules WHERE enabled = 1 "+
				"AND job_kind IN ('workspace.retention', 'integrity.weekly')").Scan(&count); err != nil {
				return err
			}
			if count != 2 {
				return errors.New("critical production schedules are not initialized")
			}
			return jobs.NewScheduler(jobs.NewJobStore(database)).ValidateEnabled(ctx)
		},
		"critical_config": func(context.Context) error { return cfg.Validate() },
		"accepting": func(context.Context) error {
			if draining.Load() {
				return errors.New("the server is stopping")
			}
			return nil
		},
	}}
}

func (h *health) readiness(ctx context.Context) readinessReport {
	report := readinessReport{Ready: true, Checks: map[string]checkResult{}}
	for _, name := range checkNames {
		check, ok := h.checks[name]
		ready := ok && check(ctx) == nil
		report.Checks[name] = checkResult{Ready: ready}
		report.Ready = report.Ready && ready
	}
	return report
}
