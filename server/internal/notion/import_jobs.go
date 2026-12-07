package notion

// The job kinds, the notion.scan job, the job-level failure rules, the cleanup and the trash of
// unfilled pages.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Job kind names.
const (
	ScanJob   = "notion.scan"
	ImportJob = "notion.import"
)

// ScanJobKind and ImportJobKind: two at a time on all servers and one per workspace while another workspace waits
// (defaults; Admin can change them), a few retries for Notion outages.
func ScanJobKind() jobs.JobKind   { return notionJobKind(ScanJob) }
func ImportJobKind() jobs.JobKind { return notionJobKind(ImportJob) }

func notionJobKind(name string) jobs.JobKind {
	return jobs.NewJobKind(name).
		WithConcurrencyLimit(2).
		WithWorkspaceLimit(1).
		WithRetryPolicy(5, []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute}).
		WithSensitiveFields("token")
}

// JobRun is one job attempt. The handler's ctx ends on server shutdown (the job resumes
// later). LastAttempt turns a transient Notion failure into a failed import instead of a retry.
type JobRun struct {
	LastAttempt bool
}

// ScanHandler is the notion.scan job handler (register_jobs).
func (s *NotionImportService) ScanHandler() jobs.Handler {
	return jobHandler(ScanJob, func(ctx context.Context, importID id.ID, run JobRun) error {
		return s.AfterAttempt(ctx, importID, run, s.RunScan(ctx, importID, run))
	})
}

// ImportHandler is the notion.import job handler (register_jobs): after each run it tells the import notices.
func (s *NotionImportService) ImportHandler() jobs.Handler {
	return jobHandler(ImportJob, func(ctx context.Context, importID id.ID, run JobRun) error {
		result := s.AfterAttempt(ctx, importID, run, s.RunImport(ctx, importID, run))
		hooks.ImportRunEnded(ctx, "notion", importID)
		return result
	})
}

// jobHandler reads {"import_id": "…"} (payload_import_id) or fails with "invalid <kind> payload".
func jobHandler(kind string, run func(ctx context.Context, importID id.ID, run JobRun) error) jobs.Handler {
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
		return run(ctx, importID, JobRun{LastAttempt: job.Claim.Attempt >= job.Job.MaxAttempts})
	}
}

// failureKind says why one page could not be imported, and what that means for the import (Failure).
type failureKind int

const (
	// interrupted: server shutdown; the job is requeued and resumes, it never fails the import.
	interrupted failureKind = iota
	// pageFailed: record on the page and continue.
	pageFailed
	// fatal: stop the import (revoked token, lost access, missing destination).
	fatal
	// transient: Notion is overloaded or unreachable; retry the job later.
	transient
)

type failure struct {
	kind    failureKind
	message string
}

func (f *failure) Error() string { return f.message }

func pageFailure(message string) error  { return &failure{kind: pageFailed, message: message} }
func fatalFailure(message string) error { return &failure{kind: fatal, message: message} }

// failureOf is the From impls of Failure: a *failure stays, a NotionError maps by kind, and anything else is a
// database error (retry later).
func failureOf(err error) *failure {
	var f *failure
	if errors.As(err, &f) {
		return f
	}
	var notionErr *NotionError
	if errors.As(err, &notionErr) {
		switch {
		case notionErr.Kind == KindUnauthorized:
			return &failure{kind: fatal, message: "The Notion token was revoked or is no longer valid."}
		case notionErr.Kind == KindBlocked:
			return &failure{kind: fatal, message: "Notion blocked API access for this token."}
		case notionErr.Kind == KindRateLimited, notionErr.Kind == KindHTTP,
			notionErr.Kind == KindAPI && notionErr.Status >= 500:
			return &failure{kind: transient, message: notionErr.Error()}
		}
		return &failure{kind: pageFailed, message: notionErr.Error()}
	}
	return &failure{kind: transient, message: "database error: " + err.Error()}
}

// isPageFailure is `Err(error) => match Failure::from(error) { Failure::Page(_) => …` for a Notion error.
func isPageFailure(err error) bool { return failureOf(err).kind == pageFailed }

func retryable(err error) error { return jobs.Retryable(err.Error()) }

// ExpireStale expires scanned imports that were not started within 24 hours and fails active imports that made no
// progress for 24 hours; both lose their token. Returns the rows changed.
func (s *NotionImportService) ExpireStale(ctx context.Context, now timestamp.Millis) (int64, error) {
	readyCutoff := now.Int64() - ReadyTTL.Milliseconds()
	stalledCutoff := now.Int64() - stalledAfter.Milliseconds()
	expired, err := s.exec(ctx, "UPDATE notion_imports SET status = 'expired', token_ciphertext = NULL, "+
		"error = 'The import was not started within 24 hours.', updated_at = $1 "+
		"WHERE status = 'ready' AND updated_at < $2", now, readyCutoff)
	if err != nil {
		return 0, err
	}
	stalled, err := s.exec(ctx, "UPDATE notion_imports SET status = 'failed', token_ciphertext = NULL, "+
		"error = 'The import stopped making progress.', updated_at = $1 "+
		"WHERE status IN "+activeStatuses+" AND updated_at < $2", now, stalledCutoff)
	if err != nil {
		return 0, err
	}
	dead, err := s.failImportsWithDeadJobs(ctx)
	if err != nil {
		return 0, err
	}
	return expired + stalled + dead, nil
}

// AfterAttempt: when a job attempt that was not interrupted by shutdown fails for the last time, the job is about
// to go dead: finish the import now (failed, token deleted, unfilled pages trashed) instead of leaving it active
// until the stall rule.
func (s *NotionImportService) AfterAttempt(ctx context.Context, importID id.ID, run JobRun, result error) error {
	if result != nil && run.LastAttempt && ctx.Err() == nil {
		if err := s.failOpenImport(context.WithoutCancel(ctx), importID, repeatedErrorsText); err != nil {
			slog.Warn("Notion import could not be finalized", "import_id", importID.String(), "error", result,
				"cleanup", err)
		}
	}
	return result
}

// failImportsWithDeadJobs fails active imports whose job is dead (for example its lease expired on the final
// attempt after a crash) and that have no live job left. Returns the imports finished.
func (s *NotionImportService) failImportsWithDeadJobs(ctx context.Context) (int64, error) {
	kinds := "('" + ScanJob + "', '" + ImportJob + "')"
	ids, err := queryStrings(ctx, s.db.Pool(), "SELECT id FROM notion_imports WHERE status IN "+activeStatuses+" "+
		"AND EXISTS (SELECT 1 FROM jobs WHERE jobs.kind IN "+kinds+" AND jobs.state = 'dead' "+
		"AND "+s.importIDOfJob()+" = notion_imports.id) "+
		"AND NOT EXISTS (SELECT 1 FROM jobs WHERE jobs.kind IN "+kinds+" AND jobs.state IN ('queued', 'running') "+
		"AND "+s.importIDOfJob()+" = notion_imports.id)")
	if err != nil {
		return 0, err
	}
	var finished int64
	for _, raw := range ids {
		importID, err := id.Parse(raw)
		if err != nil {
			continue
		}
		if err := s.failOpenImport(ctx, importID, repeatedErrorsText); err != nil {
			return 0, err
		}
		finished++
	}
	return finished, nil
}

// failOpenImport trashes the unfilled pages of an open import, then fails it and deletes its token.
func (s *NotionImportService) failOpenImport(ctx context.Context, importID id.ID, message string) error {
	var status string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT status FROM notion_imports WHERE id = $1", importID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch NotionImportStatus(status) {
	case StatusScanning, StatusReady, StatusQueued, StatusImporting:
	default:
		return nil
	}
	if _, err := s.trashUnfilledPages(ctx, importID); err != nil {
		return err
	}
	return s.finish(ctx, importID, "failed", &message)
}

// status is the import's status, nil when it is gone.
func (s *NotionImportService) status(ctx context.Context, importID id.ID) (*string, error) {
	var status string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT status FROM notion_imports WHERE id = $1", importID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &status, nil
}

// RunScan is the notion.scan job: it lists pages and data sources and stores the tree.
func (s *NotionImportService) RunScan(ctx context.Context, importID id.ID, run JobRun) error {
	dbctx := context.WithoutCancel(ctx)
	var (
		status     string
		ciphertext []byte
	)
	err := s.db.Pool().QueryRowContext(dbctx, "SELECT status, token_ciphertext FROM notion_imports WHERE id = $1",
		importID).Scan(&status, &ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return retryable(err)
	}
	if status != string(StatusScanning) {
		return nil
	}
	client, message := s.clientFor(ciphertext)
	if client == nil {
		if err := s.finish(dbctx, importID, "failed", &message); err != nil {
			return retryable(err)
		}
		return nil
	}
	// Stops the scan on shutdown or when the import left scanning (cancelled, expired) (ScanRun).
	stop := func() bool {
		if ctx.Err() != nil {
			return true
		}
		current, err := s.status(dbctx, importID)
		// A database hiccup is not a reason to stop; the next check sees it again.
		return err == nil && (current == nil || *current != string(StatusScanning))
	}
	// The requests run to the end; stop sees the shutdown between them.
	tree, err := buildTree(dbctx, client, stop)
	switch {
	case err != nil:
		return s.jobFailure(ctx, importID, failureOf(err), run)
	case tree == nil && ctx.Err() != nil:
		return jobs.Retryable("interrupted by shutdown")
	case tree == nil:
		// Cancelled (or expired) while scanning.
		return nil
	}
	encoded, err := jsonx.Marshal(tree)
	if err != nil {
		return retryable(err)
	}
	if _, err := s.db.Pool().ExecContext(dbctx, "UPDATE notion_imports SET status = 'ready', tree_json = $1, "+
		"updated_at = $2 WHERE id = $3 AND status = 'scanning'", string(encoded), timestamp.Now(),
		importID); err != nil {
		return retryable(err)
	}
	return nil
}

// RunImport is the notion.import job: pass 1 creates the pages, pass 2 fills them. A failed or cancelled import
// trashes the pages it created but did not fill.
func (s *NotionImportService) RunImport(ctx context.Context, importID id.ID, run JobRun) error {
	dbctx := context.WithoutCancel(ctx)
	if err := s.importRun(ctx, importID, run); err != nil {
		if err := s.jobFailure(ctx, importID, failureOf(err), run); err != nil {
			return err
		}
	}
	status, err := s.status(dbctx, importID)
	if err != nil {
		return retryable(err)
	}
	if status != nil && (*status == string(StatusFailed) || *status == string(StatusCancelled)) {
		if _, err := s.trashUnfilledPages(dbctx, importID); err != nil {
			return retryable(err)
		}
	}
	return nil
}

func (s *NotionImportService) jobFailure(ctx context.Context, importID id.ID, f *failure, run JobRun) error {
	cancelled := ctx.Err() != nil
	switch {
	case f.kind == interrupted:
		return jobs.Retryable("interrupted by shutdown")
	case f.kind == transient && !run.LastAttempt && !cancelled:
		slog.Warn("Notion import will retry", "import_id", importID.String(), "error", f.message)
		return jobs.Retryable(f.message)
	case f.kind == transient && cancelled:
		// Shutdown cut a request short: resume later instead of failing.
		return jobs.Retryable(f.message)
	}
	dbctx := context.WithoutCancel(ctx)
	// Trash first, so a client that stops polling at failed sees the final report.
	if _, err := s.trashUnfilledPages(dbctx, importID); err != nil {
		return retryable(err)
	}
	if err := s.finish(dbctx, importID, "failed", &f.message); err != nil {
		return retryable(err)
	}
	return nil
}

// trashUnfilledPages moves the pages that pass 1 created and pass 2 never filled (items still created) to the
// trash, one batch per topmost such page, as the importing member (audited as page.deleted). A subtree is kept
// when any live page in it has content or is not one of these pages (e.g. a page someone moved under it).
// Idempotent; returns the pages trashed.
func (s *NotionImportService) trashUnfilledPages(ctx context.Context, importID id.ID) (int64, error) {
	var workspaceRaw, userRaw string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT workspace_id, user_id FROM notion_imports WHERE id = $1",
		importID).Scan(&workspaceRaw, &userRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	workspaceID, err := id.Parse(workspaceRaw)
	if err != nil {
		return 0, nil
	}
	userID, err := id.Parse(userRaw)
	if err != nil {
		return 0, nil
	}
	type unfilledPage struct {
		notionID string
		parent   *string
		pageID   string
	}
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT notion_id, parent_notion_id, page_id FROM "+
		"notion_import_items WHERE import_id = $1 AND status = 'created' AND page_id IS NOT NULL ORDER BY position",
		importID)
	if err != nil {
		return 0, err
	}
	var unfilled []unfilledPage
	for rows.Next() {
		var page unfilledPage
		if err := rows.Scan(&page.notionID, &page.parent, &page.pageID); err != nil {
			rows.Close()
			return 0, err
		}
		unfilled = append(unfilled, page)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	unfilledIDs := make(map[string]bool, len(unfilled))
	for _, page := range unfilled {
		unfilledIDs[page.notionID] = true
	}
	requestID := "notion-import-" + importID.String()
	var trashed int64
	for _, item := range unfilled {
		if item.parent != nil && unfilledIDs[*item.parent] {
			continue // Goes with its unfilled parent.
		}
		pageID, err := id.Parse(item.pageID)
		if err != nil {
			continue
		}
		// (version, live pages in the subtree, of which kept: filled or not ours)
		var (
			version    *int64
			size, kept int64
		)
		if err := s.db.Pool().QueryRowContext(ctx, "WITH RECURSIVE subtree(id) AS ( "+
			"SELECT id FROM pages WHERE id = $1 AND deleted_at IS NULL "+
			"UNION ALL "+
			"SELECT pages.id FROM pages JOIN subtree ON pages.parent_id = subtree.id "+
			"WHERE pages.deleted_at IS NULL "+
			") "+
			"SELECT (SELECT version FROM pages WHERE id = $2), COUNT(*), "+
			"CAST(COALESCE(SUM(CASE WHEN pages.content_json <> '[]' OR pages.id NOT IN ( "+
			"SELECT page_id FROM notion_import_items "+
			"WHERE import_id = $3 AND status = 'created' AND page_id IS NOT NULL) "+
			"THEN 1 ELSE 0 END), 0) AS BIGINT) "+
			"FROM pages WHERE pages.id IN (SELECT id FROM subtree)",
			item.pageID, item.pageID, importID).Scan(&version, &size, &kept); err != nil {
			return 0, err
		}
		if version == nil || *version < 0 || size == 0 || kept > 0 {
			continue
		}
		err = s.pages.Delete(ctx, workspaceID, pageID, userID, uint64(*version), requestID, timestamp.Now())
		switch {
		case err == nil:
			trashed += size
		// Filled, trashed or moved away meanwhile, or the member lost access: keep it.
		case pages.IsUnavailable(err):
			return 0, err
		}
	}
	if trashed > 0 {
		slog.Info("Notion import trashed unfilled pages", "import_id", importID.String(), "pages", trashed)
	}
	return trashed, nil
}
