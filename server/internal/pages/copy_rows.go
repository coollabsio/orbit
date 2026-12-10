package pages

// The rows of a large database in a page duplicate: the request copies the database page, its properties, views
// and templates, and the docs.copy_rows job copies the rows with their sub-pages, CopyBatch rows per write
// transaction. A row's copy has an id derived from the database copy and the row, so a batch that committed is
// skipped when the job runs again.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// CopyBatch is the rows per write transaction of the job. A database with more rows is copied by the job.
const CopyBatch = databases.RowsPerTransaction

const CopyRowsJob = "docs.copy_rows"

func CopyRowsKind() jobs.JobKind { return jobs.NewJobKind(CopyRowsJob).WithConcurrencyLimit(1) }

// copyRows is the payload of a docs.copy_rows job: copy the rows of SourceID into CopyID.
type copyRows struct {
	WorkspaceID id.ID  `json:"workspace_id"`
	SourceID    id.ID  `json:"source_id"`
	CopyID      id.ID  `json:"copy_id"`
	ActorID     id.ID  `json:"actor_id"`
	RequestID   string `json:"request_id"`
	// The properties of the duplicated databases → their copies.
	Properties map[id.ID]id.ID `json:"properties"`
}

// CopyInto names rows that CopyPages puts into a database copy made before (a batch of the docs.copy_rows job).
type CopyInto struct {
	// The database copy; the copied rows take the positions from FirstPosition on.
	CopyID        id.ID
	FirstPosition int64
	Rows          databases.RowsInto
	// The copies of rows outside the batch that the batch's content links to.
	Linked map[id.ID]id.ID
}

// largeDatabase is a database in a duplicated subtree with more than CopyBatch live rows.
type largeDatabase struct {
	ID   id.ID
	Rows int64
}

// largeDatabases is the databases in the subtree of pageID (outside the rows of other databases) that have more
// than CopyBatch live rows.
func largeDatabases(ctx context.Context, tx *sql.Tx, workspaceID, pageID id.ID) ([]largeDatabase, error) {
	var found []id.ID
	rows, err := tx.QueryContext(ctx, "WITH RECURSIVE walk(page_id, kind) AS ( "+
		"SELECT id, kind FROM pages WHERE id = $1 "+
		"UNION ALL "+
		"SELECT pages.id, pages.kind FROM pages JOIN walk ON pages.parent_id = walk.page_id "+
		"WHERE pages.deleted_at IS NULL AND walk.kind <> 'database' "+
		") SELECT page_id FROM walk WHERE kind = 'database'", pageID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var databaseID id.ID
		if err := rows.Scan(&databaseID); err != nil {
			rows.Close()
			return nil, err
		}
		found = append(found, databaseID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var large []largeDatabase
	for _, databaseID := range found {
		var count int64
		if err := tx.QueryRowContext(ctx, "SELECT CAST(COUNT(*) AS BIGINT) FROM pages WHERE workspace_id = $1 "+
			"AND parent_id = $2 AND deleted_at IS NULL AND "+NotTemplate, workspaceID, databaseID).
			Scan(&count); err != nil {
			return nil, err
		}
		if count > CopyBatch {
			large = append(large, largeDatabase{ID: databaseID, Rows: count})
		}
	}
	return large, nil
}

// subtreeWithoutRows is the live subtree of pageID as LiveSubtree reads it, without the rows (and their
// sub-pages) of the databases in deferred. Their templates stay.
func subtreeWithoutRows(ctx context.Context, tx *sql.Tx, pageID id.ID, deferred []largeDatabase) ([]Record, error) {
	if len(deferred) == 0 {
		return LiveSubtree(ctx, tx, pageID)
	}
	query := db.NewSqlBuilder("WITH RECURSIVE subtree(page_id, depth) AS (SELECT ").PushBind(pageID).
		Push(", 0 UNION ALL SELECT pages.id, subtree.depth + 1 FROM pages " +
			"JOIN subtree ON pages.parent_id = subtree.page_id WHERE pages.deleted_at IS NULL " +
			"AND NOT (pages.parent_id IN (")
	list := query.Separated(", ")
	for _, database := range deferred {
		list.PushBind(database.ID)
	}
	query.Push(") AND " + NotTemplate + ")) SELECT " + pageColumns + " FROM pages " +
		"JOIN subtree ON subtree.page_id = pages.id " +
		"WHERE subtree.depth > 0 ORDER BY subtree.depth, pages.parent_id, pages.position, pages.id")
	return records(ctx, tx, query.SQL(), query.Args()...)
}

// records is the pages a query of pageColumns reads, in its order.
func records(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]Record, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Record
	for rows.Next() {
		record, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, record)
	}
	return list, rows.Err()
}

// queueCopyRows queues the job that copies the rows of job.SourceID into job.CopyID, in the transaction that
// made the copy.
func queueCopyRows(ctx context.Context, tx *sql.Tx, job copyRows, now timestamp.Millis) error {
	payload, err := json.Marshal(job)
	if err != nil {
		return err
	}
	_, err = jobs.EnqueueIn(ctx, tx, jobs.NewJob(CopyRowsKind(), payload, now).WithWorkspace(job.WorkspaceID.String()))
	return err
}

// copyRowID is the id of the copy of original in the copy rooted at copyID: the same on every run of the job. A
// UUIDv7 with the time of copyID.
func copyRowID(copyID, original id.ID) id.ID {
	source, row := copyID.Bytes(), original.Bytes()
	digest := sha256.Sum256(append(source[:], row[:]...))
	bytes := source
	copy(bytes[6:], digest[:10])
	bytes[6] = 0x70 | (bytes[6] & 0x0f)
	bytes[8] = 0x80 | (bytes[8] & 0x3f)
	return id.ID(bytes)
}

// pageRefs adds the page ids that Remap.Value would rewrite in value: pageId and databaseId props and /docs/<id>
// links.
func pageRefs(value any, key string, found map[string]bool) {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			pageRefs(item, "", found)
		}
	case map[string]any:
		for k, item := range v {
			pageRefs(item, k, found)
		}
	case string:
		switch key {
		case "text", "linkId":
		case "pageId", "databaseId":
			found[v] = true
		default:
			if rest, ok := strings.CutPrefix(v, "/docs/"); ok {
				found[rest] = true
			}
		}
	}
}

// RunCopyRowsJob runs a docs.copy_rows job to the end. Safe to run again after a stop: rows that have a copy are
// skipped. A copy or original that went away ends the job.
func (s *Store) RunCopyRowsJob(ctx context.Context, payload json.RawMessage) error {
	var job copyRows
	if err := json.Unmarshal(payload, &job); err != nil {
		return err
	}
	var after *databases.RowPlace
	for {
		last, err := s.copyRowsBatch(ctx, job, after)
		if err != nil || last == nil {
			return err
		}
		after = last
	}
}

// copyRowsBatch copies the rows after after (manual order) that have no copy yet, up to CopyBatch, in one
// workspace write transaction. It returns the last row read, nil at the end.
func (s *Store) copyRowsBatch(ctx context.Context, job copyRows, after *databases.RowPlace) (*databases.RowPlace,
	error) {
	tx, err := s.db.WorkspaceTransaction(ctx, job.WorkspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var teamspaceID, ownerID *id.ID
	live := "SELECT teamspace_id, owner_id FROM pages WHERE id = $1 AND workspace_id = $2 AND kind = 'database' " +
		"AND deleted_at IS NULL"
	if err := tx.QueryRowContext(ctx, live, job.SourceID, job.WorkspaceID).Scan(&teamspaceID, &ownerID); err != nil {
		return nil, noRows(err, nil)
	}
	if err := tx.QueryRowContext(ctx, live, job.CopyID, job.WorkspaceID).Scan(&teamspaceID, &ownerID); err != nil {
		return nil, noRows(err, nil)
	}
	var space Space
	switch {
	case teamspaceID != nil:
		space = TeamspaceSpace(*teamspaceID)
	case ownerID != nil:
		space = PrivateSpace(*ownerID)
	default:
		return nil, ErrCorrupt
	}
	places, err := databases.RowPlacesAfter(ctx, tx, job.WorkspaceID, job.SourceID, after, CopyBatch)
	if err != nil || len(places) == 0 {
		return nil, err
	}
	copies := make([]id.ID, len(places))
	for i, place := range places {
		copies[i] = copyRowID(job.CopyID, place.ID)
	}
	copied, err := existing(ctx, tx, copies)
	if err != nil {
		return nil, err
	}
	var fresh []id.ID
	for _, place := range places {
		if !copied[copyRowID(job.CopyID, place.ID)] {
			fresh = append(fresh, place.ID)
		}
	}
	if len(fresh) > 0 {
		if err := copyBatch(ctx, tx, job, space, fresh); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if len(places) < CopyBatch {
		return nil, nil
	}
	return &places[len(places)-1], nil
}

// copyBatch copies the rows fresh (in manual order) with their sub-pages into job.CopyID.
func copyBatch(ctx context.Context, tx *sql.Tx, job copyRows, space Space, fresh []id.ID) error {
	query := db.NewSqlBuilder("SELECT " + pageColumns + " FROM pages WHERE id IN (")
	list := query.Separated(", ")
	for _, rowID := range fresh {
		list.PushBind(rowID)
	}
	query.Push(") ORDER BY position, id")
	originals, err := records(ctx, tx, query.SQL(), query.Args()...)
	if err != nil {
		return err
	}
	for _, rowID := range fresh {
		subtree, err := LiveSubtree(ctx, tx, rowID)
		if err != nil {
			return err
		}
		originals = append(originals, subtree...)
	}
	pages := make(map[id.ID]id.ID, len(originals)+1)
	for _, page := range originals {
		pages[page.ID] = copyRowID(job.CopyID, page.ID)
	}
	linked, err := linkedRows(ctx, tx, job, originals, pages)
	if err != nil {
		return err
	}
	var firstPosition int64
	if err := tx.QueryRowContext(ctx, "SELECT CAST(COALESCE(MAX(position), -1) + 1 AS BIGINT) FROM pages "+
		"WHERE workspace_id = $1 AND parent_id = $2", job.WorkspaceID, job.CopyID).Scan(&firstPosition); err != nil {
		return err
	}
	pages[job.SourceID] = job.CopyID
	_, err = CopyPages(ctx, tx, job.WorkspaceID, originals, pages, space, job.ActorID, job.RequestID,
		timestamp.Now(), &CopyInto{CopyID: job.CopyID, FirstPosition: firstPosition,
			Rows: databases.RowsInto{DatabaseID: job.SourceID, Properties: job.Properties}, Linked: linked})
	return err
}

// existing is which of ids are pages (live or in the trash).
func existing(ctx context.Context, tx *sql.Tx, ids []id.ID) (map[id.ID]bool, error) {
	query := db.NewSqlBuilder("SELECT id FROM pages WHERE id IN (")
	list := query.Separated(", ")
	for _, pageID := range ids {
		list.PushBind(pageID)
	}
	query.Push(")")
	found := map[id.ID]bool{}
	rows, err := tx.QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pageID id.ID
		if err := rows.Scan(&pageID); err != nil {
			return nil, err
		}
		found[pageID] = true
	}
	return found, rows.Err()
}

// linkedRows is the copies of the source's rows outside the batch that the batch's pages link to: they get their
// copy (with the same id) in their own batch.
func linkedRows(ctx context.Context, tx *sql.Tx, job copyRows, originals []Record,
	pages map[id.ID]id.ID) (map[id.ID]id.ID, error) {
	found := map[string]bool{}
	for _, page := range originals {
		pageRefs(page.Content, "", found)
		if page.CoverURL != nil {
			pageRefs(*page.CoverURL, "", found)
		}
	}
	var wanted []id.ID
	for text := range found {
		pageID, err := id.Parse(text)
		if err != nil || pageID == job.SourceID {
			continue
		}
		if _, ok := pages[pageID]; !ok {
			wanted = append(wanted, pageID)
		}
	}
	linked := map[id.ID]id.ID{}
	for chunk := range slices.Chunk(wanted, 500) {
		query := db.NewSqlBuilder("SELECT id FROM pages WHERE workspace_id = ").PushBind(job.WorkspaceID).
			Push(" AND parent_id = ").PushBind(job.SourceID).
			Push(" AND deleted_at IS NULL AND " + NotTemplate + " AND id IN (")
		list := query.Separated(", ")
		for _, pageID := range chunk {
			list.PushBind(pageID)
		}
		query.Push(")")
		rows, err := tx.QueryContext(ctx, query.SQL(), query.Args()...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var pageID id.ID
			if err := rows.Scan(&pageID); err != nil {
				rows.Close()
				return nil, err
			}
			linked[pageID] = copyRowID(job.CopyID, pageID)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return linked, nil
}
