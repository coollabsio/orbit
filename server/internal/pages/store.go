package pages

import (
	"context"
	"log/slog"
	"sort"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/collab"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Store is PageRepository.
type Store struct{ db *db.Database }

func NewStore(database *db.Database) *Store { return &Store{db: database} }

// Pages is every live page the caller can see, without database rows and their sub-pages, grouped by space
// (teamspaces by position, then the caller's private space) and ordered parent_id, position, id within a space.
func (s *Store) Pages(ctx context.Context, workspaceID, actorID id.ID) (List, error) {
	if _, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return List{}, err
	}
	// A database can hold 50,000 rows; the tree would be slow and full.
	return querySummaries(ctx, s.db.Pool(), "WITH RECURSIVE in_database(id) AS ( "+
		"SELECT row_page.id FROM pages AS row_page JOIN pages AS db ON db.id = row_page.parent_id "+
		"WHERE db.workspace_id = $1 AND db.kind = 'database' "+
		"UNION ALL "+
		"SELECT child.id FROM pages AS child JOIN in_database ON child.parent_id = in_database.id "+
		") "+
		"SELECT "+summaryColumns+" FROM pages "+
		"LEFT JOIN teamspaces ON teamspaces.id = pages.teamspace_id "+
		"WHERE pages.workspace_id = $1 AND pages.deleted_at IS NULL AND "+Visible(2)+" "+
		"AND pages.id NOT IN (SELECT id FROM in_database) "+
		"ORDER BY pages.teamspace_id IS NULL, teamspaces.position, teamspaces.id, "+
		"pages.parent_id NULLS FIRST, pages.position, pages.id", workspaceID, actorID)
}

// Descendants is the live sub-pages of a live page the caller can see, at any depth, parents first. As in the
// tree, a database counts but its rows and their sub-pages do not, so a database has none.
func (s *Store) Descendants(ctx context.Context, workspaceID, pageID, actorID id.ID) (List, error) {
	if err := s.getVisible(ctx, workspaceID, pageID, actorID); err != nil {
		return List{}, err
	}
	return querySummaries(ctx, s.db.Pool(), "WITH RECURSIVE subtree(id, kind, depth) AS ( "+
		"SELECT child.id, child.kind, 1 FROM pages AS child "+
		"JOIN pages AS root ON root.id = child.parent_id "+
		"WHERE root.id = $1 AND root.kind <> 'database' AND child.deleted_at IS NULL "+
		"UNION ALL "+
		"SELECT pages.id, pages.kind, subtree.depth + 1 FROM pages "+
		"JOIN subtree ON pages.parent_id = subtree.id "+
		"WHERE pages.deleted_at IS NULL AND subtree.kind <> 'database' "+
		") "+
		"SELECT "+summaryColumns+" FROM pages JOIN subtree ON subtree.id = pages.id "+
		"WHERE pages.workspace_id = $2 AND "+Visible(3)+" "+
		"ORDER BY subtree.depth, pages.parent_id, pages.position, pages.id", pageID, workspaceID, actorID)
}

func querySummaries(ctx context.Context, q db.Querier, query string, args ...any) (List, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return List{}, err
	}
	defer rows.Close()
	items := []Summary{}
	for rows.Next() {
		summary, err := scanSummary(rows)
		if err != nil {
			return List{}, err
		}
		items = append(items, summary)
	}
	return List{Items: items}, rows.Err()
}

// Get is a live page the caller can see.
func (s *Store) Get(ctx context.Context, workspaceID, pageID, actorID id.ID) (Record, error) {
	if _, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return Record{}, err
	}
	// Edits of an open document reach content_json within seconds; reads see them now.
	if hub := collab.Existing(s.db); hub != nil {
		hub.FlushPage(ctx, pageID)
	}
	record, err := scanRecord(s.db.Pool().QueryRowContext(ctx, "SELECT "+pageColumns+" FROM pages WHERE id = $1 "+
		"AND workspace_id = $2 AND deleted_at IS NULL AND "+Visible(3), pageID, workspaceID, actorID))
	return record, noRows(err, ErrNotFound)
}

// Create creates a page.
func (s *Store) Create(ctx context.Context, workspaceID, actorID id.ID, input CreatePage, requestID string,
	now timestamp.Millis) (Record, error) {
	return s.insert(ctx, id.New(), workspaceID, actorID, input, nil, requestID, now)
}

// CreateWithID is Create with a caller-chosen id, so a resumable job (the Notion import) can record the id before
// the page exists and find the page again after a restart.
func (s *Store) CreateWithID(ctx context.Context, pageID, workspaceID, actorID id.ID, input CreatePage,
	requestID string, now timestamp.Millis) (Record, error) {
	return s.insert(ctx, pageID, workspaceID, actorID, input, nil, requestID, now)
}

// CreateWithContent is Create with its first content, in the same transaction (one audit event). Mentioned
// members are notified as for an edit.
func (s *Store) CreateWithContent(ctx context.Context, workspaceID, actorID id.ID, input CreatePage, content []any,
	requestID string, now timestamp.Millis) (Record, error) {
	return s.insert(ctx, id.New(), workspaceID, actorID, input, content, requestID, now)
}

func (s *Store) insert(ctx context.Context, pageID, workspaceID, actorID id.ID, input CreatePage, content []any,
	requestID string, now timestamp.Millis) (Record, error) {
	content = SanitizeBlocks(content, workspaceID, pageID)
	if input.Kind == "" {
		input.Kind = KindPage
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return Record{}, err
	}
	if err := hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitPages, 1); err != nil {
		return Record{}, err
	}
	space, err := resolveSpace(ctx, tx, workspaceID, actorID, input.ParentID, input.Space, nil)
	if err != nil {
		return Record{}, err
	}
	// A page created under a database is a row with no values.
	var rowOf *id.ID
	if input.ParentID != nil {
		database, err := IsDatabase(ctx, tx, *input.ParentID)
		if err != nil {
			return Record{}, err
		}
		if database {
			rowOf = input.ParentID
		}
	}
	if rowOf != nil {
		if input.Kind == KindDatabase {
			return Record{}, ErrDatabaseInDatabase
		}
		if err := databases.EnsureRowCapacity(ctx, tx, *rowOf, 1); err != nil {
			return Record{}, err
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
		int64(index), actorID, actorID, now, now, marshalBlocks(content), ContentText(content),
		string(input.Kind), databases.TextKey(input.Title)); err != nil {
		return Record{}, err
	}
	if input.Kind == KindDatabase {
		if err := databases.InsertSchema(ctx, tx, workspaceID, pageID, space.teamspaceColumn(), actorID, now); err != nil {
			return Record{}, err
		}
	}
	if _, err := databases.CarryRowValues(ctx, tx, workspaceID, pageID, nil, rowOf, actorID, requestID, now); err != nil {
		return Record{}, err
	}
	if err := Renumber(ctx, tx, siblings, pageID); err != nil {
		return Record{}, err
	}
	position, err := positionOf(ctx, tx, pageID)
	if err != nil {
		return Record{}, err
	}
	if _, err := NotifyNewMentions(ctx, tx, pageID, nil, content, &actorID, requestID, now); err != nil {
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
	return Record{ID: pageID, WorkspaceID: workspaceID, ParentID: input.ParentID, TeamspaceID: space.TeamspaceID(),
		Private: space.Private, Kind: input.Kind, DatabaseID: rowOf, Title: input.Title, Icon: input.Icon,
		Content: content, Position: position, CreatorID: actorID, UpdatedBy: actorID, CreatedAt: now,
		UpdatedAt: now, CollabEpoch: epoch, UpdatedByUser: updatedByUser}, nil
}

// ResolveDestination is the space a new page under parentID (or at the root of space) would land in, with the
// same checks as Create.
func (s *Store) ResolveDestination(ctx context.Context, workspaceID, actorID id.ID, parentID *id.ID,
	space SpaceRequest) (Space, error) {
	tx, err := s.db.Pool().BeginTx(ctx, nil)
	if err != nil {
		return Space{}, err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return Space{}, err
	}
	return resolveSpace(ctx, tx, workspaceID, actorID, parentID, space, nil)
}

// OrderChildren moves the live, visible children `ordered` of parentID to the front of its child list in that
// order (other children keep their relative order after them), without bumping versions.
func (s *Store) OrderChildren(ctx context.Context, workspaceID, actorID, parentID id.ID, ordered []id.ID) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return err
	}
	space, err := livePageSpace(ctx, tx, workspaceID, parentID, actorID)
	if err != nil {
		return err
	}
	if space == nil {
		return ErrNotFound
	}
	siblings, err := siblingIDs(ctx, tx, workspaceID, *space, &parentID, parentID)
	if err != nil {
		return err
	}
	var next []id.ID
	for _, pageID := range ordered {
		if indexOf(siblings, pageID) >= 0 && indexOf(next, pageID) < 0 {
			next = append(next, pageID)
		}
	}
	for _, pageID := range siblings {
		if indexOf(next, pageID) < 0 {
			next = append(next, pageID)
		}
	}
	if err := Renumber(ctx, tx, next, id.ID{}); err != nil {
		return err
	}
	return tx.Commit()
}

// Update writes changes at expectedVersion.
func (s *Store) Update(ctx context.Context, workspaceID, pageID, actorID id.ID, expectedVersion uint64,
	changes Changes, requestID string, now timestamp.Millis) (Record, error) {
	return s.write(ctx, workspaceID, pageID, actorID, expected{value: expectedVersion}, changes, nil, requestID, now)
}

// UpdateAtRevision is Update that checks the page's Revision instead of its version, so it also conflicts with
// co-edits made after the caller's read (the token API's doc writes).
func (s *Store) UpdateAtRevision(ctx context.Context, workspaceID, pageID, actorID id.ID, expectedRevision uint64,
	changes Changes, requestID string, now timestamp.Millis) (Record, error) {
	return s.write(ctx, workspaceID, pageID, actorID, expected{value: expectedRevision, revision: true}, changes, nil,
		requestID, now)
}

// MarkdownContent is new content of a page as Markdown (the token API's doc writes), merged onto the page's
// current document.
type MarkdownContent struct {
	Markdown string
	// The workspace's members, for new @Name mentions.
	Members []doc.Member
	// How the client's read of the page wrote links (sub-page titles); it must be the same, so unchanged blocks
	// are recognized.
	Links doc.ExportLinkResolver
}

// UpdateMarkdownAtRevision is UpdateAtRevision with the content as Markdown, merged onto the page's current
// document after the revision check. A write that changes nothing leaves the content and the live document alone.
func (s *Store) UpdateMarkdownAtRevision(ctx context.Context, workspaceID, pageID, actorID id.ID,
	expectedRevision uint64, changes Changes, markdown MarkdownContent, requestID string,
	now timestamp.Millis) (Record, error) {
	changes.Content, changes.HasContent = nil, false
	return s.write(ctx, workspaceID, pageID, actorID, expected{value: expectedRevision, revision: true}, changes,
		&markdown, requestID, now)
}

func (s *Store) write(ctx context.Context, workspaceID, pageID, actorID id.ID, expect expected, changes Changes,
	markdown *MarkdownContent, requestID string, now timestamp.Millis) (Record, error) {
	if changes.HasContent {
		changes.Content = SanitizeBlocks(changes.Content, workspaceID, pageID)
	}
	// A content write replaces the live collaborative document too: take its room first (never while a
	// transaction is open), after a cheap visibility check.
	var write *collab.Write
	if changes.HasContent || markdown != nil {
		if err := s.getVisible(ctx, workspaceID, pageID, actorID); err != nil {
			return Record{}, err
		}
		var err error
		if write, err = collab.Of(s.db).Write(ctx, collab.PageKey(pageID)); err != nil {
			return Record{}, err
		}
		defer write.Close()
	}
	// Markdown is merged (and a live document changed in memory) before the write transaction: it can take a
	// while, and the transaction holds every writer. The room keeps this server's editors out meanwhile; the
	// transaction then checks the revision again, and that no other server changed the document.
	reconciled := false
	if markdown != nil {
		content, live, err := s.mergeMarkdown(ctx, workspaceID, pageID, actorID, expect, markdown, write)
		if err != nil {
			return Record{}, err
		}
		reconciled = live
		changes.Content, changes.HasContent = content, true
	}
	// Workspace scope: every row is of this page, and PageInTx finds the page only in workspaceID, so the collab
	// log is written under the lock of its room's workspace.
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return Record{}, err
	}
	current, err := PageInTx(ctx, tx, workspaceID, pageID, actorID, false)
	if err != nil {
		return Record{}, err
	}
	edit := changes.Title != nil || changes.Icon.Set || changes.CoverURL.Set || changes.CoverPosition.Set ||
		changes.HasContent || markdown != nil
	if edit && current.LockedAt != nil {
		return Record{}, ErrLocked
	}
	if current.Kind == KindDatabase && (changes.HasContent || markdown != nil) {
		return Record{}, invalid("content")
	}
	if err := expect.check(&current); err != nil {
		return Record{}, err
	}
	if reconciled && write != nil {
		stored, err := write.Store(ctx, tx, actorID, now)
		if err != nil {
			return Record{}, err
		}
		if !stored {
			return Record{}, expect.conflict(&current)
		}
	}
	if changes.CoverURL.Set && changes.CoverURL.Value != nil && len(*changes.CoverURL.Value) > 0 &&
		(*changes.CoverURL.Value)[0] == '/' {
		// An uploaded cover must be a file of this very page.
		valid := false
		if workspace, page, file, ok := pagefiles.ParseURL(*changes.CoverURL.Value); ok && workspace == workspaceID &&
			page == pageID {
			if valid, err = pagefiles.HasFile(ctx, tx, workspaceID, pageID, file); err != nil {
				return Record{}, err
			}
		}
		if !valid {
			return Record{}, invalid("cover_url")
		}
	}
	title := current.Title
	if changes.Title != nil {
		title = *changes.Title
	}
	icon := pick(changes.Icon, current.Icon)
	coverURL := pick(changes.CoverURL, current.CoverURL)
	coverPosition := pick(changes.CoverPosition, current.CoverPosition)
	fullWidth := current.FullWidth
	if changes.FullWidth != nil {
		fullWidth = *changes.FullWidth
	}
	contentChanged := changes.HasContent && !doc.Equal(changes.Content, current.Content)
	// A token API write that changes nothing keeps the version, so other clients that hold it can still write; it
	// is not audited either.
	if expect.revision && !contentChanged && title == current.Title && equalPtr(icon, current.Icon) &&
		equalPtr(coverURL, current.CoverURL) && equalPtr(coverPosition, current.CoverPosition) &&
		fullWidth == current.FullWidth {
		if err := tx.Commit(); err != nil {
			return Record{}, err
		}
		if write != nil {
			write.Commit()
		}
		return current, nil
	}
	if changes.Origin == OriginEdit && (contentChanged || title != current.Title) {
		if err := snapshotBeforeEdit(ctx, tx, &current, now); err != nil {
			return Record{}, err
		}
	}
	var contentJSON, text *string
	if contentChanged {
		encoded, plain := marshalBlocks(changes.Content), ContentText(changes.Content)
		contentJSON, text = &encoded, &plain
	}
	// A layout-only change (full width) is not an edit: the last editor and time stay.
	updatedBy, updatedAt := current.UpdatedBy, current.UpdatedAt
	if edit {
		updatedBy, updatedAt = actorID, now
	}
	if _, err := tx.ExecContext(ctx, "UPDATE pages SET title = $1, icon = $2, cover_url = $3, cover_position = $4, "+
		"content_json = COALESCE($5, content_json), content_text = COALESCE($6, content_text), "+
		"full_width = $7, updated_by = $8, updated_at = $9, version = version + 1, title_key = $13 "+
		"WHERE id = $10 AND workspace_id = $11 AND deleted_at IS NULL AND version = $12",
		title, icon, coverURL, coverPosition, contentJSON, text, boolInt(fullWidth), updatedBy, updatedAt, pageID,
		workspaceID, int64(current.Version), databases.TextKey(title)); err != nil {
		return Record{}, err
	}
	// A row's title feeds its own formulas: they are stored now, so a view of a large database keeps them current.
	if title != current.Title {
		if err := databases.StoreRowValues(ctx, tx, pageID, now); err != nil {
			return Record{}, err
		}
	}
	if write != nil && contentChanged && !reconciled {
		if err := write.Replace(ctx, tx, changes.Content, actorID, now); err != nil {
			return Record{}, err
		}
	}
	if changes.Origin == OriginEdit && contentChanged {
		if _, err := NotifyNewMentions(ctx, tx, pageID, current.Content, changes.Content, &actorID, requestID,
			now); err != nil {
			return Record{}, err
		}
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "page.updated", "page", pageID, requestID,
		now); err != nil {
		return Record{}, err
	}
	updatedByUser := current.UpdatedByUser
	if edit {
		if updatedByUser, err = userInTx(ctx, tx, actorID); err != nil {
			return Record{}, err
		}
	}
	updated := current
	updated.Title, updated.Icon, updated.CoverURL, updated.CoverPosition = title, icon, coverURL, coverPosition
	if changes.HasContent {
		updated.Content = changes.Content
	}
	updated.Version = current.Version + 1
	updated.FullWidth = fullWidth
	updated.UpdatedBy, updated.UpdatedByUser, updated.UpdatedAt = updatedBy, updatedByUser, updatedAt
	if changes.Origin == OriginImport {
		if _, err := storeVersion(ctx, tx, &updated, VersionImport, actorID, now); err != nil {
			return Record{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Record{}, err
	}
	if write != nil {
		write.Commit()
	}
	return updated, nil
}

// mergeMarkdown checks the page as the Markdown write's caller saw it and merges the Markdown onto the live
// document (or the stored content). live reports that the merged content is already in the room's document.
func (s *Store) mergeMarkdown(ctx context.Context, workspaceID, pageID, actorID id.ID, expect expected,
	markdown *MarkdownContent, write *collab.Write) (content []any, live bool, err error) {
	read, err := s.db.Transaction(ctx)
	if err != nil {
		return nil, false, err
	}
	defer read.Rollback()
	if _, err := access.Require(ctx, read, workspaceID, actorID); err != nil {
		return nil, false, err
	}
	current, err := PageInTx(ctx, read, workspaceID, pageID, actorID, false)
	if err != nil {
		return nil, false, err
	}
	_ = read.Rollback()
	if current.LockedAt != nil {
		return nil, false, ErrLocked
	}
	if err := expect.check(&current); err != nil {
		return nil, false, err
	}
	base := current.Content
	blocks, ok, err := write.CurrentBlocks(ctx)
	if err != nil {
		return nil, false, err
	}
	if ok {
		base = SanitizeBlocks(blocks, workspaceID, pageID)
	}
	if doc.BlockCount(base) > doc.MaxBlocks {
		return nil, false, ErrTooLarge
	}
	merged := SanitizeBlocks(doc.Merge(base, markdown.Markdown, markdown.Members, markdown.Links), workspaceID, pageID)
	if doc.BlockCount(merged) > doc.MaxBlocks {
		return nil, false, ErrTooLarge
	}
	if err := write.Prepare(merged); err != nil {
		return nil, false, err
	}
	if blocks, ok := write.Blocks(); ok {
		return SanitizeBlocks(blocks, workspaceID, pageID), true, nil
	}
	return merged, false, nil
}

func pick(change Optional[string], current *string) *string {
	if change.Set {
		return change.Value
	}
	return current
}

func boolInt(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

// getVisible fails with ErrNotFound unless the page is live and visible to a member.
func (s *Store) getVisible(ctx context.Context, workspaceID, pageID, actorID id.ID) error {
	if _, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return err
	}
	var one int64
	err := s.db.Pool().QueryRowContext(ctx, "SELECT 1 FROM pages WHERE id = $1 AND workspace_id = $2 "+
		"AND deleted_at IS NULL AND "+Visible(3), pageID, workspaceID, actorID).Scan(&one)
	return noRows(err, ErrNotFound)
}

// Move moves a page under parentID (root when nil) at index position among its new siblings. With a parent the
// page joins the parent's space; at the root it goes to the requested space, or stays in its own. The whole
// subtree follows a space change. A page that enters a database becomes its last row. dryRun does all of it,
// then rolls back.
func (s *Store) Move(ctx context.Context, workspaceID, pageID, actorID id.ID, expectedVersion uint64,
	parentID *id.ID, space SpaceRequest, position int64, dryRun bool, requestID string,
	now timestamp.Millis) (MovedPage, error) {
	return s.move(ctx, workspaceID, pageID, actorID, expected{value: expectedVersion}, parentID, space, position,
		dryRun, requestID, now)
}

// MoveAtRevision is Move that checks the page's Revision instead of its version (the token API's doc moves).
func (s *Store) MoveAtRevision(ctx context.Context, workspaceID, pageID, actorID id.ID, expectedRevision uint64,
	parentID *id.ID, space SpaceRequest, position int64, dryRun bool, requestID string,
	now timestamp.Millis) (MovedPage, error) {
	return s.move(ctx, workspaceID, pageID, actorID, expected{value: expectedRevision, revision: true}, parentID,
		space, position, dryRun, requestID, now)
}

func (s *Store) move(ctx context.Context, workspaceID, pageID, actorID id.ID, expect expected, parentID *id.ID,
	request SpaceRequest, position int64, dryRun bool, requestID string, now timestamp.Millis) (MovedPage, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return MovedPage{}, err
	}
	defer tx.Rollback()
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return MovedPage{}, err
	}
	current, err := PageInTx(ctx, tx, workspaceID, pageID, actorID, false)
	if err != nil {
		return MovedPage{}, err
	}
	if err := expect.check(&current); err != nil {
		return MovedPage{}, err
	}
	// A row template stays a hidden page of its database.
	if parentID != nil && *parentID == pageID {
		return MovedPage{}, invalid("parent_id")
	}
	if template, err := isTemplate(ctx, tx, pageID); err != nil {
		return MovedPage{}, err
	} else if template {
		return MovedPage{}, invalid("parent_id")
	}
	var databaseID *id.ID
	if parentID != nil {
		database, err := IsDatabase(ctx, tx, *parentID)
		if err != nil {
			return MovedPage{}, err
		}
		if database {
			databaseID = parentID
		}
	}
	joinsDatabase := databaseID != nil && !equalPtr(databaseID, current.DatabaseID)
	if databaseID != nil {
		if current.Kind == KindDatabase {
			return MovedPage{}, ErrDatabaseInDatabase
		}
		if joinsDatabase {
			if err := databases.EnsureRowCapacity(ctx, tx, *databaseID, 1); err != nil {
				return MovedPage{}, err
			}
		}
	}
	currentSpace := current.space(actorID)
	space, err := resolveSpace(ctx, tx, workspaceID, actorID, parentID, request, &currentSpace)
	if err != nil {
		return MovedPage{}, err
	}
	toPrivate := !currentSpace.Private && space.Private
	if toPrivate {
		createdAll, err := createdWholeSubtree(ctx, tx, pageID, actorID)
		if err != nil {
			return MovedPage{}, err
		}
		if !actor.CanMovePagesToPrivate(createdAll) {
			return MovedPage{}, ErrMoveToPrivateForbidden
		}
	}
	if parentID != nil {
		cycle, err := isAncestor(ctx, tx, pageID, *parentID)
		if err != nil {
			return MovedPage{}, err
		}
		if cycle {
			return MovedPage{}, invalid("parent_id")
		}
	}
	oldSiblings, err := siblingIDs(ctx, tx, workspaceID, currentSpace, current.ParentID, pageID)
	if err != nil {
		return MovedPage{}, err
	}
	if err := Renumber(ctx, tx, oldSiblings, id.ID{}); err != nil {
		return MovedPage{}, err
	}
	siblings, err := siblingIDs(ctx, tx, workspaceID, space, parentID, pageID)
	if err != nil {
		return MovedPage{}, err
	}
	// A new row goes last in the database's manual order.
	var at *int64
	if !joinsDatabase {
		at = &position
	}
	index := insertIndex(at, len(siblings))
	siblings = insertAt(siblings, index, pageID)
	if _, err := tx.ExecContext(ctx, "UPDATE pages SET parent_id = $1, teamspace_id = $2, owner_id = $3, position = $4, "+
		"updated_by = $5, updated_at = $6, version = version + 1 "+
		"WHERE id = $7 AND workspace_id = $8 AND deleted_at IS NULL AND version = $9",
		parentID, space.teamspaceColumn(), space.ownerColumn(), int64(index), actorID, now, pageID, workspaceID,
		int64(current.Version)); err != nil {
		return MovedPage{}, err
	}
	if space != currentSpace {
		if err := moveDescendants(ctx, tx, pageID, space); err != nil {
			return MovedPage{}, err
		}
	}
	if err := Renumber(ctx, tx, siblings, pageID); err != nil {
		return MovedPage{}, err
	}
	stored, err := positionOf(ctx, tx, pageID)
	if err != nil {
		return MovedPage{}, err
	}
	dropped, err := databases.CarryRowValues(ctx, tx, workspaceID, pageID, current.DatabaseID, databaseID, actorID,
		requestID, now)
	if err != nil {
		return MovedPage{}, err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "page.moved", "page", pageID, requestID,
		now); err != nil {
		return MovedPage{}, err
	}
	if toPrivate && current.TeamspaceID != nil {
		if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "page.moved_to_private",
			Outcome: audit.Success, ResourceType: "page", ResourceID: &pageID, RequestID: requestID,
			Metadata: map[string]any{"from_teamspace_id": current.TeamspaceID.String()}, Now: now}); err != nil {
			return MovedPage{}, err
		}
	}
	updatedByUser, err := userInTx(ctx, tx, actorID)
	if err != nil {
		return MovedPage{}, err
	}
	// A dry run keeps the current version, so the caller can send it again for the real move.
	page := current
	page.ParentID = parentID
	page.TeamspaceID = space.TeamspaceID()
	page.Private = space.Private
	page.DatabaseID = databaseID
	page.Position = stored
	if !dryRun {
		page.Version++
		page.UpdatedBy, page.UpdatedByUser, page.UpdatedAt = actorID, updatedByUser, now
	}
	if dryRun {
		// Nothing is kept, so nothing is audited and no realtime event goes out.
		if err := tx.Rollback(); err != nil {
			return MovedPage{}, err
		}
	} else {
		if err := tx.Commit(); err != nil {
			return MovedPage{}, err
		}
		// A page (and its subtree) moved into someone's private space closes other editors.
		collab.RevalidateDatabase(s.db, &workspaceID)
	}
	return MovedPage{Record: page, DroppedValues: dropped}, nil
}

// Delete trashes the page and its live subtree as one batch (trashed_with = this page).
func (s *Store) Delete(ctx context.Context, workspaceID, pageID, actorID id.ID, expectedVersion uint64,
	requestID string, now timestamp.Millis) error {
	return s.delete(ctx, workspaceID, pageID, actorID, expected{value: expectedVersion}, requestID, now)
}

// DeleteAtRevision is Delete that checks the page's Revision instead of its version (the token API's doc deletes).
func (s *Store) DeleteAtRevision(ctx context.Context, workspaceID, pageID, actorID id.ID, expectedRevision uint64,
	requestID string, now timestamp.Millis) error {
	return s.delete(ctx, workspaceID, pageID, actorID, expected{value: expectedRevision, revision: true}, requestID,
		now)
}

func (s *Store) delete(ctx context.Context, workspaceID, pageID, actorID id.ID, expect expected, requestID string,
	now timestamp.Millis) error {
	if err := s.trash(ctx, workspaceID, pageID, actorID, expect, requestID, now); err != nil {
		return err
	}
	collab.RevalidateDatabase(s.db, &workspaceID)
	// The trash already committed: a failed cleanup only leaves "Missing page" cards behind.
	if err := s.unlinkTrashed(ctx, workspaceID, pageID, actorID, requestID, now); err != nil {
		slog.Warn("removing links to a trashed page", "error", err)
	}
	return nil
}

func (s *Store) trash(ctx context.Context, workspaceID, pageID, actorID id.ID, expect expected, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return err
	}
	current, err := PageInTx(ctx, tx, workspaceID, pageID, actorID, false)
	if err != nil {
		return err
	}
	if err := expect.check(&current); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "WITH RECURSIVE subtree(id) AS ( "+
		"SELECT $1 "+
		"UNION ALL "+
		"SELECT pages.id FROM pages JOIN subtree ON pages.parent_id = subtree.id "+
		"WHERE pages.deleted_at IS NULL "+
		") "+
		"UPDATE pages SET deleted_at = $2, trashed_with = $3, updated_by = $4, updated_at = $5, version = version + 1 "+
		"WHERE workspace_id = $6 AND deleted_at IS NULL AND id IN (SELECT id FROM subtree)",
		pageID, now, pageID, actorID, now, workspaceID); err != nil {
		return err
	}
	siblings, err := siblingIDs(ctx, tx, workspaceID, current.space(actorID), current.ParentID, pageID)
	if err != nil {
		return err
	}
	if err := Renumber(ctx, tx, siblings, id.ID{}); err != nil {
		return err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "page.deleted", "page", pageID, requestID,
		now); err != nil {
		return err
	}
	return tx.Commit()
}

// unlinkTrashed removes the `page` blocks that link to the batch trashed with pageID from every live page of the
// workspace, in storage and in open editors.
func (s *Store) unlinkTrashed(ctx context.Context, workspaceID, pageID, actorID id.ID, requestID string,
	now timestamp.Millis) error {
	trashed, err := queryStrings(ctx, s.db.Pool(), "SELECT id FROM pages WHERE workspace_id = $1 AND trashed_with = $2 "+
		"AND deleted_at = $3", workspaceID, pageID, now)
	if err != nil {
		return err
	}
	hub := collab.Of(s.db)
	// Pending edits are projected first, so content_json shows links added seconds ago.
	hub.FlushWorkspace(ctx, workspaceID)
	contains := "instr(content_json, $2) > 0"
	if s.db.Backend() == db.Postgres {
		contains = "strpos(content_json, $2) > 0"
	}
	linking := map[string]bool{}
	for _, trashedID := range trashed {
		rows, err := queryStrings(ctx, s.db.Pool(), "SELECT id FROM pages WHERE workspace_id = $1 AND deleted_at IS NULL "+
			"AND "+contains, workspaceID, `"pageId":"`+trashedID+`"`)
		if err != nil {
			return err
		}
		for _, row := range rows {
			linking[row] = true
		}
	}
	for _, linkingText := range sortedKeys(linking) {
		linkingID, err := id.Parse(linkingText)
		if err != nil {
			continue
		}
		if err := s.unlinkFrom(ctx, hub, linkingID, trashed, actorID, requestID, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) unlinkFrom(ctx context.Context, hub *collab.Hub, pageID id.ID, trashed []string, actorID id.ID,
	requestID string, now timestamp.Millis) error {
	// The room is taken before the transaction (see collab.Hub).
	write, err := hub.Write(ctx, collab.PageKey(pageID))
	if err != nil {
		return err
	}
	defer write.Close()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := pageByIDInTx(ctx, tx, pageID)
	if err != nil || current == nil {
		return err
	}
	content := withoutPageBlocks(current.Content, trashed)
	if doc.Equal(content, current.Content) {
		return nil
	}
	if _, err := ProjectCollabContent(ctx, tx, pageID, content, nil, false, requestID, now); err != nil {
		return err
	}
	if err := write.Replace(ctx, tx, content, actorID, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	write.Commit()
	return nil
}

// Restore restores the page and the descendants trashed in the same batch, and returns the page with the ids of
// those descendants. A page whose parent is no longer live goes to the root of its own space.
func (s *Store) Restore(ctx context.Context, workspaceID, pageID, actorID id.ID, expectedVersion uint64,
	requestID string, now timestamp.Millis) (Record, []id.ID, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Record{}, nil, err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return Record{}, nil, err
	}
	current, err := PageInTx(ctx, tx, workspaceID, pageID, actorID, true)
	if err != nil {
		return Record{}, nil, err
	}
	if current.DeletedAt == nil || current.DeletedAt.Int64() <= now.Int64()-trashRetentionMillis {
		return Record{}, nil, ErrNotFound
	}
	if err := checkVersion(expectedVersion, current.Version, &current); err != nil {
		return Record{}, nil, err
	}
	var batch string
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(trashed_with, id) FROM pages WHERE id = $1", pageID).
		Scan(&batch); err != nil {
		return Record{}, nil, err
	}
	restored, err := queryIDs(ctx, tx, "WITH RECURSIVE subtree(id) AS ( "+
		"SELECT $1 "+
		"UNION ALL "+
		"SELECT pages.id FROM pages JOIN subtree ON pages.parent_id = subtree.id "+
		"WHERE pages.deleted_at IS NOT NULL AND pages.trashed_with = $2 "+
		") "+
		"SELECT id FROM pages "+
		"WHERE workspace_id = $3 AND deleted_at IS NOT NULL AND id IN (SELECT id FROM subtree) "+
		"ORDER BY id", pageID, batch, workspaceID)
	if err != nil {
		return Record{}, nil, err
	}
	if err := hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitPages, int64(len(restored))); err != nil {
		return Record{}, nil, err
	}
	descendants := make([]id.ID, 0, len(restored))
	for _, restoredID := range restored {
		if restoredID != pageID {
			descendants = append(descendants, restoredID)
		}
	}
	space := current.space(actorID)
	var parentID *id.ID
	if current.ParentID != nil {
		parentSpace, err := livePageSpace(ctx, tx, workspaceID, *current.ParentID, actorID)
		if err != nil {
			return Record{}, nil, err
		}
		if parentSpace != nil && *parentSpace == space {
			parentID = current.ParentID
		} else if database, err := IsDatabase(ctx, tx, *current.ParentID); err != nil {
			return Record{}, nil, err
		} else if database {
			return Record{}, nil, ErrDatabaseTrashed
		}
	}
	if current.DatabaseID != nil && parentID != nil {
		if err := databases.EnsureRowCapacity(ctx, tx, *parentID, 1); err != nil {
			return Record{}, nil, err
		}
	}
	siblings, err := siblingIDs(ctx, tx, workspaceID, space, parentID, pageID)
	if err != nil {
		return Record{}, nil, err
	}
	// A row goes back to its stored position, which keeps its place among the rows (they are not renumbered on
	// trash); a page of a page list goes back to its index.
	position := current.Position
	row := current.DatabaseID != nil && parentID != nil
	if !row {
		index := insertIndex(&position, len(siblings))
		siblings = insertAt(siblings, index, pageID)
		position = int64(index)
	}
	if _, err := tx.ExecContext(ctx, "WITH RECURSIVE subtree(id) AS ( "+
		"SELECT $1 "+
		"UNION ALL "+
		"SELECT pages.id FROM pages JOIN subtree ON pages.parent_id = subtree.id "+
		"WHERE pages.deleted_at IS NOT NULL AND pages.trashed_with = $2 "+
		") "+
		"UPDATE pages SET deleted_at = NULL, trashed_with = NULL, updated_by = $3, updated_at = $4, version = version + 1 "+
		"WHERE workspace_id = $5 AND deleted_at IS NOT NULL AND id IN (SELECT id FROM subtree)",
		pageID, batch, actorID, now, workspaceID); err != nil {
		return Record{}, nil, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE pages SET parent_id = $1, position = $2 WHERE id = $3",
		parentID, position, pageID); err != nil {
		return Record{}, nil, err
	}
	if !row {
		if err := Renumber(ctx, tx, siblings, pageID); err != nil {
			return Record{}, nil, err
		}
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "page.restored", "page", pageID, requestID,
		now); err != nil {
		return Record{}, nil, err
	}
	updatedByUser, err := userInTx(ctx, tx, actorID)
	if err != nil {
		return Record{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return Record{}, nil, err
	}
	page := current
	page.ParentID = parentID
	page.Position = position
	page.Version++
	page.UpdatedBy, page.UpdatedByUser, page.UpdatedAt = actorID, updatedByUser, now
	page.DeletedAt = nil
	return page, descendants, nil
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
