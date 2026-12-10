package pages

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/collab"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Trash is the pages trashed directly (not along with an ancestor), newest first.
func (s *Store) Trash(ctx context.Context, workspaceID, actorID id.ID, now timestamp.Millis) (Trash, error) {
	actor, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return Trash{}, err
	}
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT "+summaryColumns+", pages.deleted_at AS deleted_at FROM pages "+
		"WHERE pages.workspace_id = $1 AND pages.deleted_at > $2 AND pages.trashed_with = pages.id "+
		"AND "+Visible(3)+" ORDER BY pages.deleted_at DESC, pages.id DESC",
		workspaceID, now.Int64()-trashRetentionMillis, actorID)
	if err != nil {
		return Trash{}, err
	}
	defer rows.Close()
	items := []TrashedPage{}
	for rows.Next() {
		var deletedAt timestamp.Millis
		summary, err := scanSummary(rows, &deletedAt)
		if err != nil {
			return Trash{}, err
		}
		items = append(items, TrashedPage{ID: summary.ID, ParentID: summary.ParentID, TeamspaceID: summary.TeamspaceID,
			Private: summary.Private, CanPurge: actor.CanPurgePage(summary.Private), Title: summary.Title,
			Icon: summary.Icon, Kind: summary.Kind, Position: summary.Position, Version: summary.Version,
			UpdatedAt: summary.UpdatedAt, DeletedAt: deletedAt})
	}
	return Trash{Items: items}, rows.Err()
}

// TrashedPage is a trashed page within retention that the caller can see (the trash list's rule), with the
// sub-pages trashed along with it; ErrNotFound otherwise.
func (s *Store) TrashedPage(ctx context.Context, workspaceID, pageID, actorID id.ID,
	now timestamp.Millis) (TrashedPageDetail, error) {
	actor, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return TrashedPageDetail{}, err
	}
	var batch string
	page, err := scanRecord(s.db.Pool().QueryRowContext(ctx, "SELECT "+pageColumns+", trashed_with FROM pages "+
		"WHERE id = $1 AND workspace_id = $2 AND deleted_at > $3 AND trashed_with IS NOT NULL AND "+Visible(4),
		pageID, workspaceID, now.Int64()-trashRetentionMillis, actorID), &batch)
	if err != nil {
		return TrashedPageDetail{}, noRows(err, ErrNotFound)
	}
	if page.DeletedAt == nil {
		return TrashedPageDetail{}, ErrCorrupt
	}
	// Delete stamps the batch and its audit event with the same time.
	var deletedBy *id.ID
	var actor_ *string
	err = s.db.Pool().QueryRowContext(ctx, "SELECT actor_id FROM audit_events WHERE workspace_id = $1 "+
		"AND occurred_at = $2 AND action = 'page.deleted' AND resource_id = $3 ORDER BY id DESC LIMIT 1",
		workspaceID, *page.DeletedAt, batch).Scan(&actor_)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return TrashedPageDetail{}, err
	case actor_ != nil:
		parsed, err := id.Parse(*actor_)
		if err != nil {
			return TrashedPageDetail{}, ErrCorrupt
		}
		deletedBy = &parsed
	}
	subPages, err := querySummaries(ctx, s.db.Pool(), "WITH RECURSIVE subtree(id) AS ( "+
		"SELECT pages.id FROM pages WHERE pages.parent_id = $1 AND pages.trashed_with = $2 "+
		"UNION ALL "+
		"SELECT pages.id FROM pages JOIN subtree ON pages.parent_id = subtree.id "+
		"WHERE pages.trashed_with = $2 "+
		") "+
		"SELECT "+summaryColumns+" FROM pages WHERE pages.workspace_id = $3 "+
		"AND pages.deleted_at IS NOT NULL AND pages.id IN (SELECT id FROM subtree) "+
		"ORDER BY pages.parent_id, pages.position, pages.id", pageID, batch, workspaceID)
	if err != nil {
		return TrashedPageDetail{}, err
	}
	return TrashedPageDetail{Page: page, CanPurge: batch == pageID.String() && actor.CanPurgePage(page.Private),
		DeletedBy: deletedBy, SubPages: subPages.Items}, nil
}

// purgeRequest is what a purge re-checks in each of its transactions: one page trashed directly at
// expectedVersion (page true), or emptying the trash (page false).
type purgeRequest struct {
	page            bool
	expectedVersion uint64
}

// Purge deletes a page in the trash forever, with the sub-pages trashed along with it. Only pages trashed
// directly qualify (ErrNotTrashed otherwise, and for live pages). A private page can only be seen, and so purged,
// by its owner; teamspace pages need a workspace owner or admin.
func (s *Store) Purge(ctx context.Context, workspaceID, pageID, actorID id.ID, expectedVersion uint64,
	requestID string, now timestamp.Millis) error {
	err := s.purgeTrashedRoot(ctx, workspaceID, pageID, actorID, purgeRequest{page: true,
		expectedVersion: expectedVersion}, requestID, now)
	collab.RevalidateDatabase(s.db, &workspaceID)
	return err
}

// EmptyTrash deletes forever every trashed page the caller may purge: their own private pages, plus teamspace
// pages for workspace owners and admins. Purged counts the trash entries deleted; one restored meanwhile is
// skipped.
func (s *Store) EmptyTrash(ctx context.Context, workspaceID, actorID id.ID, requestID string,
	now timestamp.Millis) (TrashEmptied, error) {
	result, err := s.emptyTrashRoots(ctx, workspaceID, actorID, requestID, now)
	collab.RevalidateDatabase(s.db, &workspaceID)
	return result, err
}

func (s *Store) emptyTrashRoots(ctx context.Context, workspaceID, actorID id.ID, requestID string,
	now timestamp.Millis) (TrashEmptied, error) {
	actor, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return TrashEmptied{}, err
	}
	roots, err := queryIDs(ctx, s.db.Pool(), "SELECT id FROM pages WHERE workspace_id = $1 AND deleted_at IS NOT NULL "+
		"AND trashed_with = id AND (owner_id = $2 OR ($3 = 1 AND teamspace_id IS NOT NULL)) "+
		"ORDER BY deleted_at, id", workspaceID, actorID, boolInt(actor.CanPurgePage(false)))
	if err != nil {
		return TrashEmptied{}, err
	}
	var purged uint64
	for _, root := range roots {
		err := s.purgeTrashedRoot(ctx, workspaceID, root, actorID, purgeRequest{}, requestID, now)
		switch {
		case err == nil:
			purged++
		case errors.Is(err, ErrNotTrashed):
		default:
			return TrashEmptied{}, err
		}
	}
	return TrashEmptied{Purged: purged}, nil
}

// purgeTrashedRoot deletes the trashed page root and the pages trashed along with it, purgeBatch per write
// transaction, deepest first: the root goes in the last batch, so a run that stopped midway leaves it in the trash
// for a retry to finish. Each transaction re-checks access and that the root is still in the trash.
func (s *Store) purgeTrashedRoot(ctx context.Context, workspaceID, root, actorID id.ID, request purgeRequest,
	requestID string, now timestamp.Millis) error {
	var purged int64
	for {
		done, err := s.purgeBatch(ctx, workspaceID, root, actorID, request, requestID, now, &purged)
		if err != nil || done {
			return err
		}
	}
}

func (s *Store) purgeBatch(ctx context.Context, workspaceID, root, actorID id.ID, request purgeRequest,
	requestID string, now timestamp.Millis, purged *int64) (bool, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := checkPurgeable(ctx, tx, workspaceID, root, actorID, request); err != nil {
		return false, err
	}
	ids, err := queryStrings(ctx, tx, "WITH RECURSIVE subtree(id, depth) AS ( "+
		"SELECT $1, 0 "+
		"UNION ALL "+
		"SELECT pages.id, subtree.depth + 1 FROM pages JOIN subtree ON pages.parent_id = subtree.id "+
		"WHERE pages.deleted_at IS NOT NULL AND pages.trashed_with = $2 "+
		") "+
		"SELECT id FROM subtree ORDER BY depth DESC, id LIMIT $3", root, root, int64(purgeBatch))
	if err != nil {
		return false, err
	}
	rootGone := false
	for _, pageID := range ids {
		result, err := tx.ExecContext(ctx, "DELETE FROM pages WHERE id = $1 AND deleted_at IS NOT NULL", pageID)
		if err != nil {
			return false, err
		}
		deleted, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		*purged += deleted
		rootGone = rootGone || (deleted > 0 && pageID == root.String())
	}
	if rootGone {
		if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "page.purged",
			Outcome: audit.Success, ResourceType: "page", ResourceID: &root, RequestID: requestID,
			Metadata: map[string]any{"pages": *purged}, Now: now}); err != nil {
			return false, err
		}
	}
	return rootGone, tx.Commit()
}

func checkPurgeable(ctx context.Context, tx *sql.Tx, workspaceID, root, actorID id.ID, request purgeRequest) error {
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return err
	}
	if !request.page {
		var found int64
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM pages WHERE id = $1 AND workspace_id = $2 "+
			"AND deleted_at IS NOT NULL AND trashed_with = id "+
			"AND (owner_id = $3 OR ($4 = 1 AND teamspace_id IS NOT NULL))",
			root, workspaceID, actorID, boolInt(actor.CanPurgePage(false))).Scan(&found); err != nil {
			return err
		}
		if found == 0 {
			return ErrNotTrashed
		}
		return nil
	}
	var inTrash db.Flag
	if err := tx.QueryRowContext(ctx, "SELECT deleted_at IS NOT NULL AND trashed_with IS NOT DISTINCT FROM id AS in_trash "+
		"FROM pages WHERE id = $1 AND workspace_id = $2 AND "+Visible(3), root, workspaceID, actorID).
		Scan(&inTrash); err != nil {
		return noRows(err, ErrNotFound)
	}
	if !inTrash {
		return ErrNotTrashed
	}
	current, err := PageInTx(ctx, tx, workspaceID, root, actorID, true)
	if err != nil {
		return err
	}
	if !actor.CanPurgePage(current.TeamspaceID == nil) {
		return ErrForbidden
	}
	return checkVersion(request.expectedVersion, current.Version, &current)
}

// Duplicate copies a live page the caller can see (with includeChildren, its whole live subtree in order) into
// the same space, the copy placed right after the original. The new root is titled "<title> (copy)". Files are
// shared, not copied: each copy gets its own page_files rows for the same blobs, and file URLs, `page` blocks and
// /docs/<id> links that point inside the copied pages are rewritten to the copies.
func (s *Store) Duplicate(ctx context.Context, workspaceID, pageID, actorID id.ID, includeChildren bool,
	requestID string, now timestamp.Millis) (Record, error) {
	// Open documents first write their latest edits into content_json, which is copied.
	if hub := collab.Existing(s.db); hub != nil {
		hub.FlushWorkspace(ctx, workspaceID)
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return Record{}, err
	}
	source, err := PageInTx(ctx, tx, workspaceID, pageID, actorID, false)
	if err != nil {
		return Record{}, err
	}
	space := source.space(actorID)
	// A copied row is one more row of the same database; its sub-pages are not rows.
	rowOf := source.DatabaseID
	if rowOf != nil {
		if err := databases.EnsureRowCapacity(ctx, tx, *rowOf, 1); err != nil {
			return Record{}, err
		}
	}
	// A database's rows are its content: they are always copied. The rows of a large database are copied after
	// the commit, by a job.
	includeChildren = includeChildren || source.Kind == KindDatabase
	originals := []Record{source}
	var large []largeDatabase
	if includeChildren {
		if large, err = largeDatabases(ctx, tx, workspaceID, pageID); err != nil {
			return Record{}, err
		}
		subtree, err := subtreeWithoutRows(ctx, tx, pageID, large)
		if err != nil {
			return Record{}, err
		}
		originals = append(originals, subtree...)
	}
	copies := int64(len(originals))
	for _, database := range large {
		copies += database.Rows
	}
	if err := hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitPages, copies); err != nil {
		return Record{}, err
	}
	pages := make(map[id.ID]id.ID, len(originals))
	for _, original := range originals {
		pages[original.ID] = id.New()
	}
	properties, err := CopyPages(ctx, tx, workspaceID, originals, pages, space, actorID, requestID, now, nil)
	if err != nil {
		return Record{}, err
	}
	for _, database := range large {
		if err := queueCopyRows(ctx, tx, copyRows{WorkspaceID: workspaceID, SourceID: database.ID,
			CopyID: pages[database.ID], ActorID: actorID, RequestID: requestID, Properties: properties},
			now); err != nil {
			return Record{}, err
		}
	}
	if rowOf != nil {
		if err := databases.RenumberCopy(ctx, tx, workspaceID, *rowOf, pages[pageID], actorID, now); err != nil {
			return Record{}, err
		}
	}
	// The copy goes right after the original among the original's siblings.
	root, err := PageInTx(ctx, tx, workspaceID, pages[pageID], actorID, false)
	if err != nil {
		return Record{}, err
	}
	siblings, err := siblingIDs(ctx, tx, workspaceID, space, root.ParentID, root.ID)
	if err != nil {
		return Record{}, err
	}
	index := len(siblings)
	if at := indexOf(siblings, pageID); at >= 0 {
		index = at + 1
	}
	siblings = insertAt(siblings, index, root.ID)
	if err := Renumber(ctx, tx, siblings, root.ID); err != nil {
		return Record{}, err
	}
	if root.Position, err = positionOf(ctx, tx, root.ID); err != nil {
		return Record{}, err
	}
	if err := tx.Commit(); err != nil {
		return Record{}, err
	}
	return root, nil
}

// CopyPages writes a copy of each of originals (parents first) with the id pages gives it, in space. A page goes
// under its parent's copy, after the siblings copied before it; a page whose parent is not in pages keeps its
// parent at position 0, titled "<title> (copy)". Files are shared: each copy gets its own page_files rows for the
// same blobs. Linked view blocks get their own links, databases come with their properties, views and templates,
// and file URLs, `page` blocks and /docs/<id> links that point at a page of pages point at its copy (copy_pages).
// With into, the rows among originals go into a database copy made before. It returns the copied property ids
// (original id → copy id).
func CopyPages(ctx context.Context, tx *sql.Tx, workspaceID id.ID, originals []Record, pages map[id.ID]id.ID,
	space Space, actorID id.ID, requestID string, now timestamp.Millis, into *CopyInto) (map[id.ID]id.ID, error) {
	type fileRow struct {
		page, file             id.ID
		blobID, fileName, mime string
		size                   int64
	}
	filesCopied := databases.FileCopies{}
	var fileRows []fileRow
	for _, page := range originals {
		rows, err := tx.QueryContext(ctx, "SELECT id, blob_id, file_name, mime_type, size_bytes FROM page_files "+
			"WHERE page_id = $1 AND workspace_id = $2 ORDER BY created_at, id", page.ID, workspaceID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var (
				fileID id.ID
				row    fileRow
			)
			if err := rows.Scan(&fileID, &row.blobID, &row.fileName, &row.mime, &row.size); err != nil {
				rows.Close()
				return nil, err
			}
			row.page, row.file = pages[page.ID], id.New()
			filesCopied[[2]id.ID{page.ID, fileID}] = [2]id.ID{row.page, row.file}
			fileRows = append(fileRows, row)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	// Each linked view block gets its own link, with copies of the link's views.
	var linkCopies []databases.LinkCopy
	for _, original := range originals {
		found := databases.BlockLinks(original.Content)
		linked, err := databases.LinkedDatabases(ctx, tx, workspaceID, found)
		if err != nil {
			return nil, err
		}
		// The link ids follow the blocks.
		for _, linkID := range found {
			databaseID, ok := linked[linkID]
			if !ok {
				continue
			}
			seen := false
			for _, copy := range linkCopies {
				seen = seen || copy.LinkID == linkID
			}
			if !seen {
				linkCopies = append(linkCopies, databases.LinkCopy{LinkID: linkID, CopyID: id.New(),
					DatabaseID: databaseID, HostPageID: pages[original.ID]})
			}
		}
	}
	links := map[id.ID]id.ID{}
	for _, copy := range linkCopies {
		links[copy.LinkID] = copy.CopyID
	}
	remap := Remap{WorkspaceID: workspaceID, Pages: pages, Files: filesCopied, Links: links}
	childPositions := map[id.ID]int64{}
	var rowsInto *databases.RowsInto
	if into != nil {
		childPositions[into.CopyID] = into.FirstPosition
		remap.Pages = maps.Clone(pages)
		maps.Copy(remap.Pages, into.Linked)
		rowsInto = &into.Rows
	}
	for _, original := range originals {
		pageID := pages[original.ID]
		parentID, title, position := original.ParentID, copyTitle(original.Title), int64(0)
		if original.ParentID != nil {
			if parent, ok := pages[*original.ParentID]; ok {
				childPositions[parent]++
				parentID, title, position = &parent, original.Title, childPositions[parent]-1
			}
		}
		content, _ := remap.Value(cloneValue(original.Content), "").([]any)
		if content == nil {
			content = []any{}
		}
		coverURL := original.CoverURL
		if coverURL != nil {
			if mapped, ok := remap.URL(*coverURL); ok {
				coverURL = &mapped
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, owner_id, title, icon, "+
			"cover_url, cover_position, content_json, content_text, position, creator_id, updated_by, "+
			"version, created_at, updated_at, full_width, kind, title_key) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, 0, $15, $16, $17, $18, $19)",
			pageID, workspaceID, parentID, space.teamspaceColumn(), space.ownerColumn(), title, original.Icon, coverURL,
			original.CoverPosition, marshalBlocks(content), ContentText(content), position, actorID, actorID, now, now,
			boolInt(original.FullWidth), string(original.Kind), databases.TextKey(title)); err != nil {
			return nil, err
		}
		if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "page.duplicated",
			Outcome: audit.Success, ResourceType: "page", ResourceID: &pageID, RequestID: requestID,
			Metadata: map[string]any{"source_page_id": original.ID}, Now: now}); err != nil {
			return nil, err
		}
	}
	for _, row := range fileRows {
		if _, err := tx.ExecContext(ctx, "INSERT INTO page_files (id, workspace_id, page_id, blob_id, file_name, mime_type, "+
			"size_bytes, uploaded_by, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)",
			row.file, workspaceID, row.page, row.blobID, row.fileName, row.mime, row.size, actorID, now); err != nil {
			return nil, err
		}
	}
	var databaseIDs []id.ID
	copied := make(map[id.ID]id.ID, len(originals))
	for _, page := range originals {
		if page.Kind == KindDatabase {
			databaseIDs = append(databaseIDs, page.ID)
		}
		// Only the copied pages bring their values (a template's own go through its row).
		copied[page.ID] = pages[page.ID]
	}
	propertyIDs, err := databases.CopyDatabaseData(ctx, tx, workspaceID, databaseIDs, copied, rowsInto, filesCopied,
		actorID, now)
	if err != nil {
		return nil, err
	}
	return propertyIDs, databases.CopyLinks(ctx, tx, workspaceID, linkCopies, pages, propertyIDs, actorID, now)
}

// Remap rewrites references into a duplicated set of pages to their copies.
type Remap struct {
	WorkspaceID id.ID
	// Original page id → copy id.
	Pages map[id.ID]id.ID
	// (original page id, original file id) → (copy page id, copy file id).
	Files databases.FileCopies
	// Original database_links id → copy id.
	Links map[id.ID]id.ID
}

// Value walks block JSON: pageId props of page blocks, databaseId and linkId props of database blocks, page-file
// URLs (image/file url props and anything else holding one) and /docs/<id> link targets. Text is left alone.
// value is changed in place where it can be; use the result.
func (m Remap) Value(value any, key string) any {
	switch v := value.(type) {
	case []any:
		for i, item := range v {
			v[i] = m.Value(item, "")
		}
		return v
	case map[string]any:
		for k, item := range v {
			v[k] = m.Value(item, k)
		}
		return v
	case string:
		switch key {
		case "text":
		case "pageId", "databaseId":
			if parsed, err := id.Parse(v); err == nil {
				if copy, ok := m.Pages[parsed]; ok {
					return copy.String()
				}
			}
		case "linkId":
			if parsed, err := id.Parse(v); err == nil {
				if copy, ok := m.Links[parsed]; ok {
					return copy.String()
				}
			}
		default:
			if url, ok := m.URL(v); ok {
				return url
			}
		}
	}
	return value
}

// URL is the copy's URL for a file of a copied page or a /docs/<id> link to a copied page.
func (m Remap) URL(url string) (string, bool) {
	if workspace, page, file, ok := pagefiles.ParseURL(url); ok {
		if workspace != m.WorkspaceID {
			return "", false
		}
		copy, ok := m.Files[[2]id.ID{page, file}]
		if !ok {
			return "", false
		}
		return pagefiles.URL(workspace, copy[0], copy[1]), true
	}
	rest, ok := strings.CutPrefix(url, "/docs/")
	if !ok {
		return "", false
	}
	parsed, err := id.Parse(rest)
	if err != nil {
		return "", false
	}
	copy, ok := m.Pages[parsed]
	if !ok {
		return "", false
	}
	return "/docs/" + copy.String(), true
}

// cloneValue deep-copies a JSON value.
func cloneValue(value any) any {
	switch v := value.(type) {
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = cloneValue(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = cloneValue(item)
		}
		return out
	}
	return value
}
