package app

// D9b: the Asana, Linear and Trello imports (the services, their jobs and their steps of the notion.cleanup
// maintenance job).

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/coollabsio/orbit/server/internal/asana"
	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/importnotice"
	"github.com/coollabsio/orbit/server/internal/linear"
	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/trello"
)

func init() {
	register(func(m *Mount) error {
		notices := importnotice.New(m.DB, mailer.New(m.DB, m.Config.AppKey, m.Config.HTTP.PublicOrigin,
			m.Config.Instance.SMTP))
		// D9a's importers (Notion, Obsidian) tell the notices through the hook.
		hooks.ImportRunEnded = func(ctx context.Context, source string, importID id.ID) {
			notices.AfterRun(ctx, importnotice.Source(source), importID)
		}
		files := attachments.NewStore(m.DB, m.Uploads)
		var appKey *[32]byte
		if m.Config.AppKey != nil {
			appKey = (*[32]byte)(m.Config.AppKey)
		}
		mockPort, mocked := taskimport.DevMockPort(m.Config)
		mock := "http://127.0.0.1:" + strconv.Itoa(int(mockPort))

		// The cleanup steps run in this order (maintenanceOrder): Notion (D9a), Asana, Linear, Trello, Obsidian, Orbit.
		asanaClient := asana.DefaultClientConfig()
		if mocked {
			asanaClient.Endpoint = mock + "/asana/api/1.0"
			asanaClient.LoopbackFilePort = mockPort
			asanaClient.RequestsPerSecond = 0
		}
		asanaImports := asana.NewService(m.DB, files, m.Jobs, asana.Settings{Client: asanaClient, AppKey: appKey,
			MaxFileBytes: m.Config.Uploads.MaxFileBytes})
		asana.Register(m.Router, m.Auth, asanaImports)
		if err := m.Job(asana.ScanJobKind(), importHandler(asana.ScanJob, func(ctx context.Context,
			importID id.ID, run taskimport.JobRun) error {
			return asanaImports.AfterAttempt(ctx, importID, run, asanaImports.RunScan(ctx, importID, run))
		})); err != nil {
			return err
		}
		if err := m.Job(asana.ImportJobKind(), importHandler(asana.ImportJob, func(ctx context.Context,
			importID id.ID, run taskimport.JobRun) error {
			result := asanaImports.AfterAttempt(ctx, importID, run, asanaImports.RunImport(ctx, importID, run))
			notices.AfterRun(ctx, importnotice.Asana, importID)
			return result
		})); err != nil {
			return err
		}
		m.MaintenanceStep(ImportCleanup, "Asana import cleanup failed", func(ctx context.Context) error {
			_, err := asanaImports.ExpireStale(ctx, timestamp.Now())
			return err
		})

		linearClient := linear.DefaultClientConfig()
		if mocked {
			linearClient.Endpoint = mock + "/linear/graphql"
			linearClient.LoopbackFilePort = mockPort
			linearClient.RequestsPerSecond = 0
		}
		linearImports := linear.NewService(m.DB, files, m.Jobs, linear.Settings{Client: linearClient, AppKey: appKey,
			MaxFileBytes: m.Config.Uploads.MaxFileBytes})
		linear.Register(m.Router, m.Auth, linearImports)
		if err := m.Job(linear.ScanJobKind(), importHandler(linear.ScanJob, func(ctx context.Context,
			importID id.ID, run taskimport.JobRun) error {
			return linearImports.AfterAttempt(ctx, importID, run, linearImports.RunScan(ctx, importID, run))
		})); err != nil {
			return err
		}
		if err := m.Job(linear.ImportJobKind(), importHandler(linear.ImportJob, func(ctx context.Context,
			importID id.ID, run taskimport.JobRun) error {
			result := linearImports.AfterAttempt(ctx, importID, run, linearImports.RunImport(ctx, importID, run))
			notices.AfterRun(ctx, importnotice.Linear, importID)
			return result
		})); err != nil {
			return err
		}
		m.MaintenanceStep(ImportCleanup, "Linear import cleanup failed", func(ctx context.Context) error {
			_, err := linearImports.ExpireStale(ctx, timestamp.Now())
			return err
		})

		trelloClient := trello.DefaultClientConfig()
		if mocked {
			trelloClient.BaseURL = mock + "/trello/1"
			trelloClient.LoopbackFilePort = mockPort
			trelloClient.RequestsPerSecond = 0
		}
		trelloImports := trello.NewService(m.DB, files, m.Jobs, trello.Settings{Client: trelloClient, AppKey: appKey,
			MaxFileBytes: m.Config.Uploads.MaxFileBytes})
		trello.Register(m.Router, m.Auth, trelloImports)
		if err := m.Job(trello.ScanJobKind(), importHandler(trello.ScanJob, func(ctx context.Context,
			importID id.ID, run taskimport.JobRun) error {
			return trelloImports.AfterAttempt(ctx, importID, run, trelloImports.RunScan(ctx, importID, run))
		})); err != nil {
			return err
		}
		if err := m.Job(trello.ImportJobKind(), importHandler(trello.ImportJob, func(ctx context.Context,
			importID id.ID, run taskimport.JobRun) error {
			result := trelloImports.AfterAttempt(ctx, importID, run, trelloImports.RunImport(ctx, importID, run))
			notices.AfterRun(ctx, importnotice.Trello, importID)
			return result
		})); err != nil {
			return err
		}
		m.MaintenanceStep(ImportCleanup, "Trello import cleanup failed", func(ctx context.Context) error {
			_, err := trelloImports.ExpireStale(ctx, timestamp.Now())
			return err
		})
		return nil
	})
}

// importHandler reads the import id of a scan or import job's payload ({"import_id": "…"}); a payload without
// one is a permanent "invalid <kind> payload" error.
func importHandler(kind string, run func(ctx context.Context, importID id.ID, run taskimport.JobRun) error) jobs.Handler {
	return func(ctx context.Context, job jobs.JobContext) error {
		var payload struct {
			ImportID *string `json:"import_id"`
		}
		var importID id.ID
		err := json.Unmarshal(job.Job.Payload, &payload)
		if err == nil && payload.ImportID != nil {
			importID, err = id.Parse(*payload.ImportID)
		}
		if err != nil || payload.ImportID == nil {
			return jobs.Permanent("invalid " + kind + " payload")
		}
		return run(ctx, importID, taskimport.RunOf(job))
	}
}
