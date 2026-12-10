package pages

// zz_d5.go (D5, docs databases): the copy of a template's body. It needs this
// package's Remap, ContentText, LiveSubtree and CopyPages, and databases sits below pages, so databases calls it
// through hooks.CopyPageBody and hooks.CopyTemplateIntoRow, set here.

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"

	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	hooks.CopyPageBody = copyTemplateBody
	hooks.CopyTemplateIntoRow = copyTemplateIntoRow
	hooks.PrepareCSVDatabasePage = prepareCSVDatabasePage
	hooks.CreateCSVDatabasePage = createCSVDatabasePage
	hooks.PageNotFound = func() error { return NotFound() }
}

// prepareCSVDatabasePage checks the page fields of a CSV database as create_database_from_csv does, in its order:
// parent (an unparseable id is 404), space, title, position.
func prepareCSVDatabasePage(page hooks.CSVDatabasePage) (any, error) {
	input := CreatePage{Kind: KindDatabase}
	if page.ParentID != nil {
		parentID, err := httpx.ParseID(*page.ParentID, NotFound())
		if err != nil {
			return nil, err
		}
		input.ParentID = &parentID
	}
	space, err := SpaceRequestOf(page.TeamspaceID, page.Private)
	if err != nil {
		return nil, err
	}
	input.Space = space
	if input.Title, err = validTitle(page.Title); err != nil {
		return nil, err
	}
	if page.Position != nil && *page.Position < 0 {
		return nil, httpx.Validation("position")
	}
	input.Position = page.Position
	return input, nil
}

// createCSVDatabasePage is Store.insert of a database with a given schema (create_database_with_id): the trial
// counts the page and its imported rows, the schema's properties and view are written with the page, and its rows
// after that commit, 200 per transaction.
func createCSVDatabasePage(ctx context.Context, database *db.Database, workspaceID, actorID id.ID, prepared any,
	schema any, requestID string, now timestamp.Millis) (any, error) {
	record, err := insertCSVDatabase(ctx, database, id.New(), workspaceID, actorID, prepared.(CreatePage),
		schema.(*databases.DatabaseSchema), requestID, now)
	if err != nil {
		return nil, Problem(err)
	}
	return record, nil
}

func insertCSVDatabase(ctx context.Context, database *db.Database, pageID, workspaceID, actorID id.ID,
	input CreatePage, schema *databases.DatabaseSchema, requestID string, now timestamp.Millis) (Record, error) {
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return Record{}, err
	}
	if err := hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitPages,
		1+int64(schema.RowCount())); err != nil {
		return Record{}, err
	}
	space, err := resolveSpace(ctx, tx, workspaceID, actorID, input.ParentID, input.Space, nil)
	if err != nil {
		return Record{}, err
	}
	if input.ParentID != nil {
		inDatabase, err := IsDatabase(ctx, tx, *input.ParentID)
		if err != nil {
			return Record{}, err
		}
		if inDatabase {
			return Record{}, ErrDatabaseInDatabase
		}
	}
	siblings, err := siblingIDs(ctx, tx, workspaceID, space, input.ParentID, pageID)
	if err != nil {
		return Record{}, err
	}
	index := insertIndex(input.Position, len(siblings))
	siblings = insertAt(siblings, index, pageID)
	if _, err := tx.ExecContext(ctx, "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, owner_id, title, "+
		"icon, position, creator_id, updated_by, version, created_at, updated_at, content_json, content_text, kind, "+
		"title_key) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 0, $11, $12, $13, $14, $15, $16)",
		pageID, workspaceID, input.ParentID, space.teamspaceColumn(), space.ownerColumn(), input.Title, input.Icon,
		int64(index), actorID, actorID, now, now, marshalBlocks(nil), ContentText(nil),
		string(KindDatabase), databases.TextKey(input.Title)); err != nil {
		return Record{}, err
	}
	if err := databases.InsertSchemaOf(ctx, tx, workspaceID, pageID, space.teamspaceColumn(), actorID, schema,
		now); err != nil {
		return Record{}, err
	}
	if _, err := databases.CarryRowValues(ctx, tx, workspaceID, pageID, nil, nil, actorID, requestID, now); err != nil {
		return Record{}, err
	}
	if err := Renumber(ctx, tx, siblings, pageID); err != nil {
		return Record{}, err
	}
	epoch, err := collabGeneration(ctx, tx)
	if err != nil {
		return Record{}, err
	}
	updatedByUser, err := userInTx(ctx, tx, actorID)
	if err != nil {
		return Record{}, err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "page.created", "page", pageID, requestID,
		now); err != nil {
		return Record{}, err
	}
	if err := tx.Commit(); err != nil {
		return Record{}, err
	}
	// The rows go in after the commit that made the database, 200 per transaction.
	if err := databases.InsertSchemaRows(ctx, database, workspaceID, pageID, space.teamspaceColumn(), actorID, schema,
		now); err != nil {
		return Record{}, err
	}
	return Record{ID: pageID, WorkspaceID: workspaceID, ParentID: input.ParentID, TeamspaceID: space.TeamspaceID(),
		Private: space.Private, Kind: KindDatabase, Title: input.Title, Content: []any{}, Position: int64(index),
		CreatorID: actorID, UpdatedBy: actorID, CreatedAt: now, UpdatedAt: now, CollabEpoch: epoch,
		UpdatedByUser: updatedByUser}, nil
}

// copyTemplateIntoRow writes the body and the live sub-pages of template templateID into the new row rowID, as a
// duplicate does (CopyPages); the sub-pages are pages of the row, not rows. It returns the template's copied
// files.
func copyTemplateIntoRow(ctx context.Context, tx *sql.Tx, workspaceID, templateID id.ID, content []any, rowID id.ID,
	teamspaceID, ownerID *id.ID, actorID id.ID, requestID string, now timestamp.Millis) (hooks.FileCopies, error) {
	subPages, err := LiveSubtree(ctx, tx, templateID)
	if err != nil {
		return nil, err
	}
	if err := hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitPages, int64(len(subPages))); err != nil {
		return nil, err
	}
	pages := make(map[id.ID]id.ID, len(subPages)+1)
	for _, page := range subPages {
		pages[page.ID] = id.New()
	}
	pages[templateID] = rowID
	copies, err := copyTemplateBody(ctx, tx, workspaceID, templateID, content, pages, actorID, now)
	if err != nil {
		return nil, err
	}
	space := PrivateSpace(actorID)
	if ownerID != nil {
		space = PrivateSpace(*ownerID)
	}
	if teamspaceID != nil {
		space = TeamspaceSpace(*teamspaceID)
	}
	if _, err := CopyPages(ctx, tx, workspaceID, subPages, pages, space, actorID, requestID, now, nil); err != nil {
		return nil, err
	}
	return copies, nil
}

// copyTemplateBody writes the body of sourceID (content, flushed by the caller) into its copy in pages, as a
// duplicate does: the page's files are copied, and their URLs, the links of linked view blocks and references to
// pages of pages point at the copies. It returns the copied files.
func copyTemplateBody(ctx context.Context, tx *sql.Tx, workspaceID, sourceID id.ID, content []any,
	pages map[id.ID]id.ID, actorID id.ID, now timestamp.Millis) (hooks.FileCopies, error) {
	targetID := pages[sourceID]
	type fileRow struct {
		copy                   id.ID
		blobID, fileName, mime string
		size                   int64
	}
	files := databases.FileCopies{}
	var copies []fileRow
	rows, err := tx.QueryContext(ctx, "SELECT id, blob_id, file_name, mime_type, size_bytes FROM page_files "+
		"WHERE page_id = $1 AND workspace_id = $2 ORDER BY created_at, id", sourceID, workspaceID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var fileID id.ID
		row := fileRow{copy: id.New()}
		if err := rows.Scan(&fileID, &row.blobID, &row.fileName, &row.mime, &row.size); err != nil {
			rows.Close()
			return nil, err
		}
		files[[2]id.ID{sourceID, fileID}] = [2]id.ID{targetID, row.copy}
		copies = append(copies, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	found := databases.BlockLinks(content)
	linked, err := databases.LinkedDatabases(ctx, tx, workspaceID, found)
	if err != nil {
		return nil, err
	}
	var linkCopies []databases.LinkCopy
	links := map[id.ID]id.ID{}
	for _, linkID := range found {
		databaseID, ok := linked[linkID]
		if _, seen := links[linkID]; !ok || seen {
			continue
		}
		copy := databases.LinkCopy{LinkID: linkID, CopyID: id.New(), DatabaseID: databaseID, HostPageID: targetID}
		linkCopies = append(linkCopies, copy)
		links[linkID] = copy.CopyID
	}
	remap := Remap{WorkspaceID: workspaceID, Pages: pages, Files: files, Links: links}
	body, _ := remap.Value(append([]any{}, content...), "").([]any)
	if _, err := tx.ExecContext(ctx, "UPDATE pages SET content_json = $1, content_text = $2 WHERE id = $3",
		marshalBlocks(body), ContentText(body), targetID); err != nil {
		return nil, err
	}
	for _, row := range copies {
		if _, err := tx.ExecContext(ctx, "INSERT INTO page_files (id, workspace_id, page_id, blob_id, file_name, "+
			"mime_type, size_bytes, uploaded_by, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)", row.copy,
			workspaceID, targetID, row.blobID, row.fileName, row.mime, row.size, actorID, now); err != nil {
			return nil, err
		}
	}
	if err := databases.CopyLinks(ctx, tx, workspaceID, linkCopies, pages, map[id.ID]id.ID{}, actorID,
		now); err != nil {
		return nil, err
	}
	return files, nil
}
