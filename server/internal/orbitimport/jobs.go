package orbitimport

// The job kinds, the orbit.fetch and orbit.import jobs, the plan, the item steps and the
// links of every record an import creates.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/custompages"
	"github.com/coollabsio/orbit/server/internal/notion"
	"github.com/coollabsio/orbit/server/internal/obsidian"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/workspaceexport"
)

// Job kind names.
const (
	FetchJob  = "orbit.fetch"
	ImportJob = "orbit.import"
)

// FetchJobKind and ImportJobKind are the job kinds of the two job names.
func FetchJobKind() jobs.JobKind  { return taskimport.JobKind(FetchJob) }
func ImportJobKind() jobs.JobKind { return taskimport.JobKind(ImportJob) }

// FetchHandler is the orbit.fetch job handler (register_jobs).
func (s *Service) FetchHandler() jobs.Handler {
	return jobHandler(FetchJob, func(ctx context.Context, importID id.ID, run taskimport.JobRun) error {
		return s.afterAttempt(ctx, importID, run, s.RunFetch(ctx, importID, run))
	})
}

// ImportHandler is the orbit.import job handler (register_jobs).
func (s *Service) ImportHandler() jobs.Handler {
	return jobHandler(ImportJob, func(ctx context.Context, importID id.ID, run taskimport.JobRun) error {
		return s.afterAttempt(ctx, importID, run, s.RunImport(ctx, importID, run))
	})
}

// jobHandler reads {"import_id": "…"} (payload_import_id) or fails with "invalid <kind> payload".
func jobHandler(kind string, run func(ctx context.Context, importID id.ID, run taskimport.JobRun) error) jobs.Handler {
	return func(ctx context.Context, job jobs.JobContext) error {
		var payload map[string]any
		var importID id.ID
		err := json.Unmarshal(job.Job.Payload, &payload)
		raw, isText := payload["import_id"].(string)
		if err == nil && isText {
			importID, err = id.Parse(raw)
		}
		if err != nil || !isText {
			return jobs.Permanent("invalid " + kind + " payload")
		}
		return run(ctx, importID, taskimport.RunOf(job))
	}
}

// afterAttempt: when an attempt that was not stopped by shutdown fails for the last time, the import fails now.
func (s *Service) afterAttempt(ctx context.Context, importID id.ID, run taskimport.JobRun, result error) error {
	if result != nil && run.LastAttempt && ctx.Err() == nil {
		if err := s.finish(context.WithoutCancel(ctx), importID, "failed", ptr(repeatedErrorsText)); err != nil {
			slog.Warn("Orbit import could not be finalized", "import_id", importID.String(), "error", result,
				"cleanup", err)
		}
	}
	return result
}

// failureOf is the From impls of Failure: an ArchiveError is fatal, a ClientError maps by kind, the rest as
// taskimport.FailureOf (a task store error is an item failure, a database error is transient).
func failureOf(err error) *taskimport.Failure {
	var archiveErr *ArchiveError
	if errors.As(err, &archiveErr) {
		return taskimport.FatalFailure(archiveErr.Error())
	}
	var clientErr *ClientError
	if errors.As(err, &clientErr) {
		switch clientErr.kind {
		case clientUnreachable, clientNotReady:
			return taskimport.TransientFailure(clientErr.Error())
		case clientTokenInvalid:
			return taskimport.FatalFailure("The API token was revoked or is no longer valid.")
		case clientScopeMissing:
			return taskimport.FatalFailure("The API token lost its export scope.")
		case clientForbidden:
			return taskimport.FatalFailure("The token's creator may no longer export the source workspace.")
		}
		return taskimport.FatalFailure(clientErr.Error())
	}
	return taskimport.FailureOf(err)
}

// RunFetch is the orbit.fetch job: starts and waits for the remote export, downloads it, reads the manifest and
// builds the tree.
func (s *Service) RunFetch(ctx context.Context, importID id.ID, run taskimport.JobRun) error {
	if err := s.fetch(ctx, importID); err != nil {
		return s.jobFailure(ctx, importID, failureOf(err), run)
	}
	return nil
}

// RunImport is the orbit.import job.
func (s *Service) RunImport(ctx context.Context, importID id.ID, run taskimport.JobRun) error {
	if err := s.runImport(ctx, importID); err != nil {
		return s.jobFailure(ctx, importID, failureOf(err), run)
	}
	return nil
}

func (s *Service) jobFailure(ctx context.Context, importID id.ID, failure *taskimport.Failure,
	run taskimport.JobRun) error {
	cancelled := ctx.Err() != nil
	switch {
	case failure.Kind == taskimport.Interrupted:
		return jobs.Retryable("interrupted by shutdown")
	case failure.Kind == taskimport.Transient && !run.LastAttempt && !cancelled:
		slog.Warn("Orbit import will retry", "import_id", importID.String(), "error", failure.Message)
		return jobs.Retryable(failure.Message)
	case failure.Kind == taskimport.Transient && cancelled:
		return jobs.Retryable(failure.Message)
	}
	if err := s.finish(context.WithoutCancel(ctx), importID, "failed", &failure.Message); err != nil {
		return taskimport.Retryable(err)
	}
	return nil
}

func (s *Service) fetch(jobCtx context.Context, importID id.ID) error {
	ctx := context.WithoutCancel(jobCtx)
	var (
		rawWorkspace, rawUser, status, sourceKind string
		mode, sourceURL, remoteExportID, location *string
		ciphertext                                []byte
		createdAt                                 int64
	)
	err := s.db.Pool().QueryRowContext(ctx, "SELECT workspace_id, user_id, status, mode, source_kind, source_url, "+
		"token_ciphertext, remote_export_id, archive_location, created_at FROM orbit_imports WHERE id = $1",
		importID).Scan(&rawWorkspace, &rawUser, &status, &mode, &sourceKind, &sourceURL, &ciphertext,
		&remoteExportID, &location, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if status != "scanning" {
		return nil
	}
	workspaceID, err := taskimport.ParseStoredID(rawWorkspace)
	if err != nil {
		return err
	}
	userID, err := taskimport.ParseStoredID(rawUser)
	if err != nil {
		return err
	}
	tokenMode, hasTokenMode := parseMode(mode)
	var stored *obsidian.Location
	if location != nil {
		if parsed, ok := obsidian.ParseLocation(*location); ok {
			stored = &parsed
		}
	}

	if stored == nil {
		if !hasTokenMode {
			return taskimport.FatalFailure(invalidStoredText)
		}
		client, message := s.clientFor(sourceURL, ciphertext)
		if client == nil {
			return taskimport.FatalFailure(message)
		}
		var exportID string
		if remoteExportID != nil {
			exportID = *remoteExportID
		} else {
			export, err := client.StartExport(jobCtx, tokenMode)
			if err != nil {
				return err
			}
			if export.Mode != tokenMode {
				return taskimport.FatalFailure("The other instance started an export of another mode.")
			}
			if _, err := s.exec(ctx, "UPDATE orbit_imports SET remote_export_id = $1, updated_at = $2 WHERE id = $3",
				export.ID, timestamp.Now(), importID); err != nil {
				return err
			}
			exportID = export.ID
		}
		deadline := createdAt + exportWait.Milliseconds()
		for attempt := uint32(0); ; {
			scanning, err := s.isScanning(ctx, importID)
			if err != nil {
				return err
			}
			if !scanning {
				return taskimport.Stopped(jobCtx)
			}
			export, err := client.Export(jobCtx, exportID)
			if err != nil {
				return err
			}
			if export.Status == workspaceexport.StatusReady {
				break
			}
			if export.Status == workspaceexport.StatusFailed {
				return taskimport.FatalFailure("The export failed on the other Orbit instance.")
			}
			if timestamp.Now().Int64() > deadline {
				return taskimport.FatalFailure("The other Orbit instance did not finish the export within 24 hours.")
			}
			attempt++
			if taskimport.Sleep(jobCtx, taskimport.Backoff(3*time.Second, 60*time.Second, attempt)) != nil {
				return taskimport.InterruptedFailure
			}
			if err := s.touch(ctx, importID); err != nil {
				return err
			}
		}

		if err := s.setPhase(ctx, importID, PhaseDownloading); err != nil {
			return err
		}
		partial, err := s.archives.PartialPath(workspaceID, importID)
		if err != nil {
			return taskimport.TransientFailure(err.Error())
		}
		size, stop := s.download(jobCtx, client, importID, exportID, partial)
		if stop != nil || size == nil {
			_ = os.Remove(partial)
			if errors.Is(stop, errStoppedByMember) {
				return nil
			}
			return stop
		}
		if !isZip(partial) {
			_ = os.Remove(partial)
			return taskimport.FatalFailure(notZip().Error())
		}
		archived, err := s.archives.Store(ctx, workspaceID, importID, partial)
		if err != nil {
			return taskimport.TransientFailure(err.Error())
		}
		// The token did its work: the archive is here.
		if _, err := s.exec(ctx, "UPDATE orbit_imports SET archive_location = $1, archive_bytes = $2, "+
			"phase = 'reading', token_ciphertext = NULL, updated_at = $3 WHERE id = $4", string(archived),
			int64(min(*size, uint64(1)<<63-1)), timestamp.Now(), importID); err != nil {
			return err
		}
		stored = &archived
	}

	if err := s.setPhase(ctx, importID, PhaseReading); err != nil {
		return err
	}
	archive, err := s.openArchive(ctx, workspaceID, importID, stored)
	if err != nil {
		return err
	}
	defer archive.Close()
	manifest, err := archive.Manifest()
	if err != nil {
		return err
	}
	if hasTokenMode && tokenMode != manifest.Mode {
		return taskimport.FatalFailure("The archive's mode does not match the token's scope.")
	}
	if err := s.requireImporter(ctx, workspaceID, userID, &manifest.Mode); err != nil {
		return importerFailure(err)
	}
	tree, err := s.buildTree(ctx, workspaceID, archive)
	if err != nil {
		return err
	}
	var exportedBy *string
	if manifest.ExportedBy.Email != nil {
		exportedBy = ptr(notion.Clamp(*manifest.ExportedBy.Email, 320, 1_000))
	}
	treeJSON := marshal(tree)
	_, err = s.exec(ctx, "UPDATE orbit_imports SET status = 'ready', phase = NULL, mode = $1, "+
		"source_workspace_id = $2, source_workspace_name = $3, exported_by_email = $4, tree_json = $5, "+
		"updated_at = $6 WHERE id = $7 AND status = 'scanning'", string(manifest.Mode), manifest.WorkspaceID,
		notion.Clamp(manifest.WorkspaceName, 200, 800), exportedBy, treeJSON, timestamp.Now(), importID)
	return err
}

// errStoppedByMember: the member cancelled the import while the archive downloaded.
var errStoppedByMember = errors.New("stopped by the member")

// download streams the export to partial. A member's cancel shows only in the row, so it is polled while the
// download runs. Returns the size, or why it stopped (errStoppedByMember, an interruption or the failure).
func (s *Service) download(jobCtx context.Context, client *OrbitClient, importID id.ID, exportID,
	partial string) (*uint64, error) {
	ctx := context.WithoutCancel(jobCtx)
	downloadCtx, cancel := context.WithCancel(jobCtx)
	defer cancel()
	type result struct {
		size uint64
		err  error
	}
	done := make(chan result, 1)
	go func() {
		size, err := client.DownloadExport(downloadCtx, exportID, partial, s.settings.MaxArchiveBytes)
		done <- result{size, err}
	}()
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	stop := func(err error) (*uint64, error) {
		cancel()
		<-done
		return nil, err
	}
	for {
		select {
		case <-jobCtx.Done():
			return stop(taskimport.InterruptedFailure)
		case <-ticker.C:
			scanning, err := s.isScanning(ctx, importID)
			if err != nil {
				return stop(err)
			}
			if !scanning {
				return stop(errStoppedByMember)
			}
		case outcome := <-done:
			if outcome.err != nil {
				if jobCtx.Err() != nil {
					return nil, taskimport.InterruptedFailure
				}
				return nil, outcome.err
			}
			return &outcome.size, nil
		}
	}
}

// importerFailure is what require_importer's errors mean for a running job.
func importerFailure(err error) error {
	switch {
	case errors.Is(err, ErrForbidden):
		return taskimport.FatalFailure(fullImportNeedsText)
	case errors.Is(err, ErrNotFound):
		return taskimport.FatalFailure(memberLeftText)
	}
	// OrbitImportError's Display: every other variant here is Unavailable.
	return taskimport.TransientFailure(unavailableText)
}

func (s *Service) runImport(jobCtx context.Context, importID id.ID) error {
	ctx := context.WithoutCancel(jobCtx)
	var (
		rawWorkspace, rawUser, status                                   string
		mode, sourceWorkspaceID, selectionJSON, reportJSON, rawLocation *string
	)
	err := s.db.Pool().QueryRowContext(ctx, "SELECT workspace_id, user_id, status, mode, source_workspace_id, "+
		"selection_json, report_json, archive_location FROM orbit_imports WHERE id = $1", importID).Scan(
		&rawWorkspace, &rawUser, &status, &mode, &sourceWorkspaceID, &selectionJSON, &reportJSON, &rawLocation)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if status != "queued" && status != "importing" {
		return nil
	}
	workspaceID, err := taskimport.ParseStoredID(rawWorkspace)
	if err != nil {
		return err
	}
	userID, err := taskimport.ParseStoredID(rawUser)
	if err != nil {
		return err
	}
	importMode, ok := parseMode(mode)
	if !ok || sourceWorkspaceID == nil || selectionJSON == nil {
		return taskimport.FatalFailure(invalidStoredText)
	}
	var selection Selection
	if json.Unmarshal([]byte(*selectionJSON), &selection) != nil {
		return taskimport.FatalFailure(invalidStoredText)
	}
	report := decodeStoredReport(reportJSON)
	if err := taskimport.EnsureWritable(ctx, workspaceID); err != nil {
		return err
	}
	if err := s.requireImporter(ctx, workspaceID, userID, &importMode); err != nil {
		return importerFailure(err)
	}
	if _, err := s.exec(ctx, "UPDATE orbit_imports SET status = 'importing', updated_at = $1 WHERE id = $2 AND "+
		"status = 'queued'", timestamp.Now(), importID); err != nil {
		return err
	}

	var location *obsidian.Location
	if rawLocation != nil {
		if parsed, ok := obsidian.ParseLocation(*rawLocation); ok {
			location = &parsed
		}
	}
	archive, err := s.openArchive(ctx, workspaceID, importID, location)
	if err != nil {
		return err
	}
	defer archive.Close()
	workspace, err := archive.Workspace()
	if err != nil {
		return err
	}
	people := map[string]sourcePerson{}
	for _, m := range workspace.Members {
		people[m.ID] = sourcePerson{name: m.Name, email: emailOf(m.Email)}
	}
	members, err := taskimport.MemberEmails(ctx, s.db.Pool(), workspaceID)
	if err != nil {
		return err
	}
	r := &run{
		importID:          importID,
		workspaceID:       workspaceID,
		userID:            userID,
		sourceWorkspaceID: *sourceWorkspaceID,
		linkScope:         linkScope(importMode, userID),
		mode:              importMode,
		selection:         selection,
		job:               jobCtx,
		requestID:         "orbit-import-" + importID.String(),
		archive:           archive,
		report:            report,
		people:            people,
		members:           members,
		unmatchedSeen:     map[string]bool{},
	}

	if err := s.plan(ctx, r, &workspace); err != nil {
		return err
	}
	if err := s.importCustomPages(ctx, r, &workspace); err != nil {
		return err
	}
	if err := s.importStructure(ctx, r, &workspace); err != nil {
		return err
	}
	if err := s.importTasks(ctx, r, &workspace); err != nil {
		return err
	}
	if err := s.importPages(ctx, r); err != nil {
		return err
	}
	if err := s.importChannels(ctx, r); err != nil {
		return err
	}
	if err := s.saveReport(ctx, r); err != nil {
		return err
	}
	if _, err := s.exec(ctx, "UPDATE orbit_imports SET status = 'completed', token_ciphertext = NULL, "+
		"updated_at = $1 WHERE id = $2 AND status = 'importing'", timestamp.Now(), importID); err != nil {
		return err
	}
	if err := s.releaseFinalArchives(ctx); err != nil {
		return taskimport.TransientFailure(unavailableText)
	}
	return nil
}

// item is one planned item.
type item struct {
	kind     string
	sourceID string
	parentID *string
	path     string
	title    string
	orbitID  *id.ID
	state    string
}

// planInsertRows is the rows per plan INSERT: 7 binds each, far below SQLite's and Postgres's limits.
const planInsertRows = 500

var itemKinds = []string{"teamspace", "project", "task", "page", "channel"}

// sourcePerson is a source member as workspace.json lists them.
type sourcePerson struct {
	name  string
	email *string
}

// run is the shared state of one import run.
type run struct {
	importID          id.ID
	workspaceID       id.ID
	userID            id.ID
	sourceWorkspaceID string
	// linkScope is the orbit_import_links scope this import reads and writes, see linkScope.
	linkScope string
	mode      workspaceexport.ExportMode
	selection Selection
	// job is the job's context: it ends on shutdown.
	job       context.Context
	requestID string
	archive   *Archive
	report    storedReport
	// people is source user id → name and email.
	people map[string]sourcePerson
	// members is lowercase email → member id here.
	members       map[string]id.ID
	unmatchedSeen map[string]bool
}

func (r *run) full() bool { return r.mode == workspaceexport.ModeFull }

// member is the member here with the same email as source user personID; it records an unmatched person.
func (r *run) member(personID string, fallbackName *string) *id.ID {
	person, known := r.people[personID]
	var matched *id.ID
	if known && person.email != nil {
		if found, ok := r.members[strings.ToLower(taskimport.TrimSpace(*person.email))]; ok {
			matched = &found
		}
	}
	if matched == nil && !r.unmatchedSeen[personID] {
		r.unmatchedSeen[personID] = true
		if len(r.report.UnmatchedUsers) < maxUnmatchedListed {
			name := "Unknown member"
			switch {
			case known:
				name = person.name
			case fallbackName != nil:
				name = *fallbackName
			}
			var email *string
			if known {
				email = person.email
			}
			r.report.UnmatchedUsers = append(r.report.UnmatchedUsers, UnmatchedUser{Name: name, Email: email})
		}
	}
	return matched
}

// nameOf is the name of source user personID.
func (r *run) nameOf(personID string, fallback *string) string {
	name := ""
	if person, ok := r.people[personID]; ok {
		name = person.name
	} else if fallback != nil {
		name = *fallback
	}
	if taskimport.TrimSpace(name) == "" {
		return "Unknown member"
	}
	return name
}

// fullScope is the orbit_import_links scope of full imports.
const fullScope = ""

// linkScope is the scope of an import: full imports share one, each member's personal imports have their own, so
// one member's archive can never claim or alter another's records.
func linkScope(mode workspaceexport.ExportMode, userID id.ID) string {
	if mode == workspaceexport.ModeFull {
		return fullScope
	}
	return userID.String()
}

// plan writes the plan once: the selected teamspaces, projects, their tasks (parents first), the selected
// pages (parents first) and channels.
func (s *Service) plan(ctx context.Context, r *run, workspace *Workspace) error {
	var planned int64
	if err := s.db.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM orbit_import_items WHERE import_id = $1",
		r.importID).Scan(&planned); err != nil {
		return err
	}
	if planned > 0 {
		return nil
	}
	var items []item
	planItem := func(kind, sourceID, title string) item {
		return item{kind: kind, sourceID: sourceID, title: notion.Clamp(title, 500, 2_000), state: "pending"}
	}
	if r.full() {
		for _, teamspace := range workspace.Teamspaces {
			if slices.Contains(r.selection.TeamspaceIDs, teamspace.ID) {
				items = append(items, planItem("teamspace", teamspace.ID, teamspace.Name))
			}
		}
		for _, project := range workspace.Projects {
			if slices.Contains(r.selection.ProjectIDs, project.ID) && !project.Deleted {
				items = append(items, planItem("project", project.ID, project.Name))
			}
		}
		planned, err := planTasks(r)
		if err != nil {
			return err
		}
		items = append(items, planned...)
	}
	pagesPlanned, err := planPages(r)
	if err != nil {
		return err
	}
	items = append(items, pagesPlanned...)
	channels, err := planChannels(r)
	if err != nil {
		return err
	}
	items = append(items, channels...)
	if len(items) > maxSelected*10 {
		return taskimport.FatalFailure(fmt.Sprintf("The selection has more than %d items. Import fewer projects, "+
			"teamspaces or channels at a time.", maxSelected*10))
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for start := 0; start < len(items); start += planInsertRows {
		chunk := items[start:min(start+planInsertRows, len(items))]
		query := db.NewSqlBuilder("INSERT INTO orbit_import_items (import_id, kind, source_id, parent_id, path, " +
			"position, title) VALUES ")
		for offset, it := range chunk {
			if offset > 0 {
				query.Push(", ")
			}
			query.Push("(").PushBind(r.importID.String()).Push(", ").PushBind(it.kind).Push(", ").
				PushBind(it.sourceID).Push(", ").PushBind(it.parentID).Push(", ").PushBind(it.path).Push(", ").
				PushBind(int64(start + offset)).Push(", ").PushBind(it.title).Push(")")
		}
		query.Push(" ON CONFLICT (import_id, kind, source_id) DO NOTHING")
		if _, err := tx.ExecContext(ctx, query.SQL(), query.Args()...); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE orbit_imports SET total = $1, updated_at = $2 WHERE id = $3",
		int64(len(items)), timestamp.Now(), r.importID); err != nil {
		return err
	}
	return tx.Commit()
}

// importCustomPages imports the selected custom pages in one step: a page whose fields are invalid is left out,
// and one whose address this workspace already uses (also from an earlier run of this import) is skipped.
func (s *Service) importCustomPages(ctx context.Context, r *run, workspace *Workspace) error {
	if !r.full() || !r.selection.IncludeCustomPages {
		return nil
	}
	var checked []custompages.NewPage
	for _, page := range workspace.CustomPages {
		if valid, ok := custompages.Checked(page.Slug, page.Name, page.Icon, page.URL, page.AdminsOnly); ok {
			checked = append(checked, valid)
		}
	}
	created, err := s.customPages.Import(ctx, r.workspaceID, r.userID, checked, timestamp.Now())
	if err != nil {
		return taskimport.TransientFailure("database error: " + err.Error())
	}
	r.report.Created.CustomPages += uint64(created)
	return nil
}

// shouldStop is whether to stop before the next item; a workspace that became read-only fails the import.
func (s *Service) shouldStop(ctx context.Context, r *run) (bool, error) {
	if r.job.Err() != nil {
		return true, nil
	}
	if err := taskimport.EnsureWritable(ctx, r.workspaceID); err != nil {
		return false, err
	}
	var status string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT status FROM orbit_imports WHERE id = $1", r.importID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return status != "importing", nil
}

func (s *Service) isScanning(ctx context.Context, importID id.ID) (bool, error) {
	var status string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT status FROM orbit_imports WHERE id = $1", importID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return status == "scanning", err
}

// linked is the Orbit id an earlier import in this import's scope gave the source record (kind, sourceID), if
// that row still exists.
func (s *Service) linked(ctx context.Context, r *run, kind, sourceID string) (*id.ID, error) {
	return s.linkedInScope(ctx, r, r.linkScope, kind, sourceID)
}

// takenByFullImport is whether this is a personal import and a full import already created the source record.
// Such a record is never written into by a personal import: the archive names the source ids, so a crafted one
// could otherwise target any imported channel or page.
func (s *Service) takenByFullImport(ctx context.Context, r *run, kind, sourceID string) (bool, error) {
	if r.full() {
		return false, nil
	}
	found, err := s.linkedInScope(ctx, r, fullScope, kind, sourceID)
	return found != nil, err
}

// skipIfTakenByFullImport leaves a personal import's item alone when a full import created the record: counted as
// existing and marked filled, so no member, message, comment or file lands in it.
func (s *Service) skipIfTakenByFullImport(ctx context.Context, r *run, it *item) (bool, error) {
	taken, err := s.takenByFullImport(ctx, r, it.kind, it.sourceID)
	if err != nil || !taken {
		return false, err
	}
	r.report.SkippedExisting++
	return true, s.setItemState(ctx, r, it, "filled")
}

func (s *Service) linkedInScope(ctx context.Context, r *run, scope, kind, sourceID string) (*id.ID, error) {
	var found string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT orbit_id FROM orbit_import_links WHERE workspace_id = $1 AND "+
		"source_workspace_id = $2 AND scope = $3 AND kind = $4 AND source_id = $5", r.workspaceID,
		r.sourceWorkspaceID, scope, kind, sourceID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	linkedID, err := id.Parse(found)
	if err != nil {
		return nil, nil
	}
	exists, err := s.rowExists(ctx, kind, linkedID)
	if err != nil || !exists {
		return nil, err
	}
	return &linkedID, nil
}

// rowTables is the table of each link kind.
var rowTables = map[string]string{
	"teamspace":    "teamspaces",
	"project":      "projects",
	"saved_view":   "saved_views",
	"status":       "task_statuses",
	"label":        "labels",
	"milestone":    "task_milestones",
	"cycle":        "task_cycles",
	"task_field":   "task_fields",
	"task":         "tasks",
	"comment":      "task_comments",
	"time_entry":   "task_time_entries",
	"attachment":   "attachment_references",
	"page":         "pages",
	"page_file":    "page_files",
	"page_thread":  "page_threads",
	"page_comment": "page_comments",
	"channel":      "chat_conversations",
	"message":      "chat_messages",
	"message_file": "chat_message_files",
}

// rowExists is whether the Orbit row of kind with this id exists.
func (s *Service) rowExists(ctx context.Context, kind string, rowID id.ID) (bool, error) {
	table, ok := rowTables[kind]
	if !ok {
		return false, nil
	}
	var count int64
	err := s.db.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE id = $1", rowID).Scan(&count)
	return count > 0, err
}

func (s *Service) recordLink(ctx context.Context, r *run, kind, sourceID string, orbitID id.ID) error {
	return recordLinkIn(ctx, s.db.Pool(), r.workspaceID, r.sourceWorkspaceID, r.linkScope, kind, sourceID, orbitID)
}

// recordLinkIn records a link; a second import of the same record in the same scope keeps the newer id (the
// earlier row is gone when this runs, see linked).
func recordLinkIn(ctx context.Context, q db.Querier, workspaceID id.ID, sourceWorkspaceID, scope, kind,
	sourceID string, orbitID id.ID) error {
	_, err := q.ExecContext(ctx, "INSERT INTO orbit_import_links (workspace_id, source_workspace_id, scope, kind, "+
		"source_id, orbit_id, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7) "+
		"ON CONFLICT (workspace_id, source_workspace_id, scope, kind, source_id) DO UPDATE SET orbit_id = "+
		"EXCLUDED.orbit_id", workspaceID, sourceWorkspaceID, scope, kind, sourceID, orbitID.String(), timestamp.Now())
	return err
}

// itemID is the Orbit id for an item: the one recorded on the item, else the one an earlier import made (counted
// as skipped), else a new one, recorded on the item and in the links before the row is created. existing: the row
// already exists.
func (s *Service) itemID(ctx context.Context, r *run, it *item) (id.ID, bool, error) {
	if it.orbitID != nil {
		// The id is recorded before the row is created: after a restart, check the row.
		exists, err := s.rowExists(ctx, it.kind, *it.orbitID)
		return *it.orbitID, exists, err
	}
	found, err := s.linked(ctx, r, it.kind, it.sourceID)
	if err != nil {
		return id.ID{}, false, err
	}
	orbitID, existing := id.New(), false
	if found != nil {
		r.report.SkippedExisting++
		orbitID, existing = *found, true
	}
	if _, err := s.exec(ctx, "UPDATE orbit_import_items SET orbit_id = $1 WHERE import_id = $2 AND kind = $3 AND "+
		"source_id = $4", orbitID.String(), r.importID, it.kind, it.sourceID); err != nil {
		return id.ID{}, false, err
	}
	if err := s.recordLink(ctx, r, it.kind, it.sourceID, orbitID); err != nil {
		return id.ID{}, false, err
	}
	it.orbitID = &orbitID
	return orbitID, existing, nil
}

// setOrbitID records an Orbit id found for an item (a teamspace or a conversation) on the item and in the links.
func (s *Service) setOrbitID(ctx context.Context, r *run, it *item, orbitID id.ID) error {
	if _, err := s.exec(ctx, "UPDATE orbit_import_items SET orbit_id = $1 WHERE import_id = $2 AND kind = '"+
		it.kind+"' AND source_id = $3", orbitID.String(), r.importID, it.sourceID); err != nil {
		return err
	}
	if err := s.recordLink(ctx, r, it.kind, it.sourceID, orbitID); err != nil {
		return err
	}
	it.orbitID = &orbitID
	return nil
}

func (s *Service) setItemState(ctx context.Context, r *run, it *item, state string) error {
	it.state = state
	if _, err := s.exec(ctx, "UPDATE orbit_import_items SET state = $1, error = NULL WHERE import_id = $2 AND "+
		"kind = $3 AND source_id = $4", state, r.importID, it.kind, it.sourceID); err != nil {
		return err
	}
	if state == "filled" {
		_, err := s.exec(ctx, "UPDATE orbit_imports SET done = done + 1, updated_at = $1 WHERE id = $2",
			timestamp.Now(), r.importID)
		return err
	}
	return s.touch(ctx, r.importID)
}

func (s *Service) failItem(ctx context.Context, r *run, it *item, message string) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE orbit_import_items SET state = 'failed', error = $1 "+
		"WHERE import_id = $2 AND kind = $3 AND source_id = $4 AND state <> 'failed'",
		notion.Clamp(message, 500, 2_000), r.importID, it.kind, it.sourceID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE orbit_imports SET failed = failed + $1, updated_at = $2 WHERE id = $3",
		changed, timestamp.Now(), r.importID); err != nil {
		return err
	}
	return tx.Commit()
}

// step runs one item step; an item failure is recorded and the import continues, anything else stops it. true when
// the step succeeded.
func (s *Service) step(ctx context.Context, r *run, it *item, work func() error) (bool, error) {
	stop, err := s.shouldStop(ctx, r)
	if err != nil {
		return false, err
	}
	if stop {
		if err := s.saveReport(ctx, r); err != nil {
			return false, err
		}
		return false, taskimport.Stopped(r.job)
	}
	err = work()
	if err == nil {
		return true, nil
	}
	if failure := failureOf(err); failure.Kind == taskimport.Item {
		if err := s.failItem(ctx, r, it, failure.Message); err != nil {
			return false, err
		}
		it.state = "failed"
		return false, nil
	}
	if saveErr := s.saveReport(ctx, r); saveErr != nil {
		return false, saveErr
	}
	return false, err
}

func (s *Service) loadItems(ctx context.Context, importID id.ID, kind string) ([]item, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT kind, source_id, parent_id, path, title, orbit_id, state "+
		"FROM orbit_import_items WHERE import_id = $1 AND kind = $2 ORDER BY position", importID, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []item
	for rows.Next() {
		var (
			it      item
			orbitID *string
		)
		if err := rows.Scan(&it.kind, &it.sourceID, &it.parentID, &it.path, &it.title, &orbitID,
			&it.state); err != nil {
			return nil, err
		}
		if !slices.Contains(itemKinds, it.kind) {
			return nil, taskimport.FatalFailure(invalidStoredText)
		}
		if orbitID != nil {
			parsed, err := id.Parse(*orbitID)
			if err != nil {
				return nil, taskimport.FatalFailure(invalidStoredText)
			}
			it.orbitID = &parsed
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

func (s *Service) touch(ctx context.Context, importID id.ID) error {
	_, err := s.exec(ctx, "UPDATE orbit_imports SET updated_at = $1 WHERE id = $2", timestamp.Now(), importID)
	return err
}

func (s *Service) setPhase(ctx context.Context, importID id.ID, phase Phase) error {
	_, err := s.exec(ctx, "UPDATE orbit_imports SET phase = $1, updated_at = $2 WHERE id = $3", string(phase),
		timestamp.Now(), importID)
	return err
}

func (s *Service) saveReport(ctx context.Context, r *run) error {
	_, err := s.exec(ctx, "UPDATE orbit_imports SET report_json = $1, updated_at = $2 WHERE id = $3",
		marshal(r.report), timestamp.Now(), r.importID)
	return err
}

// finish moves an open import to a final state and deletes its token.
func (s *Service) finish(ctx context.Context, importID id.ID, status string, message *string) error {
	var clamped *string
	if message != nil {
		clamped = ptr(notion.Clamp(*message, 500, 2_000))
	}
	_, err := s.exec(ctx, "UPDATE orbit_imports SET status = $1, token_ciphertext = NULL, phase = NULL, error = $2, "+
		"updated_at = $3 WHERE id = $4 AND status IN "+openStatuses, status, clamped, timestamp.Now(), importID)
	return err
}

// clientFor is the client of a stored import, or nil and why there is none.
func (s *Service) clientFor(sourceURL *string, ciphertext []byte) (*OrbitClient, string) {
	appKey := s.settings.AppKey
	if appKey == nil {
		return nil, "The server app key is not configured."
	}
	if ciphertext == nil {
		return nil, "The API token was deleted."
	}
	token, err := secretbox.DecryptSecret(appKey, ciphertext)
	if err != nil {
		return nil, "The API token could not be decrypted."
	}
	raw := ""
	if sourceURL != nil {
		raw = *sourceURL
	}
	origin, err := ParseOrigin(raw, s.settings.AllowLocal)
	if err != nil {
		return nil, "The instance URL is invalid."
	}
	client, err := NewOrbitClient(origin, token, s.settings.AllowLocal, s.settings.Version)
	if err != nil {
		return nil, "The API token is invalid."
	}
	return client, ""
}

func (s *Service) openArchive(ctx context.Context, workspaceID, importID id.ID,
	location *obsidian.Location) (*Archive, error) {
	if location == nil {
		return nil, taskimport.FatalFailure("The archive was deleted.")
	}
	file, err := s.archives.Open(ctx, workspaceID, importID, *location)
	if err != nil {
		return nil, taskimport.TransientFailure(err.Error())
	}
	if file == nil {
		return nil, taskimport.FatalFailure("The archive is missing.")
	}
	return OpenArchive(file)
}

// buildTree counts what the archive holds.
func (s *Service) buildTree(ctx context.Context, workspaceID id.ID, archive *Archive) (Tree, error) {
	manifest, err := archive.Manifest()
	if err != nil {
		return Tree{}, err
	}
	workspace, err := archive.Workspace()
	if err != nil {
		return Tree{}, err
	}
	full := manifest.Mode == workspaceexport.ModeFull
	tree := newTree()
	for path, entry := range archive.entries {
		if entry.size > s.settings.MaxFileBytes && (strings.HasPrefix(path, "files/") || strings.HasPrefix(path, "pages/") && strings.Contains(path, "/assets/")) {
			tree.OversizedFiles++
		}
	}
	if full {
		members, err := taskimport.MemberEmails(ctx, s.db.Pool(), workspaceID)
		if err != nil {
			return Tree{}, err
		}
		for _, person := range workspace.Members {
			if email := emailOf(person.Email); email != nil {
				if _, ok := members[strings.ToLower(*email)]; !ok && len(tree.MissingMembers) < maxUnmatchedListed {
					tree.MissingMembers = append(tree.MissingMembers, *email)
				}
			}
		}
		taskCounts := map[string]uint64{}
		for _, path := range archive.Paths("tasks/", ".json") {
			var task Task
			if err := archive.ReadJSON(path, &task); err != nil {
				return Tree{}, err
			}
			taskCounts[task.ProjectID]++
			if task.Deleted {
				tree.TrashedTasks++
			}
		}
		for _, project := range workspace.Projects {
			if !project.Deleted {
				tree.Projects = append(tree.Projects, TreeProject{ID: project.ID, Key: project.Key, Name: project.Name,
					TaskCount: taskCounts[project.ID]})
			}
		}
	}
	pageCounts := map[string]uint64{}
	for _, path := range archive.Paths("pages/", ".blocknote.json") {
		var page Page
		if err := archive.ReadJSON(path, &page); err != nil {
			return Tree{}, err
		}
		if _, csv := archive.entries[strings.TrimSuffix(path, ".blocknote.json")+".csv"]; csv && page.DatabaseColumns == nil {
			tree.LegacyDatabases++
		}
		switch {
		case page.TeamspaceID != nil && full:
			pageCounts[*page.TeamspaceID]++
		case page.TeamspaceID == nil:
			tree.PrivatePageCount++
		}
	}
	if full {
		tree.CustomPageCount = uint64(len(workspace.CustomPages))
		for _, teamspace := range workspace.Teamspaces {
			tree.Teamspaces = append(tree.Teamspaces, TreeTeamspace{ID: teamspace.ID, Name: teamspace.Name,
				PageCount: pageCounts[teamspace.ID]})
		}
	}
	for _, path := range archive.Paths("chat/", ".json") {
		var conversation Conversation
		if err := archive.ReadJSON(path, &conversation); err != nil {
			return Tree{}, err
		}
		if manifest.Mode == workspaceexport.ModePersonal && conversation.Kind == "public" {
			continue
		}
		var count uint64
		for _, message := range conversation.Messages {
			count += 1 + uint64(len(message.Replies))
		}
		tree.Channels = append(tree.Channels, TreeChannel{ID: conversation.ID, Kind: conversation.Kind,
			Name: conversationTitle(&conversation), MessageCount: count})
	}
	return tree, nil
}
