package obsidian

// The obsidian.import job's two passes over obsidian_import_items.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/notion"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// item is one obsidian_import_items row.
type item struct {
	path       string
	notePath   *string
	parentPath *string
	title      string
	pageID     *id.ID
	status     string
}

func (it *item) createdOrDone() bool { return it.status == "created" || it.status == "done" }

// openVault is the archive opened for one job attempt.
type openVault struct {
	vault   *Vault
	archive *Archive
	// file keeps a downloaded copy alive (and deletes it at the end).
	file *LocalArchive
}

func (v *openVault) close() {
	v.archive.Close()
	v.file.Close()
}

// read is one file of the vault by its path; a note when notes.
func (v *openVault) read(path string, notes bool) ([]byte, error) {
	list := v.vault.Attachments
	if notes {
		list = v.vault.Notes
	}
	for i := range list {
		if list[i].Path == path {
			return v.vault.Read(v.archive.Reader, &list[i])
		}
	}
	return nil, pageFailure("The file is missing from the archive.")
}

// noteResolver resolves the links of one note to the pages and files of this import, counting the ones that stay
// text.
type noteResolver struct {
	vault *Vault
	note  string
	// pages: lowercase note path → page href.
	pages map[string]string
	// files: lowercase attachment path → its page file.
	files      map[string]doc.LinkTarget
	unresolved uint32
}

func (r *noteResolver) Resolve(target string, _ doc.LinkKind) doc.LinkTarget {
	var found doc.LinkTarget
	if resolved, ok := r.vault.Resolve(r.note, target); ok {
		key := strings.ToLower(resolved.File.Path)
		if resolved.Note {
			if href, ok := r.pages[key]; ok {
				found = doc.LinkTargetPage{Href: href}
			}
		} else if file, ok := r.files[key]; ok {
			found = file
		}
	}
	if found == nil && r.unresolved < 1<<32-1 {
		r.unresolved++
	}
	return found
}

func isImage(path string) bool {
	lower := strings.ToLower(path)
	for _, extension := range []string{".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".bmp", ".avif"} {
		if strings.HasSuffix(lower, extension) {
			return true
		}
	}
	return false
}

func addSaturating(value *uint32, add uint32) {
	if *value > 1<<32-1-add {
		*value = 1<<32 - 1
	} else {
		*value += add
	}
}

// importRun is import: the import of one job attempt.
func (s *ObsidianImportService) importRun(ctx context.Context, importID id.ID) error {
	dbctx := context.WithoutCancel(ctx)
	var (
		workspaceRaw, userRaw, status string
		selectionJSON, teamspaceRaw   *string
		reportJSON                    *string
		private                       db.Flag
	)
	err := s.db.Pool().QueryRowContext(dbctx, "SELECT workspace_id, user_id, status, selection_json, "+
		"target_teamspace_id, target_private, report_json FROM obsidian_imports WHERE id = $1", importID).
		Scan(&workspaceRaw, &userRaw, &status, &selectionJSON, &teamspaceRaw, &private, &reportJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if status != string(StatusQueued) && status != string(StatusImporting) {
		return nil
	}
	workspaceID, err := parseStoredID(workspaceRaw)
	if err != nil {
		return err
	}
	userID, err := parseStoredID(userRaw)
	if err != nil {
		return err
	}
	if err := s.ensureWritable(dbctx, workspaceID); err != nil {
		return err
	}
	var parentPageID *id.ID
	if selectionJSON != nil {
		var selection storedSelection
		if json.Unmarshal([]byte(*selectionJSON), &selection) == nil && selection.ParentPageID != nil {
			parsed, err := id.Parse(*selection.ParentPageID)
			if err != nil {
				return fatalFailure("The import destination is invalid.")
			}
			parentPageID = &parsed
		}
	}
	var teamspaceID *id.ID
	if teamspaceRaw != nil {
		parsed, err := id.Parse(*teamspaceRaw)
		if err != nil {
			return fatalFailure("The import destination is invalid.")
		}
		teamspaceID = &parsed
	}
	report := decodeReport(reportJSON)
	if _, err := s.db.Pool().ExecContext(dbctx, "UPDATE obsidian_imports SET status = 'importing', updated_at = $1 "+
		"WHERE id = $2 AND status = 'queued'", timestamp.Now(), importID); err != nil {
		return err
	}

	// The destination must still exist (a deleted teamspace clears target_teamspace_id).
	if !bool(private) && teamspaceID == nil && parentPageID == nil {
		return fatalFailure("The destination teamspace was deleted.")
	}
	destinationSpace := pages.SpaceRequest{}
	if parentPageID == nil {
		destinationSpace = pages.SpaceRequest{TeamspaceID: teamspaceID, Private: ptr(bool(private))}
	}
	if _, err := s.pages.ResolveDestination(dbctx, workspaceID, userID, parentPageID, destinationSpace); err != nil {
		if pages.IsUnavailable(err) {
			return err
		}
		return fatalFailure("The import destination is no longer available.")
	}

	file, err := s.openArchive(dbctx, importID)
	if err != nil {
		return err
	}
	archive, err := OpenArchive(file.Path)
	if err != nil {
		file.Close()
		return err
	}
	vaultFiles, err := OpenVault(archive.Reader, s.settings.limits())
	if err != nil {
		archive.Close()
		file.Close()
		return err
	}
	vault := &openVault{vault: vaultFiles, archive: archive, file: file}
	defer vault.close()

	items, err := s.loadItems(dbctx, importID)
	if err != nil {
		return err
	}

	// Pass 1: create every page, parents first.
	for index := range items {
		if items[index].status != "pending" {
			continue
		}
		stop, err := s.shouldStop(ctx, importID, workspaceID)
		if err != nil {
			return err
		}
		if stop {
			return stopped(ctx)
		}
		var parent *id.ID
		if parentPath := items[index].parentPath; parentPath != nil {
			for i := range items {
				if items[i].path == *parentPath && items[i].createdOrDone() {
					parent = items[i].pageID
					break
				}
			}
		}
		err = s.createItemPage(dbctx, importID, workspaceID, userID, &items[index], parent, parentPageID,
			destinationSpace)
		switch f := failureOrNil(err); {
		case err == nil:
			items[index].status = "created"
		case f.kind == pageFailed:
			if err := s.failItem(dbctx, importID, items[index].path, f.message); err != nil {
				return err
			}
			items[index].status = "failed"
		default:
			return err
		}
	}

	// Pass 2: fill each page.
	pagesByNote := map[string]string{}
	for _, it := range items {
		if it.createdOrDone() && it.notePath != nil && it.pageID != nil {
			pagesByNote[strings.ToLower(*it.notePath)] = "/docs/" + it.pageID.String()
		}
	}
	for index := range items {
		if items[index].status != "created" {
			continue
		}
		stop, err := s.shouldStop(ctx, importID, workspaceID)
		if err != nil {
			return err
		}
		if stop {
			return stopped(ctx)
		}
		it := items[index]
		err = s.fillItemPage(dbctx, workspaceID, userID, &it, items, vault, pagesByNote, &report)
		switch f := failureOrNil(err); {
		case err == nil:
			if _, err := s.db.Pool().ExecContext(dbctx, "UPDATE obsidian_import_items SET status = 'done', "+
				"error = NULL WHERE import_id = $1 AND path = $2", importID, it.path); err != nil {
				return err
			}
			if err := s.saveProgress(dbctx, importID, &report, 1); err != nil {
				return err
			}
			items[index].status = "done"
		case f.kind == pageFailed:
			if err := s.failItem(dbctx, importID, it.path, f.message); err != nil {
				return err
			}
			if err := s.saveProgress(dbctx, importID, &report, 0); err != nil {
				return err
			}
			items[index].status = "failed"
		default:
			if err := s.saveProgress(dbctx, importID, &report, 0); err != nil {
				return err
			}
			return err
		}
	}

	_, err = s.db.Pool().ExecContext(dbctx, "UPDATE obsidian_imports SET status = 'completed', updated_at = $1 "+
		"WHERE id = $2 AND status = 'importing'", timestamp.Now(), importID)
	return err
}

// failureOrNil is failureOf, or nil for no error.
func failureOrNil(err error) *failure {
	if err == nil {
		return nil
	}
	return failureOf(err)
}

// stopped: shutdown leaves the job to resume later; cancelled or failed elsewhere, the run is done.
func stopped(ctx context.Context) error {
	if ctx.Err() != nil {
		return &failure{kind: interrupted, message: "interrupted by shutdown"}
	}
	return nil
}

// createItemPage creates the item's page under parent, or under the destination. The page id is recorded before
// the page exists, so a retry after a crash finds the page instead of creating it twice.
func (s *ObsidianImportService) createItemPage(ctx context.Context, importID, workspaceID, userID id.ID, it *item,
	parent, destinationParent *id.ID, destinationSpace pages.SpaceRequest) error {
	if it.pageID == nil {
		pageID := id.New()
		if _, err := s.db.Pool().ExecContext(ctx, "UPDATE obsidian_import_items SET page_id = $1 "+
			"WHERE import_id = $2 AND path = $3", pageID, importID, it.path); err != nil {
			return err
		}
		it.pageID = &pageID
	}
	pageID := *it.pageID
	var exists int64
	if err := s.db.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM pages WHERE id = $1", pageID).
		Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		isRoot := parent == nil
		parentID, space := parent, pages.SpaceRequest{}
		if isRoot {
			parentID, space = destinationParent, destinationSpace
		}
		input := pages.CreatePage{Kind: pages.KindPage, ParentID: parentID, Space: space,
			Title: notion.Clamp(it.title, maxTitleChars, maxTitleBytes)}
		requestID := "obsidian-import-" + importID.String()
		_, err := s.pages.CreateWithID(ctx, pageID, workspaceID, userID, input, requestID, timestamp.Now())
		var trial *hooks.TrialLimitReached
		switch {
		case err == nil:
		case pages.IsUnavailable(err):
			return err
		case errors.As(err, &trial):
			return fatalFailure("The import stopped at the trial's limit. " + trial.Detail())
		case isRoot:
			return fatalFailure("The import destination is no longer available.")
		default:
			return pageFailure("The parent page was deleted during the import.")
		}
	}
	if _, err := s.db.Pool().ExecContext(ctx, "UPDATE obsidian_import_items SET status = 'created' "+
		"WHERE import_id = $1 AND path = $2", importID, it.path); err != nil {
		return err
	}
	_, err := s.db.Pool().ExecContext(ctx, "UPDATE obsidian_imports SET updated_at = $1 WHERE id = $2",
		timestamp.Now(), importID)
	return err
}

func paragraphNote(text string) map[string]any {
	return map[string]any{
		"id":    id.New().String(),
		"type":  "paragraph",
		"props": map[string]any{},
		"content": []any{map[string]any{"type": "text", "text": text,
			"styles": map[string]any{"italic": true}}},
		"children": []any{},
	}
}

// fillItemPage saves the page's content: the note with its links and files, or, for a folder without a folder
// note, a list of its pages.
func (s *ObsidianImportService) fillItemPage(ctx context.Context, workspaceID, userID id.ID, it *item, items []item,
	vault *openVault, pagesByNote map[string]string, report *storedReport) error {
	if it.pageID == nil {
		return pageFailure("The page was not created.")
	}
	pageID := *it.pageID
	requestID := "obsidian-import-" + pageID.String()
	content := []any{}
	if it.notePath != nil {
		notePath := *it.notePath
		bytes, err := vault.read(notePath, true)
		if err != nil {
			return err
		}
		markdown := notion.LossyUTF8(bytes)
		files, err := s.attachFiles(ctx, workspaceID, userID, pageID, notePath, markdown, vault, report)
		if err != nil {
			return err
		}
		resolver := &noteResolver{vault: vault.vault, note: notePath, pages: pagesByNote, files: files}
		converted := doc.ObsidianToBlocks(markdown, resolver)
		addSaturating(&report.UnresolvedLinks, resolver.unresolved)
		kept, cut := notion.CutToSize(converted, maxContentBytes)
		content = append(content, kept...)
		if cut > 0 {
			addSaturating(&report.TruncatedBlocks, saturating32(cut))
			content = append(content, paragraphNote(notion.TruncationNote))
		}
	} else {
		// A folder without a folder note lists its pages.
		for _, child := range items {
			if child.parentPath == nil || *child.parentPath != it.path || !child.createdOrDone() ||
				child.pageID == nil {
				continue
			}
			content = append(content, map[string]any{
				"id":       id.New().String(),
				"type":     "page",
				"props":    map[string]any{"pageId": child.pageID.String()},
				"children": []any{},
			})
		}
	}
	current, err := s.pages.Get(ctx, workspaceID, pageID, userID)
	if err != nil {
		return pageFailureOf(err)
	}
	if _, err := s.pages.Update(ctx, workspaceID, pageID, userID, current.Version,
		pages.Changes{Content: content, HasContent: true,
			// The imported state becomes an import version in the page history.
			Origin: pages.OriginImport}, requestID, timestamp.Now()); err != nil {
		return pageFailureOf(err)
	}
	return nil
}

// attachFiles attaches the files a note links to or embeds to its page (once each; a retried page reuses the files
// an earlier attempt attached). Returns them by lowercase vault path.
func (s *ObsidianImportService) attachFiles(ctx context.Context, workspaceID, userID, pageID id.ID,
	notePath, markdown string, vault *openVault, report *storedReport) (map[string]doc.LinkTarget, error) {
	var targets []string
	seen := map[string]bool{}
	for _, link := range doc.ObsidianLinks(markdown) {
		found, ok := vault.vault.Resolve(notePath, link.Target)
		if ok && !found.Note && !seen[found.File.Path] {
			seen[found.File.Path] = true
			targets = append(targets, found.File.Path)
		}
	}
	files := map[string]doc.LinkTarget{}
	if len(targets) == 0 {
		return files, nil
	}
	attached, err := s.attachedFiles(ctx, workspaceID, pageID)
	if err != nil {
		return nil, err
	}
	requestID := "obsidian-import-" + pageID.String()
	for _, path := range targets {
		bytes, err := vault.read(path, false)
		if err != nil {
			if f := failureOf(err); f.kind == pageFailed {
				report.MissingFiles++
				continue
			}
			return nil, err
		}
		sum := sha256.Sum256(bytes)
		hash := hex.EncodeToString(sum[:])
		name := notion.SanitizeFileName(lastSegment(path))
		url := ""
		for _, file := range attached {
			if file.sha256 == hash && file.size == int64(len(bytes)) {
				url = file.url
				break
			}
		}
		if url == "" {
			stored, err := s.files.CreateFromBytes(ctx, workspaceID, pageID, userID, name, bytes, requestID)
			if err != nil {
				slog.Debug("Obsidian file could not be attached", "error", err)
				report.MissingFiles++
				continue
			}
			report.FilesImported++
			url = stored.URL
		}
		if isImage(path) {
			files[strings.ToLower(path)] = doc.LinkTargetImage{URL: url}
		} else {
			files[strings.ToLower(path)] = doc.LinkTargetFile{URL: url, Name: name}
		}
	}
	return files, nil
}

// attachedFile is a file of the page with its content hash and size.
type attachedFile struct {
	sha256 string
	size   int64
	url    string
}

func (s *ObsidianImportService) attachedFiles(ctx context.Context, workspaceID, pageID id.ID) ([]attachedFile,
	error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT page_files.id, attachment_blobs.sha256, "+
		"attachment_blobs.byte_size FROM page_files JOIN attachment_blobs ON attachment_blobs.id = page_files.blob_id "+
		"WHERE page_files.workspace_id = $1 AND page_files.page_id = $2", workspaceID, pageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []attachedFile
	for rows.Next() {
		var (
			raw  string
			file attachedFile
		)
		if err := rows.Scan(&raw, &file.sha256, &file.size); err != nil {
			return nil, err
		}
		fileID, err := id.Parse(raw)
		if err != nil {
			continue
		}
		file.url = pagefiles.URL(workspaceID, pageID, fileID)
		files = append(files, file)
	}
	return files, rows.Err()
}

// shouldStop is whether to stop before the next page; a workspace that became read-only fails the import.
func (s *ObsidianImportService) shouldStop(ctx context.Context, importID, workspaceID id.ID) (bool, error) {
	if ctx.Err() != nil {
		return true, nil
	}
	dbctx := context.WithoutCancel(ctx)
	if err := s.ensureWritable(dbctx, workspaceID); err != nil {
		return false, err
	}
	status, err := s.status(dbctx, importID)
	if err != nil {
		return false, err
	}
	return status == nil || *status != string(StatusImporting), nil
}

// ensureWritable: on Orbit Cloud, a read-only workspace (past its trial, no subscription) takes no imported pages.
func (s *ObsidianImportService) ensureWritable(ctx context.Context, workspaceID id.ID) error {
	readOnly, err := hooks.WorkspaceReadOnly(ctx, workspaceID)
	if err != nil {
		return err
	}
	if readOnly {
		return fatalFailure("The import stopped because the workspace is read-only: it has no active subscription.")
	}
	return nil
}

func (s *ObsidianImportService) failItem(ctx context.Context, importID id.ID, path, message string) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE obsidian_import_items SET status = 'failed', error = $1 "+
		"WHERE import_id = $2 AND path = $3 AND status <> 'failed'", notion.Clamp(message, 500, 2_000), importID,
		path)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE obsidian_imports SET failed = failed + $1, updated_at = $2 "+
		"WHERE id = $3", changed, timestamp.Now(), importID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *ObsidianImportService) saveProgress(ctx context.Context, importID id.ID, report *storedReport,
	done int64) error {
	_, err := s.db.Pool().ExecContext(ctx, "UPDATE obsidian_imports SET done = done + $1, report_json = $2, "+
		"updated_at = $3 WHERE id = $4", done, marshal(report), timestamp.Now(), importID)
	return err
}

func (s *ObsidianImportService) loadItems(ctx context.Context, importID id.ID) ([]item, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT path, note_path, parent_path, title, page_id, status "+
		"FROM obsidian_import_items WHERE import_id = $1 ORDER BY position", importID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []item
	for rows.Next() {
		var (
			it     item
			pageID *string
		)
		if err := rows.Scan(&it.path, &it.notePath, &it.parentPath, &it.title, &pageID, &it.status); err != nil {
			return nil, err
		}
		if pageID != nil {
			parsed, err := id.Parse(*pageID)
			if err != nil {
				return nil, fatalFailure("Stored import data is invalid.")
			}
			it.pageID = &parsed
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

// pageFailureOf is page_failure: what a page store error means for the page being filled.
func pageFailureOf(err error) error {
	var conflict *pages.VersionConflictError
	switch {
	case pages.IsUnavailable(err):
		return err
	case pages.IsNotFound(err):
		return pageFailure("The page was deleted during the import.")
	case errors.As(err, &conflict):
		return pageFailure("The page was edited during the import.")
	case errors.Is(err, pages.ErrLocked):
		return pageFailure("The page was locked during the import.")
	}
	return pageFailure("The page could not be saved: " + pages.ErrorText(err) + ".")
}
