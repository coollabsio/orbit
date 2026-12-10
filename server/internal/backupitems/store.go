// Package backupitems copies single items out of a backup snapshot into the live workspace: a page (with its
// sub-pages if asked) or a task. The snapshot is only read
// (backup.SnapshotReader); the live database gets new rows with new ids and nothing else changes. Files are shared
// with the live workspace when it still stores the same bytes; otherwise they are uploaded again from the
// snapshot's attachments/ directory or the live blob store (S3 keeps released objects for a while). A file whose
// bytes are nowhere is left out and counted in missing_files.
package backupitems

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/backup"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// itemLimit is the most items listed.
const (
	itemLimit      = 200
	restoredSuffix = " (restored)"
	auditAction    = "backup.item_restored"
)

// Kind is BackupItemKind.
type Kind string

const (
	KindPage Kind = "page"
	KindTask Kind = "task"
)

// UnmarshalText accepts only the JSON names, so an unknown kind in a body is a 400.
func (k *Kind) UnmarshalText(text []byte) error {
	switch Kind(text) {
	case KindPage, KindTask:
		*k = Kind(text)
		return nil
	}
	return fmt.Errorf("unknown backup item kind %q", text)
}

// BackupWorkspace is a workspace in a backup snapshot. Live: the workspace still exists and is not in the trash;
// only such a workspace can receive a restore.
type BackupWorkspace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Live bool   `json:"live"`
}

// BackupItem is a page or task in a backup snapshot.
type BackupItem struct {
	ID    string `json:"id"`
	Kind  Kind   `json:"kind"`
	Title string `json:"title"`
	// Pages: the parent page's title. null at the top level and for tasks.
	ParentTitle *string `json:"parent_title"`
	// Tasks: the project's name and the number in the project.
	ProjectName *string `json:"project_name"`
	Number      *int64  `json:"number"`
	// The item was in the trash when the backup was made.
	Deleted   bool  `json:"deleted"`
	UpdatedAt int64 `json:"updated_at"`
	// Pages: the sub-pages that include_children copies (one level). Always 0 for tasks.
	ChildCount int64 `json:"child_count"`
}

// RestoredItem is the copy a restore made.
type RestoredItem struct {
	Kind  Kind   `json:"kind"`
	ID    string `json:"id"`
	Title string `json:"title"`
	// The web route of the new item (/docs/<id>, /tasks/<KEY-12>).
	Path string `json:"path"`
	// Files of the item whose bytes were neither in the live workspace, the snapshot nor the blob store.
	MissingFiles int64 `json:"missing_files"`
}

// The errors of BackupItemError. A snapshot that cannot be read is a *backup.Error (Unreadable); a trial limit is
// a *hooks.TrialLimitReached; a full database is databases.ErrRowLimit; upload errors are the files package's.
var (
	// ErrWorkspaceNotFound: not in the snapshot, or not live.
	ErrWorkspaceNotFound = errors.New("workspace was not found")
	ErrItemNotFound      = errors.New("backup item was not found")
	ErrProjectMissing    = errors.New("the task's project no longer exists")
	ErrTeamspaceMissing  = errors.New("the page's teamspace no longer exists")
)

// unreadable is BackupError::InvalidSnapshot.
func unreadable(detail string) error {
	return &backup.Error{Kind: backup.KindInvalidSnapshot, Message: "backup snapshot is invalid: " + detail}
}

// Source is where a restore runs: the verified snapshot's reader, and who asked.
type Source struct {
	BackupID    string
	Reader      *backup.SnapshotReader
	WorkspaceID id.ID
	ActorID     id.ID
	RequestID   string
}

type Store struct {
	db      *db.Database
	uploads *files.UploadService
}

func NewStore(database *db.Database, uploads *files.UploadService) *Store {
	return &Store{db: database, uploads: uploads}
}

// Workspaces is the workspaces of the snapshot, by name.
func (s *Store) Workspaces(ctx context.Context, reader *backup.SnapshotReader) ([]BackupWorkspace, error) {
	rows, err := reader.Rows(ctx, "workspaces", []string{"id", "name"}, func(backup.SnapshotRow) bool { return true })
	if err != nil {
		return nil, err
	}
	live, err := queryStrings(ctx, s.db.Pool(), "SELECT id FROM workspaces WHERE deleted_at IS NULL")
	if err != nil {
		return nil, err
	}
	liveSet := map[string]bool{}
	for _, workspaceID := range live {
		liveSet[workspaceID] = true
	}
	items := []BackupWorkspace{}
	for _, row := range rows {
		workspaceID, ok := row.Get("id")
		if !ok {
			continue
		}
		name, _ := row.Get("name")
		items = append(items, BackupWorkspace{ID: workspaceID, Name: name, Live: liveSet[workspaceID]})
	}
	sort.SliceStable(items, func(i, j int) bool {
		left, right := rustLower(items[i].Name), rustLower(items[j].Name)
		if left != right {
			return left < right
		}
		return items[i].ID < items[j].ID
	})
	return items, nil
}

// RequireWorkspace fails with ErrWorkspaceNotFound unless the workspace is in the snapshot and live.
func (s *Store) RequireWorkspace(ctx context.Context, reader *backup.SnapshotReader, workspaceID id.ID) error {
	workspace := workspaceID.String()
	rows, err := reader.Rows(ctx, "workspaces", []string{"id"}, func(row backup.SnapshotRow) bool {
		value, ok := row.Get("id")
		return ok && value == workspace
	})
	if err != nil {
		return err
	}
	var live db.Flag
	if err := s.db.Pool().QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM workspaces WHERE id = $1 AND deleted_at IS NULL)", workspace).Scan(&live); err != nil {
		return err
	}
	if len(rows) == 0 || !bool(live) {
		return ErrWorkspaceNotFound
	}
	return nil
}

// Items is the pages or tasks of the workspace in the snapshot whose title contains query (any case), newest
// first, at most itemLimit.
func (s *Store) Items(ctx context.Context, reader *backup.SnapshotReader, workspaceID id.ID, kind Kind,
	query *string) ([]BackupItem, error) {
	needle := ""
	if query != nil {
		needle = rustLower(strings.TrimSpace(*query))
	}
	matches := func(title string) bool { return needle == "" || strings.Contains(rustLower(title), needle) }
	items := []BackupItem{}
	switch kind {
	case KindPage:
		tree, err := readPageTree(ctx, reader, workspaceID)
		if err != nil {
			return nil, err
		}
		for _, node := range tree.nodes {
			if !matches(node.title) || tree.inTemplate(node) {
				continue
			}
			item := BackupItem{ID: node.id, Kind: kind, Title: node.title, Deleted: node.deleted,
				UpdatedAt: node.updatedAt, ChildCount: int64(len(tree.childrenOf(node)))}
			if node.parentID != nil {
				if parent, ok := tree.nodes[*node.parentID]; ok {
					title := parent.title
					item.ParentTitle = &title
				}
			}
			items = append(items, item)
		}
	case KindTask:
		workspace := workspaceID.String()
		type project struct {
			name    string
			deleted bool
		}
		projectRows, err := reader.Rows(ctx, "projects", []string{"id", "workspace_id", "name", "deleted_at"},
			inWorkspace(workspace))
		if err != nil {
			return nil, err
		}
		projects := map[string]project{}
		for _, row := range projectRows {
			projectID, ok := row.Get("id")
			if !ok {
				continue
			}
			name, _ := row.Get("name")
			_, deleted := row.Get("deleted_at")
			projects[projectID] = project{name: name, deleted: deleted}
		}
		columns := []string{"id", "workspace_id", "project_id", "title", "deleted_at", "updated_at"}
		optional, err := optionalColumns(ctx, reader, "tasks", "number")
		if err != nil {
			return nil, err
		}
		rows, err := reader.Rows(ctx, "tasks", append(columns, optional...), func(row backup.SnapshotRow) bool {
			title, _ := row.Get("title")
			return inWorkspace(workspace)(row) && matches(title)
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			taskID, ok := row.Get("id")
			if !ok {
				continue
			}
			title, _ := row.Get("title")
			_, deleted := row.Get("deleted_at")
			item := BackupItem{ID: taskID, Kind: kind, Title: title, Deleted: deleted, UpdatedAt: millis(row, "updated_at")}
			if projectID, ok := row.Get("project_id"); ok {
				if project, ok := projects[projectID]; ok {
					name := project.name
					item.ProjectName = &name
					item.Deleted = item.Deleted || project.deleted
				}
			}
			if text, ok := row.Get("number"); ok {
				if number, err := strconv.ParseInt(text, 10, 64); err == nil {
					item.Number = &number
				}
			}
			items = append(items, item)
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].UpdatedAt != items[j].UpdatedAt {
			return items[i].UpdatedAt > items[j].UpdatedAt
		}
		return items[i].ID > items[j].ID
	})
	if len(items) > itemLimit {
		items = items[:itemLimit]
	}
	return items, nil
}

type snapshotPage struct {
	id                      id.ID
	parentID                *id.ID
	kind                    pages.Kind
	title                   string
	icon, coverURL, coverAt *string
	fullWidth               bool
	teamspaceID, ownerID    *id.ID
	content                 []any
}

// RestorePage copies a page of the snapshot (with includeChildren, the sub-pages that were in the same state:
// live under a live page, or trashed together with a trashed one) as new pages. The root is titled
// "<title> (restored)"; sub-pages keep their titles and order.
//
// Placement: a teamspace page goes under its old parent when that parent is live, not in the trash and still in
// the same teamspace, else to the top level of its teamspace; when the teamspace is gone, the restore fails with
// ErrTeamspaceMissing. A private page goes back to its owner's private space (under its old parent on the same
// rule) only while the owner is still a member; it is never moved into a teamspace, so it fails the same way
// otherwise. Comments, versions, favorites and visits are not copied.
func (s *Store) RestorePage(ctx context.Context, source Source, pageID id.ID, includeChildren bool) (RestoredItem,
	error) {
	reader, workspace := source.Reader, source.WorkspaceID.String()
	tree, err := readPageTree(ctx, reader, source.WorkspaceID)
	if err != nil {
		return RestoredItem{}, err
	}
	root, ok := tree.nodes[pageID.String()]
	if !ok || tree.inTemplate(root) {
		return RestoredItem{}, ErrItemNotFound
	}
	// Parents first, siblings in order. A database always comes with its rows.
	order := []string{root.id}
	if includeChildren || root.database {
		queue := []*pageNode{root}
		for len(queue) > 0 {
			node := queue[0]
			queue = queue[1:]
			for _, child := range tree.childrenOf(node) {
				order = append(order, child.id)
				queue = append(queue, child)
			}
		}
	}
	wanted := map[string]bool{}
	for _, pageID := range order {
		wanted[pageID] = true
	}
	ofWanted := func(column string) func(backup.SnapshotRow) bool {
		return func(row backup.SnapshotRow) bool {
			value, ok := row.Get(column)
			return inWorkspace(workspace)(row) && ok && wanted[value]
		}
	}

	optional, err := optionalColumns(ctx, reader, "pages", "icon", "cover_url", "cover_position", "full_width",
		"teamspace_id", "owner_id", "kind")
	if err != nil {
		return RestoredItem{}, err
	}
	pageRows, err := reader.Rows(ctx, "pages", append([]string{"id", "workspace_id", "title", "content_json"},
		optional...), ofWanted("id"))
	if err != nil {
		return RestoredItem{}, err
	}
	rows := map[string]backup.SnapshotRow{}
	for _, row := range pageRows {
		if pageID, ok := row.Get("id"); ok {
			rows[pageID] = row
		}
	}
	snapshotPages := make([]snapshotPage, 0, len(order))
	for _, pageID := range order {
		row, ok := rows[pageID]
		if !ok {
			return RestoredItem{}, unreadable("a page row is missing")
		}
		contentJSON, ok := row.Get("content_json")
		if !ok {
			contentJSON = "[]"
		}
		parsed, err := doc.Parse([]byte(contentJSON))
		content, isArray := parsed.([]any)
		if err != nil || !isArray {
			return RestoredItem{}, unreadable("a page has invalid content")
		}
		page := snapshotPage{content: content, icon: optionalText(row, "icon"), coverURL: optionalText(row, "cover_url"),
			coverAt: optionalText(row, "cover_position")}
		if page.id, err = parseSnapshotID(pageID); err != nil {
			return RestoredItem{}, err
		}
		if page.parentID, err = parseOptionalID(tree.nodes[pageID].parentID); err != nil {
			return RestoredItem{}, err
		}
		kind, ok := row.Get("kind")
		if !ok {
			kind = string(pages.KindPage)
		}
		switch pages.Kind(kind) {
		case pages.KindPage, pages.KindDatabase:
			page.kind = pages.Kind(kind)
		default:
			return RestoredItem{}, unreadable("a page id is invalid")
		}
		page.title, _ = row.Get("title")
		fullWidth, _ := row.Get("full_width")
		page.fullWidth = fullWidth == "1"
		if page.teamspaceID, err = parseOptionalID(optionalText(row, "teamspace_id")); err != nil {
			return RestoredItem{}, err
		}
		if page.ownerID, err = parseOptionalID(optionalText(row, "owner_id")); err != nil {
			return RestoredItem{}, err
		}
		snapshotPages = append(snapshotPages, page)
	}

	// Files of the copied pages, by (page, file).
	var pageFiles []backup.SnapshotRow
	if columns, err := reader.Columns(ctx, "page_files"); err != nil {
		return RestoredItem{}, err
	} else if columns != nil {
		pageFiles, err = reader.Rows(ctx, "page_files",
			[]string{"id", "workspace_id", "page_id", "blob_id", "file_name", "mime_type"}, ofWanted("page_id"))
		if err != nil {
			return RestoredItem{}, err
		}
	}
	data, err := snapshotDatabaseData(ctx, reader, workspace, snapshotPages)
	if err != nil {
		return RestoredItem{}, err
	}
	staging := &blobStaging{uploads: s.uploads, workspaceID: source.WorkspaceID, actorID: source.ActorID}
	err = staging.prepare(ctx, s.db, reader, pageFiles, "file_name")
	var restored RestoredItem
	if err == nil {
		restored, err = s.writePages(ctx, staging, snapshotPages, pageFiles, data, source)
	}
	if err != nil {
		staging.discard(ctx)
	}
	return restored, err
}

func (s *Store) writePages(ctx context.Context, staging *blobStaging, snapshotPages []snapshotPage,
	pageFiles []backup.SnapshotRow, data databases.DatabaseData, source Source) (RestoredItem, error) {
	workspaceID, actorID := source.WorkspaceID, source.ActorID
	root := snapshotPages[0]
	finalization, err := s.uploads.BeginFinalization(ctx)
	if err != nil {
		return RestoredItem{}, err
	}
	defer finalization.Close()
	if err := staging.install(ctx, finalization); err != nil {
		return RestoredItem{}, err
	}
	now, err := jobs.NewJobStore(s.db).DatabaseNow(ctx)
	if err != nil {
		return RestoredItem{}, err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return RestoredItem{}, err
	}
	defer tx.Rollback()
	if err := requireLiveWorkspace(ctx, tx, workspaceID); err != nil {
		return RestoredItem{}, err
	}
	if err := hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitPages,
		int64(len(snapshotPages))); err != nil {
		return RestoredItem{}, err
	}
	var space pages.Space
	switch {
	case root.teamspaceID != nil:
		found, err := exists(ctx, tx, "SELECT EXISTS(SELECT 1 FROM teamspaces WHERE id = $1 AND workspace_id = $2)",
			*root.teamspaceID, workspaceID)
		if err != nil {
			return RestoredItem{}, err
		}
		if !found {
			return RestoredItem{}, ErrTeamspaceMissing
		}
		space = pages.TeamspaceSpace(*root.teamspaceID)
	case root.ownerID != nil:
		// a guest has no pages, so a private page is never restored into its space
		member, err := exists(ctx, tx, "SELECT EXISTS(SELECT 1 FROM memberships WHERE workspace_id = $1 "+
			"AND user_id = $2 AND role <> 'guest')", workspaceID, *root.ownerID)
		if err != nil {
			return RestoredItem{}, err
		}
		if !member {
			return RestoredItem{}, ErrTeamspaceMissing
		}
		space = pages.PrivateSpace(*root.ownerID)
	default:
		return RestoredItem{}, ErrTeamspaceMissing
	}
	var ownerColumn *id.ID
	if space.Private {
		ownerColumn = &space.ID
	}
	var parentID *id.ID
	if root.parentID != nil {
		live, err := exists(ctx, tx, "SELECT EXISTS(SELECT 1 FROM pages WHERE id = $1 AND workspace_id = $2 "+
			"AND deleted_at IS NULL AND teamspace_id IS NOT DISTINCT FROM $3 AND owner_id IS NOT DISTINCT FROM $4)",
			*root.parentID, workspaceID, space.TeamspaceID(), ownerColumn)
		if err != nil {
			return RestoredItem{}, err
		}
		if live {
			parentID = root.parentID
		}
	}
	// The root is a row only under a live database: one more row, whose values must fit it.
	var databaseID *id.ID
	if parentID != nil {
		database, err := pages.IsDatabase(ctx, tx, *parentID)
		if err != nil {
			return RestoredItem{}, pageError(err)
		}
		if database {
			databaseID = parentID
		}
	}
	if databaseID != nil {
		if err := databases.EnsureRowCapacity(ctx, tx, *databaseID, 1); err != nil {
			return RestoredItem{}, err
		}
	}

	blobs, err := staging.resolve(ctx, finalization, tx, now)
	if err != nil {
		return RestoredItem{}, err
	}
	pageIDs := make(map[id.ID]id.ID, len(snapshotPages))
	for _, page := range snapshotPages {
		pageIDs[page.id] = id.New()
	}
	type fileRow struct {
		page, file id.ID
		row        backup.SnapshotRow
		blob       *liveBlob
	}
	fileIDs := databases.FileCopies{}
	var fileRows []fileRow
	for _, file := range pageFiles {
		oldPage, ok1 := parseColumnID(file, "page_id")
		oldFile, ok2 := parseColumnID(file, "id")
		if !ok1 || !ok2 {
			continue
		}
		blobID, _ := file.Get("blob_id")
		blob := blobs[blobID]
		if blob == nil {
			continue
		}
		copied := [2]id.ID{pageIDs[oldPage], id.New()}
		fileIDs[[2]id.ID{oldPage, oldFile}] = copied
		fileRows = append(fileRows, fileRow{page: copied[0], file: copied[1], row: file, blob: blob})
	}
	// Links are not restored: a restored linked view block shows "View not found".
	remap := pages.Remap{WorkspaceID: workspaceID, Pages: pageIDs, Files: fileIDs, Links: map[id.ID]id.ID{}}

	// A large subtree commits every 200 pages, values of 200 pages or 200 files (the first ones with the checks
	// above); a stop part way leaves what was written so far.
	batches := databases.NewWriteBatches(s.db, workspaceID, tx)
	defer batches.Rollback()
	childPositions := map[id.ID]int64{}
	newRoot := pageIDs[root.id]
	title := root.title + restoredSuffix
	for index, page := range snapshotPages {
		pageID := pageIDs[page.id]
		parent, pageTitle, position := parentID, title, int64(0)
		if index > 0 {
			var copied id.ID
			ok := false
			if page.parentID != nil {
				copied, ok = pageIDs[*page.parentID]
			}
			if !ok {
				return RestoredItem{}, unreadable("a sub-page has no copied parent")
			}
			childPositions[copied]++
			parent, pageTitle, position = &copied, page.title, childPositions[copied]-1
		}
		content, ok := remap.Value(page.content, "").([]any)
		if !ok {
			return RestoredItem{}, unreadable("a page has invalid content")
		}
		coverURL := page.coverURL
		if coverURL != nil {
			if mapped, ok := remap.URL(*coverURL); ok {
				coverURL = &mapped
			}
		}
		tx, err := batches.Next(ctx, 1)
		if err != nil {
			return RestoredItem{}, err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, owner_id, "+
			"title, icon, cover_url, cover_position, content_json, content_text, position, creator_id, updated_by, "+
			"version, created_at, updated_at, full_width, kind, title_key) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, 0, $15, $16, $17, $18, $19)",
			pageID, workspaceID, parent, space.TeamspaceID(), ownerColumn, pageTitle, page.icon, coverURL, page.coverAt,
			string(doc.Marshal(content)), pages.ContentText(content), position, actorID, actorID, now, now,
			flag(page.fullWidth), string(page.kind), databases.TextKey(pageTitle)); err != nil {
			return RestoredItem{}, err
		}
	}
	tx, err = batches.Next(ctx, 0)
	if err != nil {
		return RestoredItem{}, err
	}
	if databaseID != nil {
		if data.Values, err = databases.RetainFittingValues(ctx, tx, *databaseID, root.id, data.Values); err != nil {
			return RestoredItem{}, pageError(err)
		}
	} else {
		kept := data.Values[:0]
		for _, value := range data.Values {
			if value.PageID != root.id {
				kept = append(kept, value)
			}
		}
		data.Values = kept
	}
	propertyIDs, err := databases.WriteDatabaseSchema(ctx, tx, workspaceID, data, pageIDs, now)
	if err != nil {
		return RestoredItem{}, pageError(err)
	}
	values := map[id.ID][]databases.StoredValue{}
	for _, value := range data.Values {
		values[value.PageID] = append(values[value.PageID], value)
	}
	for chunk := range slices.Chunk(snapshotPages, databases.RowsPerTransaction) {
		copies := make(map[id.ID]id.ID, len(chunk))
		var chunkValues []databases.StoredValue
		for _, page := range chunk {
			copies[page.id] = pageIDs[page.id]
			chunkValues = append(chunkValues, values[page.id]...)
		}
		tx, err := batches.Next(ctx, len(chunk))
		if err != nil {
			return RestoredItem{}, err
		}
		if err := databases.WriteRowValues(ctx, tx, workspaceID, data, chunkValues, copies, propertyIDs, fileIDs,
			actorID, now); err != nil {
			return RestoredItem{}, pageError(err)
		}
	}
	for _, file := range fileRows {
		name, ok := file.row.Get("file_name")
		mime, hasMime := file.row.Get("mime_type")
		tx, err := batches.Next(ctx, 1)
		if err != nil {
			return RestoredItem{}, err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO page_files (id, workspace_id, page_id, blob_id, file_name, "+
			"mime_type, size_bytes, uploaded_by, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)",
			file.file, workspaceID, file.page, file.blob.id, fileName(name, ok), file.blob.mediaType(mime, hasMime),
			file.blob.size, actorID, now); err != nil {
			return RestoredItem{}, err
		}
	}
	if tx, err = batches.Finish(ctx); err != nil {
		return RestoredItem{}, err
	}
	if databaseID != nil {
		if err := databases.RenumberCopy(ctx, tx, workspaceID, *databaseID, newRoot, actorID, now); err != nil {
			return RestoredItem{}, pageError(err)
		}
	}
	siblings, err := pages.SiblingIDs(ctx, tx, workspaceID, space, parentID, newRoot)
	if err != nil {
		return RestoredItem{}, pageError(err)
	}
	if err := pages.Renumber(ctx, tx, append(siblings, newRoot), newRoot); err != nil {
		return RestoredItem{}, pageError(err)
	}
	missingFiles := int64(len(pageFiles) - len(fileRows))
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: auditAction,
		Outcome: audit.Success, ResourceType: "page", ResourceID: &newRoot, RequestID: source.RequestID,
		Metadata: map[string]any{"backup_id": source.BackupID, "kind": "page", "source_id": root.id, "id": newRoot,
			"pages": len(snapshotPages), "missing_files": missingFiles}, Now: now}); err != nil {
		return RestoredItem{}, err
	}
	if err := tx.Commit(); err != nil {
		return RestoredItem{}, err
	}
	return RestoredItem{Kind: KindPage, ID: newRoot.String(), Title: title, Path: "/docs/" + newRoot.String(),
		MissingFiles: missingFiles}, nil
}

type snapshotTask struct {
	id, projectID             id.ID
	title, description        string
	descriptionJSON           *string
	priority                  string
	dueAt, dueStartAt         *int64
	statusName, milestoneName *string
	labelNames                []string
	cycleID                   *string
	estimate                  *int64
	assignees                 []string
}

// RestoreTask copies a task of the snapshot as a new task (new number) of its project, which must be live. Title
// "<title> (restored)"; description, priority, due dates and estimate as in the snapshot; the status, labels and
// milestone of the same names in the live project (else its first status, and no such label or milestone); its
// cycle while the project still has it; assignees who are still members; its own files (not those of comments).
// Comments, relations, sub-tasks and activity are not copied.
func (s *Store) RestoreTask(ctx context.Context, source Source, taskID id.ID) (RestoredItem, error) {
	reader, workspace, taskText := source.Reader, source.WorkspaceID.String(), taskID.String()
	optional, err := optionalColumns(ctx, reader, "tasks", "due_at", "due_start_at", "description_json",
		"milestone_id", "cycle_id", "estimate")
	if err != nil {
		return RestoredItem{}, err
	}
	taskRows, err := reader.Rows(ctx, "tasks", append([]string{"id", "workspace_id", "project_id", "status_id", "title",
		"description", "priority"}, optional...), func(row backup.SnapshotRow) bool {
		value, ok := row.Get("id")
		return ok && value == taskText && inWorkspace(workspace)(row)
	})
	if err != nil {
		return RestoredItem{}, err
	}
	if len(taskRows) == 0 {
		return RestoredItem{}, ErrItemNotFound
	}
	task := taskRows[0]
	statusID, _ := task.Get("status_id")
	statusName, err := firstName(ctx, reader, "task_statuses", statusID)
	if err != nil {
		return RestoredItem{}, err
	}
	labelRows, err := reader.Rows(ctx, "task_labels", []string{"task_id", "label_id"}, columnIs("task_id", taskText))
	if err != nil {
		return RestoredItem{}, err
	}
	labelIDs := map[string]bool{}
	for _, row := range labelRows {
		if labelID, ok := row.Get("label_id"); ok {
			labelIDs[labelID] = true
		}
	}
	var labelNames []string
	if len(labelIDs) > 0 {
		rows, err := reader.Rows(ctx, "labels", []string{"id", "name"}, func(row backup.SnapshotRow) bool {
			value, ok := row.Get("id")
			return ok && labelIDs[value]
		})
		if err != nil {
			return RestoredItem{}, err
		}
		for _, row := range rows {
			if name, ok := row.Get("name"); ok {
				labelNames = append(labelNames, name)
			}
		}
	}
	var milestoneName *string
	if milestoneID, ok := task.Get("milestone_id"); ok {
		if milestoneName, err = firstName(ctx, reader, "task_milestones", milestoneID); err != nil {
			return RestoredItem{}, err
		}
	}
	assigneeRows, err := reader.Rows(ctx, "task_assignees", []string{"task_id", "user_id"},
		columnIs("task_id", taskText))
	if err != nil {
		return RestoredItem{}, err
	}
	var assignees []string
	for _, row := range assigneeRows {
		if userID, ok := row.Get("user_id"); ok {
			assignees = append(assignees, userID)
		}
	}
	referenceOptional, err := optionalColumns(ctx, reader, "attachment_references", "inline")
	if err != nil {
		return RestoredItem{}, err
	}
	references, err := reader.Rows(ctx, "attachment_references", append([]string{"id", "workspace_id", "task_id",
		"comment_id", "blob_id", "display_name", "media_type"}, referenceOptional...), func(row backup.SnapshotRow) bool {
		value, ok := row.Get("task_id")
		_, comment := row.Get("comment_id")
		return ok && value == taskText && inWorkspace(workspace)(row) && !comment
	})
	if err != nil {
		return RestoredItem{}, err
	}
	projectText, _ := task.Get("project_id")
	projectID, err := parseSnapshotID(projectText)
	if err != nil {
		return RestoredItem{}, err
	}
	snapshot := snapshotTask{id: taskID, projectID: projectID, statusName: statusName, labelNames: labelNames,
		milestoneName: milestoneName, cycleID: optionalText(task, "cycle_id"), assignees: assignees,
		descriptionJSON: optionalText(task, "description_json"), dueAt: optionalInt(task, "due_at"),
		dueStartAt: optionalInt(task, "due_start_at")}
	snapshot.title, _ = task.Get("title")
	snapshot.description, _ = task.Get("description")
	var ok bool
	if snapshot.priority, ok = task.Get("priority"); !ok {
		snapshot.priority = "none"
	}
	if estimate := optionalInt(task, "estimate"); estimate != nil && *estimate >= 0 && *estimate <= 1_000 {
		snapshot.estimate = estimate
	}

	staging := &blobStaging{uploads: s.uploads, workspaceID: source.WorkspaceID, actorID: source.ActorID}
	err = staging.prepare(ctx, s.db, reader, references, "display_name")
	var restored RestoredItem
	if err == nil {
		restored, err = s.writeTask(ctx, staging, snapshot, references, source)
	}
	if err != nil {
		staging.discard(ctx)
	}
	return restored, err
}

func (s *Store) writeTask(ctx context.Context, staging *blobStaging, task snapshotTask,
	references []backup.SnapshotRow, source Source) (RestoredItem, error) {
	workspaceID, actorID := source.WorkspaceID, source.ActorID
	finalization, err := s.uploads.BeginFinalization(ctx)
	if err != nil {
		return RestoredItem{}, err
	}
	defer finalization.Close()
	if err := staging.install(ctx, finalization); err != nil {
		return RestoredItem{}, err
	}
	now, err := jobs.NewJobStore(s.db).DatabaseNow(ctx)
	if err != nil {
		return RestoredItem{}, err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return RestoredItem{}, err
	}
	defer tx.Rollback()
	if err := requireLiveWorkspace(ctx, tx, workspaceID); err != nil {
		return RestoredItem{}, err
	}
	projectLive, err := exists(ctx, tx, "SELECT EXISTS(SELECT 1 FROM projects WHERE id = $1 AND workspace_id = $2 "+
		"AND deleted_at IS NULL)", task.projectID, workspaceID)
	if err != nil {
		return RestoredItem{}, err
	}
	if !projectLive {
		return RestoredItem{}, ErrProjectMissing
	}
	if err := hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitTasks, 1); err != nil {
		return RestoredItem{}, err
	}

	// A duplicate status needs a relation to the original, which is not restored.
	statuses, err := queryPairs(ctx, tx, "SELECT id, name FROM task_statuses WHERE workspace_id = $1 "+
		"AND project_id = $2 AND category <> 'duplicate' ORDER BY position, id", workspaceID, task.projectID)
	if err != nil {
		return RestoredItem{}, err
	}
	if len(statuses) == 0 {
		return RestoredItem{}, unreadable("the project has no status")
	}
	statusID := statuses[0][0]
	if task.statusName != nil {
		wanted := rustLower(*task.statusName)
		for _, status := range statuses {
			if rustLower(status[1]) == wanted {
				statusID = status[0]
				break
			}
		}
	}
	wantedLabels := map[string]bool{}
	for _, name := range task.labelNames {
		wantedLabels[rustLower(name)] = true
	}
	labels, err := queryPairs(ctx, tx, "SELECT id, name FROM labels WHERE workspace_id = $1 AND project_id = $2 "+
		"ORDER BY name, id", workspaceID, task.projectID)
	if err != nil {
		return RestoredItem{}, err
	}
	var labelIDs []string
	for _, label := range labels {
		if wantedLabels[rustLower(label[1])] {
			labelIDs = append(labelIDs, label[0])
		}
	}
	var milestoneID *string
	if task.milestoneName != nil {
		if milestoneID, err = optionalString(ctx, tx, "SELECT id FROM task_milestones WHERE workspace_id = $1 "+
			"AND project_id = $2 AND lower(name) = lower($3) ORDER BY CASE WHEN name = $4 THEN 0 ELSE 1 END, id LIMIT 1",
			workspaceID, task.projectID, *task.milestoneName, *task.milestoneName); err != nil {
			return RestoredItem{}, err
		}
	}
	var cycleID *string
	if task.cycleID != nil {
		if cycleID, err = optionalString(ctx, tx, "SELECT id FROM task_cycles WHERE id = $1 AND workspace_id = $2 "+
			"AND project_id = $3", *task.cycleID, workspaceID, task.projectID); err != nil {
			return RestoredItem{}, err
		}
	}
	// guests have no tasks: a restored task keeps no guest as assignee
	membershipRows, err := queryPairs(ctx, tx, "SELECT id, user_id FROM memberships WHERE workspace_id = $1 "+
		"AND role <> 'guest'", workspaceID)
	if err != nil {
		return RestoredItem{}, err
	}
	memberships := map[string]string{}
	for _, row := range membershipRows {
		memberships[row[1]] = row[0]
	}

	blobs, err := staging.resolve(ctx, finalization, tx, now)
	if err != nil {
		return RestoredItem{}, err
	}
	newID := id.New()
	type attachmentCopy struct {
		old, new  id.ID
		reference backup.SnapshotRow
		blob      *liveBlob
	}
	var copies []attachmentCopy
	for _, reference := range references {
		old, ok := parseColumnID(reference, "id")
		if !ok {
			continue
		}
		blobID, _ := reference.Get("blob_id")
		blob := blobs[blobID]
		if blob == nil {
			continue
		}
		copies = append(copies, attachmentCopy{old: old, new: id.New(), reference: reference, blob: blob})
	}
	// File URLs in the description point at the task's own attachments.
	rewrite := func(text string) string {
		for _, copied := range copies {
			text = strings.ReplaceAll(text, attachmentPath(workspaceID, task.id, copied.old),
				attachmentPath(workspaceID, newID, copied.new))
		}
		return text
	}
	// The markdown copy stays as it was; the blocks are checked for the new task.
	description := rewrite(task.description)
	var descriptionJSON *string
	if task.descriptionJSON != nil {
		parsed, err := doc.Parse([]byte(rewrite(*task.descriptionJSON)))
		blocks, ok := parsed.([]any)
		if err != nil || !ok {
			return RestoredItem{}, unreadable("a task has an invalid description")
		}
		_, sanitized := tasks.DescriptionFromBlocks(workspaceID, newID, blocks)
		if sanitized == nil {
			sanitized = []any{}
		}
		text := string(doc.Marshal(sanitized))
		descriptionJSON = &text
	}
	priority := "none"
	switch task.priority {
	case "none", "low", "medium", "high", "urgent":
		priority = task.priority
	}
	var position int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(position) + 1, 0) FROM tasks WHERE workspace_id = $1 "+
		"AND project_id = $2 AND status_id = $3 AND deleted_at IS NULL", workspaceID, task.projectID, statusID).
		Scan(&position); err != nil {
		return RestoredItem{}, err
	}
	title := task.title + restoredSuffix
	// A range end before its start would fail the task form; keep only the end then.
	var dueStartAt *int64
	if task.dueStartAt != nil && task.dueAt != nil && *task.dueStartAt <= *task.dueAt {
		dueStartAt = task.dueStartAt
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, description, "+
		"priority, position, creator_id, due_start_at, due_at, version, created_at, updated_at, description_json, "+
		"milestone_id, cycle_id, estimate) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 0, $12, $13, $14, $15, $16, $17)",
		newID, workspaceID, task.projectID, statusID, title, description, priority, position, actorID, dueStartAt,
		task.dueAt, now, now, descriptionJSON, milestoneID, cycleID, task.estimate); err != nil {
		return RestoredItem{}, err
	}
	for _, userID := range task.assignees {
		membershipID, ok := memberships[userID]
		if !ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO task_assignees (task_id, membership_id, user_id) "+
			"VALUES ($1, $2, $3)", newID, membershipID, userID); err != nil {
			return RestoredItem{}, err
		}
	}
	for _, labelID := range labelIDs {
		if _, err := tx.ExecContext(ctx, "INSERT INTO task_labels (task_id, label_id) VALUES ($1, $2)",
			newID, labelID); err != nil {
			return RestoredItem{}, err
		}
	}
	for _, copied := range copies {
		name, ok := copied.reference.Get("display_name")
		mime, hasMime := copied.reference.Get("media_type")
		inline, _ := copied.reference.Get("inline")
		if _, err := tx.ExecContext(ctx, "INSERT INTO attachment_references (id, workspace_id, task_id, comment_id, "+
			"owner_id, blob_id, display_name, media_type, byte_size, created_at, inline) "+
			"VALUES ($1, $2, $3, NULL, $4, $5, $6, $7, $8, $9, $10)",
			copied.new, workspaceID, newID, actorID, copied.blob.id, fileName(name, ok),
			copied.blob.mediaType(mime, hasMime), copied.blob.size, now, flag(inline == "1")); err != nil {
			return RestoredItem{}, err
		}
	}
	missingFiles := int64(len(references) - len(copies))
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: auditAction,
		Outcome: audit.Success, ResourceType: "task", ResourceID: &newID, RequestID: source.RequestID,
		Metadata: map[string]any{"backup_id": source.BackupID, "kind": "task", "source_id": task.id, "id": newID,
			"missing_files": missingFiles}, Now: now}); err != nil {
		return RestoredItem{}, err
	}
	var (
		number     *int64
		projectKey string
	)
	if err := tx.QueryRowContext(ctx, "SELECT tasks.number AS number, projects.project_key AS project_key FROM tasks "+
		"JOIN projects ON projects.id = tasks.project_id WHERE tasks.id = $1", newID).Scan(&number, &projectKey); err != nil {
		return RestoredItem{}, err
	}
	if err := tx.Commit(); err != nil {
		return RestoredItem{}, err
	}
	slug := newID.String()
	if number != nil && *number > 0 {
		slug = fmt.Sprintf("%s-%d", projectKey, *number)
	}
	return RestoredItem{Kind: KindTask, ID: newID.String(), Title: title, Path: "/tasks/" + slug,
		MissingFiles: missingFiles}, nil
}

type pageNode struct {
	id       string
	parentID *string
	title    string
	deleted  bool
	// The page whose delete trashed this one.
	trashedWith *string
	database    bool
	position    int64
	updatedAt   int64
}

// pageTree is the pages of one workspace in the snapshot, without their content.
type pageTree struct {
	nodes    map[string]*pageNode
	children map[string][]string
	// The database template pages (older snapshots have none).
	templates map[string]bool
}

func readPageTree(ctx context.Context, reader *backup.SnapshotReader, workspaceID id.ID) (*pageTree, error) {
	workspace := workspaceID.String()
	optional, err := optionalColumns(ctx, reader, "pages", "trashed_with", "position", "kind")
	if err != nil {
		return nil, err
	}
	rows, err := reader.Rows(ctx, "pages", append([]string{"id", "workspace_id", "parent_id", "title", "deleted_at",
		"updated_at"}, optional...), inWorkspace(workspace))
	if err != nil {
		return nil, err
	}
	tree := &pageTree{nodes: make(map[string]*pageNode, len(rows)), children: map[string][]string{},
		templates: map[string]bool{}}
	for _, row := range rows {
		pageID, ok := row.Get("id")
		if !ok {
			continue
		}
		node := &pageNode{id: pageID, parentID: optionalText(row, "parent_id"), trashedWith: optionalText(row, "trashed_with"),
			position: millis(row, "position"), updatedAt: millis(row, "updated_at")}
		if node.parentID != nil {
			tree.children[*node.parentID] = append(tree.children[*node.parentID], pageID)
		}
		node.title, _ = row.Get("title")
		_, node.deleted = row.Get("deleted_at")
		kind, _ := row.Get("kind")
		node.database = kind == "database"
		tree.nodes[pageID] = node
	}
	position := func(pageID string) int64 {
		if node, ok := tree.nodes[pageID]; ok {
			return node.position
		}
		return 0
	}
	for _, list := range tree.children {
		sort.SliceStable(list, func(i, j int) bool {
			if left, right := position(list[i]), position(list[j]); left != right {
				return left < right
			}
			return list[i] < list[j]
		})
	}
	if columns, err := reader.Columns(ctx, "database_templates"); err != nil {
		return nil, err
	} else if columns != nil {
		templates, err := reader.Rows(ctx, "database_templates", []string{"page_id", "workspace_id"},
			inWorkspace(workspace))
		if err != nil {
			return nil, err
		}
		for _, row := range templates {
			if pageID, ok := row.Get("page_id"); ok {
				tree.templates[pageID] = true
			}
		}
	}
	return tree, nil
}

// inTemplate: node is a template page or one of its sub-pages; those come back with their database, not on their
// own.
func (t *pageTree) inTemplate(node *pageNode) bool {
	current := &node.id
	// At most one step per page, so a cycle in a damaged snapshot ends.
	for range len(t.nodes) + 1 {
		if current == nil {
			return false
		}
		if t.templates[*current] {
			return true
		}
		next, ok := t.nodes[*current]
		if !ok {
			return false
		}
		current = next.parentID
	}
	return false
}

// childrenOf is the direct sub-pages a restore of node copies: live ones under a live page, the ones trashed
// together with it under a trashed page.
func (t *pageTree) childrenOf(node *pageNode) []*pageNode {
	var out []*pageNode
	for _, childID := range t.children[node.id] {
		child, ok := t.nodes[childID]
		if !ok || child.deleted != node.deleted {
			continue
		}
		if node.deleted && !equalOptional(child.trashedWith, node.trashedWith) {
			continue
		}
		out = append(out, child)
	}
	return out
}

// liveBlob is a file's blob in the live workspace: an existing one, or one installed from staged bytes.
type liveBlob struct {
	id   id.ID
	size int64
	// The media type detected from re-uploaded bytes; nil for a shared blob.
	detected *string
}

func (b *liveBlob) mediaType(recorded string, ok bool) string {
	switch {
	case b.detected != nil:
		return *b.detected
	case ok:
		return recorded
	}
	return "application/octet-stream"
}

type snapshotBlob struct {
	id     string
	sha256 string
	size   int64
	staged *files.StagedUpload
	// The staged bytes in the store, from install.
	installed *files.PreparedUpload
}

// blobStaging is the blobs a restore needs, by their id in the snapshot. Bytes that the live workspace does not
// store are staged before the write transaction, like an upload.
type blobStaging struct {
	uploads              *files.UploadService
	workspaceID, actorID id.ID
	blobs                []*snapshotBlob
}

// prepare reads the blobs of rows (with blob_id and a file name in nameColumn) from the snapshot and stages the
// bytes of each one the live workspace does not store.
func (s *blobStaging) prepare(ctx context.Context, database *db.Database, reader *backup.SnapshotReader,
	rows []backup.SnapshotRow, nameColumn string) error {
	names := map[string]string{}
	for _, row := range rows {
		blobID, ok1 := row.Get("blob_id")
		name, ok2 := row.Get(nameColumn)
		if ok1 && ok2 {
			names[blobID] = name
		}
	}
	if len(names) == 0 {
		return nil
	}
	blobRows, err := reader.Rows(ctx, "attachment_blobs", []string{"id", "sha256", "byte_size", "storage_key"},
		func(row backup.SnapshotRow) bool {
			value, ok := row.Get("id")
			_, wanted := names[value]
			return ok && wanted
		})
	if err != nil {
		return err
	}
	for _, row := range blobRows {
		blobID, ok1 := row.Get("id")
		sha, ok2 := row.Get("sha256")
		sizeText, ok3 := row.Get("byte_size")
		size, err := strconv.ParseInt(sizeText, 10, 64)
		if !ok1 || !ok2 || !ok3 || err != nil {
			continue
		}
		blob := &snapshotBlob{id: blobID, sha256: sha, size: size}
		live, err := liveBlobID(ctx, database.Pool(), s.workspaceID, sha, size)
		if err != nil {
			return err
		}
		if live == nil {
			storageKey, _ := row.Get("storage_key")
			if data, ok := s.bytes(ctx, reader, storageKey); ok {
				staged, err := s.uploads.StageOriginal(ctx, s.workspaceID, s.actorID, fileName(names[blobID], true),
					bytes.NewReader(data))
				var tooLarge *files.FileTooLargeError
				var requestTooLarge *files.RequestTooLargeError
				switch {
				case err == nil:
					blob.staged = staged
				// Over the configured file size, or an unusable name: such a file is left out.
				case errors.As(err, &tooLarge), errors.As(err, &requestTooLarge),
					errors.Is(err, files.ErrInvalidDisplayName):
				default:
					return err
				}
			}
		}
		s.blobs = append(s.blobs, blob)
	}
	return nil
}

// bytes is the bytes of a blob: from the snapshot's attachments, else from the live store (local or S3, which
// keeps released objects for a while). False when neither has them.
func (s *blobStaging) bytes(ctx context.Context, reader *backup.SnapshotReader, storageKey string) ([]byte, bool) {
	if data, ok, err := reader.Attachment(storageKey); err == nil && ok {
		return data, true
	}
	data, err := s.uploads.ReadBlob(ctx, storageKey)
	return data, err == nil
}

// install writes the staged bytes to the store. Run it before the write transaction: the store can be slow, and
// nothing may wait for it under the write lock.
func (s *blobStaging) install(ctx context.Context, finalization *files.UploadFinalization) error {
	for _, blob := range s.blobs {
		if blob.installed == nil && blob.staged != nil {
			installed, err := finalization.Prepare(ctx, blob.staged)
			if err != nil {
				return err
			}
			blob.installed = installed
		}
	}
	return nil
}

// resolve is the live blob of each snapshot blob, inside the write transaction: the bytes that install stored,
// or the workspace's blob of the same bytes. nil for a file that is left out.
func (s *blobStaging) resolve(ctx context.Context, finalization *files.UploadFinalization, tx *sql.Tx,
	now timestamp.Millis) (map[string]*liveBlob, error) {
	resolved := make(map[string]*liveBlob, len(s.blobs))
	for _, blob := range s.blobs {
		if blob.installed != nil && blob.staged != nil {
			finalized, err := finalization.FinalizeBlobInTransaction(ctx, tx, blob.installed, now)
			if err != nil {
				return nil, err
			}
			detected := blob.staged.DetectedMediaType
			resolved[blob.id] = &liveBlob{id: finalized.ID, size: blob.size, detected: &detected}
			continue
		}
		live, err := liveBlobID(ctx, tx, s.workspaceID, blob.sha256, blob.size)
		if err != nil {
			return nil, err
		}
		if live != nil {
			resolved[blob.id] = &liveBlob{id: *live, size: blob.size}
		} else {
			resolved[blob.id] = nil
		}
	}
	return resolved, nil
}

// discard abandons staged bytes after a failed restore. A committed restore completed them.
func (s *blobStaging) discard(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	for _, blob := range s.blobs {
		if blob.staged != nil {
			_ = s.uploads.Discard(ctx, blob.staged)
			blob.staged = nil
		}
	}
}

// liveBlobID is the workspace's live blob of these bytes.
func liveBlobID(ctx context.Context, q db.Querier, workspaceID id.ID, sha string, size int64) (*id.ID, error) {
	var blobID id.ID
	err := q.QueryRowContext(ctx, "SELECT id FROM attachment_blobs WHERE workspace_id = $1 AND sha256 = $2 "+
		"AND byte_size = $3 AND deleted_at IS NULL", workspaceID, sha, size).Scan(&blobID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &blobID, nil
}

func requireLiveWorkspace(ctx context.Context, tx *sql.Tx, workspaceID id.ID) error {
	live, err := exists(ctx, tx, "SELECT EXISTS(SELECT 1 FROM workspaces WHERE id = $1 AND deleted_at IS NULL)",
		workspaceID)
	if err != nil {
		return err
	}
	if !live {
		return ErrWorkspaceNotFound
	}
	return nil
}

// snapshotDatabaseData is the database data of snapshotPages in the snapshot: properties and views of its
// database pages, values of every page. Snapshots from before databases have none of the tables.
func snapshotDatabaseData(ctx context.Context, reader *backup.SnapshotReader, workspace string,
	snapshotPages []snapshotPage) (databases.DatabaseData, error) {
	var data databases.DatabaseData
	if columns, err := reader.Columns(ctx, "page_property_values"); err != nil || columns == nil {
		return data, err
	}
	databaseIDs, pageIDs := map[string]bool{}, map[string]bool{}
	for _, page := range snapshotPages {
		if page.kind == pages.KindDatabase {
			databaseIDs[page.id.String()] = true
		}
		pageIDs[page.id.String()] = true
	}
	columns := []string{"id", "workspace_id", "database_id", "name", "type", "config_json", "position"}
	ofDatabases := func(row backup.SnapshotRow) bool {
		databaseID, ok := row.Get("database_id")
		return inWorkspace(workspace)(row) && ok && databaseIDs[databaseID]
	}
	corrupt := unreadable("a database row is invalid")
	stored := func(row backup.SnapshotRow) (rowID, databaseText, name, kind, config string, position int64, ok bool) {
		rowID, ok1 := row.Get("id")
		databaseText, ok2 := row.Get("database_id")
		name, _ = row.Get("name")
		kind, _ = row.Get("type")
		config, hasConfig := row.Get("config_json")
		if !hasConfig {
			config = "{}"
		}
		return rowID, databaseText, name, kind, config, millis(row, "position"), ok1 && ok2
	}
	properties, err := reader.Rows(ctx, "database_properties", columns, ofDatabases)
	if err != nil {
		return data, err
	}
	for _, row := range properties {
		propertyID, databaseText, name, kind, config, position, ok := stored(row)
		if !ok {
			continue
		}
		property, err := databases.PropertyFromStored(propertyID, name, kind, config, position)
		if err != nil {
			return data, corrupt
		}
		databaseID, err := parseSnapshotID(databaseText)
		if err != nil {
			return data, err
		}
		data.AddProperty(databaseID, property)
	}
	// Only the databases' own views: the views of linked view blocks went with their links.
	viewTable, err := reader.Columns(ctx, "database_views")
	if err != nil {
		return data, err
	}
	viewColumns := columns
	for _, name := range viewTable {
		if name == "link_id" {
			viewColumns = append(append([]string{}, columns...), "link_id")
			break
		}
	}
	views, err := reader.Rows(ctx, "database_views", viewColumns, func(row backup.SnapshotRow) bool {
		_, linked := row.Get("link_id")
		return ofDatabases(row) && !linked
	})
	if err != nil {
		return data, err
	}
	for _, row := range views {
		viewID, databaseText, name, kind, config, position, ok := stored(row)
		if !ok {
			continue
		}
		view, err := databases.ViewFromStored(viewID, name, kind, config, position)
		if err != nil {
			return data, corrupt
		}
		databaseID, err := parseSnapshotID(databaseText)
		if err != nil {
			return data, err
		}
		data.AddView(databaseID, view)
	}
	// Templates stay templates when their database comes with them (older snapshots have none).
	if templateTable, err := reader.Columns(ctx, "database_templates"); err != nil {
		return data, err
	} else if templateTable != nil {
		templates, err := reader.Rows(ctx, "database_templates", []string{"page_id", "workspace_id", "database_id",
			"name", "placeholders_json", "position"}, func(row backup.SnapshotRow) bool {
			pageID, ok := row.Get("page_id")
			return ofDatabases(row) && ok && pageIDs[pageID]
		})
		if err != nil {
			return data, err
		}
		for _, row := range templates {
			pageText, ok1 := row.Get("page_id")
			databaseText, ok2 := row.Get("database_id")
			name, ok3 := row.Get("name")
			if !ok1 || !ok2 || !ok3 {
				continue
			}
			template := databases.TemplateCopy{Name: name, Position: millis(row, "position")}
			if template.PageID, err = parseSnapshotID(pageText); err != nil {
				return data, err
			}
			if template.DatabaseID, err = parseSnapshotID(databaseText); err != nil {
				return data, err
			}
			if template.PlaceholdersJSON, ok1 = row.Get("placeholders_json"); !ok1 {
				template.PlaceholdersJSON = "{}"
			}
			data.AddTemplate(template)
		}
	}
	values, err := reader.Rows(ctx, "page_property_values", []string{"workspace_id", "page_id", "property_id",
		"value_json"}, func(row backup.SnapshotRow) bool {
		pageID, ok := row.Get("page_id")
		return inWorkspace(workspace)(row) && ok && pageIDs[pageID]
	})
	if err != nil {
		return data, err
	}
	for _, row := range values {
		pageText, ok1 := row.Get("page_id")
		propertyText, ok2 := row.Get("property_id")
		value, ok3 := row.Get("value_json")
		if !ok1 || !ok2 || !ok3 {
			continue
		}
		stored := databases.StoredValue{ValueJSON: value}
		if stored.PageID, err = parseSnapshotID(pageText); err != nil {
			return data, err
		}
		if stored.PropertyID, err = parseSnapshotID(propertyText); err != nil {
			return data, err
		}
		data.Values = append(data.Values, stored)
	}
	return data, nil
}

// optionalColumns is the ones of wanted that the snapshot's table has (older schemas lack some).
func optionalColumns(ctx context.Context, reader *backup.SnapshotReader, table string, wanted ...string) ([]string,
	error) {
	columns, err := reader.Columns(ctx, table)
	if err != nil {
		return nil, err
	}
	if columns == nil {
		return nil, unreadable("the snapshot has no table " + table)
	}
	var out []string
	for _, column := range wanted {
		for _, name := range columns {
			if name == column {
				out = append(out, column)
				break
			}
		}
	}
	return out, nil
}

// pageError maps a page error: a database error stays one; any other page error means the snapshot
// holds data the live schema refuses.
func pageError(err error) error {
	if errors.Is(err, databases.ErrCorrupt) || errors.Is(err, pages.ErrCorrupt) {
		return unreadable("a page id is invalid")
	}
	return err
}

func parseSnapshotID(value string) (id.ID, error) {
	parsed, err := id.Parse(value)
	if err != nil {
		return id.ID{}, unreadable(value + " is not a valid id")
	}
	return parsed, nil
}

func parseOptionalID(value *string) (*id.ID, error) {
	if value == nil {
		return nil, nil
	}
	parsed, err := parseSnapshotID(*value)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

// parseColumnID is the id in column; false when it is missing or not an id.
func parseColumnID(row backup.SnapshotRow, column string) (id.ID, bool) {
	value, ok := row.Get(column)
	if !ok {
		return id.ID{}, false
	}
	parsed, err := id.Parse(value)
	return parsed, err == nil
}

// millis is a whole number column; 0 when it is missing or not a number.
func millis(row backup.SnapshotRow, column string) int64 {
	value, _ := row.Get(column)
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0
	}
	return parsed
}

func optionalInt(row backup.SnapshotRow, column string) *int64 {
	value, ok := row.Get(column)
	if !ok {
		return nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return nil
	}
	return &parsed
}

func optionalText(row backup.SnapshotRow, column string) *string {
	value, ok := row.Get(column)
	if !ok {
		return nil
	}
	return &value
}

// fileName is a file name the upload path accepts.
func fileName(name string, ok bool) string {
	if trimmed := strings.TrimSpace(name); ok && trimmed != "" {
		return trimmed
	}
	return "file"
}

// attachmentPath is the path of a task attachment (its /download URL starts with it).
func attachmentPath(workspaceID, taskID, attachmentID id.ID) string {
	return fmt.Sprintf("/api/v1/workspaces/%s/tasks/%s/attachments/%s/", workspaceID, taskID, attachmentID)
}

func inWorkspace(workspace string) func(backup.SnapshotRow) bool {
	return columnIs("workspace_id", workspace)
}

func columnIs(column, want string) func(backup.SnapshotRow) bool {
	return func(row backup.SnapshotRow) bool {
		value, ok := row.Get(column)
		return ok && value == want
	}
}

// firstName is the name of the first row of table whose id is rowID.
func firstName(ctx context.Context, reader *backup.SnapshotReader, table, rowID string) (*string, error) {
	rows, err := reader.Rows(ctx, table, []string{"id", "name"}, columnIs("id", rowID))
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return optionalText(rows[0], "name"), nil
}

func equalOptional(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func flag(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

func exists(ctx context.Context, q db.Querier, query string, args ...any) (bool, error) {
	var found db.Flag
	err := q.QueryRowContext(ctx, query, args...).Scan(&found)
	return bool(found), err
}

func optionalString(ctx context.Context, q db.Querier, query string, args ...any) (*string, error) {
	var value string
	err := q.QueryRowContext(ctx, query, args...).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &value, nil
}

func queryStrings(ctx context.Context, q db.Querier, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}

// queryPairs is the rows of a query of two text columns.
func queryPairs(ctx context.Context, q db.Querier, query string, args ...any) ([][2]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var pair [2]string
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			return nil, err
		}
		out = append(out, pair)
	}
	return out, rows.Err()
}

// rustLower lower-cases text with the full Unicode case mapping. A Caser keeps state, so each call makes its own.
func rustLower(text string) string {
	for i := 0; i < len(text); i++ {
		if text[i] >= 0x80 {
			return cases.Lower(language.Und).String(text)
		}
	}
	return strings.ToLower(text)
}
