// Package pageexport loads what a
// page export reads (the page and, on request, its live sub-pages the caller can see, the titles of every page
// the caller can see for page links, and the files of the exported pages), and the ZIP download. Open
// collaborative documents are flushed first so content_json is current.
package pageexport

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/collab"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/export"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// Loader is the PageExportRepository.
type Loader struct{ db *db.Database }

func NewLoader(database *db.Database) *Loader { return &Loader{db: database} }

// requireAccess checks access: anything but an unavailable database names no page.
func (l *Loader) requireAccess(ctx context.Context, workspaceID, actorID id.ID) error {
	_, err := access.Require(ctx, l.db.Pool(), workspaceID, actorID)
	if errors.Is(err, access.ErrNotFound) || errors.Is(err, access.ErrForbidden) {
		return export.ErrNotFound
	}
	return err
}

// Load reads the page (and with includeChildren its live, visible subtree) for actorID. More than maxPages pages
// fail with TooManyPagesError before any content is read.
func (l *Loader) Load(ctx context.Context, workspaceID, pageID, actorID id.ID, includeChildren bool,
	maxPages int) (*export.Source, error) {
	if err := l.requireAccess(ctx, workspaceID, actorID); err != nil {
		return nil, err
	}
	pool := l.db.Pool()
	// Trashed pages end the walk (their sub-pages went to the trash with them); sub-pages share their root's
	// space, so the visibility check below is a second line of defense.
	children := int64(0)
	if includeChildren {
		children = 1
	}
	ids, err := queryIDs(ctx, pool, "WITH RECURSIVE subtree(id) AS ( "+
		"SELECT pages.id FROM pages WHERE pages.id = $1 AND pages.workspace_id = $2 "+
		"AND pages.deleted_at IS NULL AND "+pages.Visible(3)+" "+
		"UNION "+
		"SELECT pages.id FROM pages JOIN subtree ON pages.parent_id = subtree.id "+
		"WHERE $4 = 1 AND pages.workspace_id = $5 AND pages.deleted_at IS NULL AND "+pages.Visible(6)+" "+
		"AND "+pages.NotTemplate+" ) SELECT id FROM subtree LIMIT $7",
		pageID, workspaceID, actorID, children, workspaceID, actorID, int64(maxPages)+1)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, export.ErrNotFound
	}
	if len(ids) > maxPages {
		return nil, &export.TooManyPagesError{Limit: maxPages}
	}
	// Edits in open documents reach content_json within seconds; the export sees them now.
	if hub := collab.Existing(l.db); hub != nil {
		for _, pageID := range ids {
			hub.FlushPage(ctx, pageID)
		}
	}
	idList, err := jsonIDs(ids)
	if err != nil {
		return nil, err
	}
	loaded, order, _, err := l.loadPages(ctx, "SELECT id, parent_id, NULL AS teamspace_id, title, icon, cover_url, "+
		"content_json FROM pages WHERE id IN ("+pages.JSONTextArray(l.db.Backend(), 1)+") AND workspace_id = $2 "+
		"AND deleted_at IS NULL AND "+pages.Visible(3)+" ORDER BY position, id", idList, workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	// Depth-first from the root in sibling order; pages trashed since the walk drop out together with their
	// sub-pages.
	tree := map[id.ID][]id.ID{}
	for _, child := range order {
		if child == pageID {
			continue
		}
		if parent := loaded[child].ParentID; parent != nil {
			tree[*parent] = append(tree[*parent], child)
		}
	}
	if _, ok := loaded[pageID]; !ok {
		return nil, export.ErrNotFound
	}
	list := depthFirst([]id.ID{pageID}, tree, loaded, map[id.ID]bool{}, nil)

	titles := map[id.ID]string{}
	rows, err := pool.QueryContext(ctx, "SELECT id, title FROM pages WHERE workspace_id = $1 "+
		"AND deleted_at IS NULL AND "+pages.Visible(2), workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var pageID id.ID
		var title string
		if err := rows.Scan(&pageID, &title); err != nil {
			rows.Close()
			return nil, export.ErrCorrupt
		}
		titles[pageID] = title
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return l.finish(ctx, workspaceID, actorID, list, titles, map[id.ID][]string{})
}

// LoadWorkspace is every live page actorID can see in the workspace, as one forest: teamspace pages in the
// folder <root>/<Teamspace name>/, the actor's private pages in <root>/Private/. With privateOnly, only the
// actor's private pages (load_workspace).
func (l *Loader) LoadWorkspace(ctx context.Context, workspaceID, actorID id.ID, root string,
	privateOnly bool) (*export.Source, error) {
	if err := l.requireAccess(ctx, workspaceID, actorID); err != nil {
		return nil, err
	}
	pool := l.db.Pool()
	visible := pages.Visible(2)
	if privateOnly {
		visible = "(pages.teamspace_id IS NULL AND pages.owner_id = $2)"
	}
	visiblePages := "FROM pages WHERE workspace_id = $1 AND deleted_at IS NULL AND " + visible + " AND " +
		pages.NotTemplate
	if hub := collab.Existing(l.db); hub != nil {
		ids, err := queryIDs(ctx, pool, "SELECT id "+visiblePages, workspaceID, actorID)
		if err != nil {
			return nil, err
		}
		for _, pageID := range ids {
			hub.FlushPage(ctx, pageID)
		}
	}
	loaded, order, spaces, err := l.loadPages(ctx, "SELECT id, parent_id, teamspace_id, title, icon, cover_url, "+
		"content_json "+visiblePages+" ORDER BY position, id", workspaceID, actorID)
	if err != nil {
		return nil, err
	}

	rows, err := pool.QueryContext(ctx, "SELECT id, name FROM teamspaces WHERE workspace_id = $1 "+
		"ORDER BY position, id", workspaceID)
	if err != nil {
		return nil, err
	}
	spaceNames := export.NewNameSet()
	spaceDirs := map[string][]string{}
	var spaceOrder []string
	for rows.Next() {
		var spaceID, name string
		if err := rows.Scan(&spaceID, &name); err != nil {
			rows.Close()
			return nil, err
		}
		folder := spaceNames.Claim(export.SanitizeSegment(name, export.StemMaxChars, "Teamspace"), "")
		spaceDirs[spaceID] = []string{root, folder}
		spaceOrder = append(spaceOrder, spaceID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The private space is the empty key (a teamspace id is never empty).
	spaceDirs[""] = []string{root, spaceNames.Claim("Private", "")}
	spaceOrder = append(spaceOrder, "")

	// Roots (no parent, or a parent the actor cannot see) by space, then depth-first.
	tree := map[id.ID][]id.ID{}
	roots := map[string][]id.ID{}
	for _, pageID := range order {
		parent := loaded[pageID].ParentID
		if parent != nil {
			if _, ok := loaded[*parent]; ok {
				tree[*parent] = append(tree[*parent], pageID)
				continue
			}
		}
		roots[spaces[pageID]] = append(roots[spaces[pageID]], pageID)
	}
	var list []export.Page
	rootDirs := map[id.ID][]string{}
	seen := map[id.ID]bool{}
	for _, space := range spaceOrder {
		for _, rootID := range roots[space] {
			if dir, ok := spaceDirs[space]; ok {
				rootDirs[rootID] = dir
			}
			list = depthFirst([]id.ID{rootID}, tree, loaded, seen, list)
		}
	}
	titles := make(map[id.ID]string, len(list))
	for _, page := range list {
		titles[page.ID] = page.Title
	}
	return l.finish(ctx, workspaceID, actorID, list, titles, rootDirs)
}

// loadPages reads page rows (id, parent_id, teamspace_id, title, icon, cover_url, content_json): by id, in row
// order, and each page's teamspace id ("" for a private page).
func (l *Loader) loadPages(ctx context.Context, query string, args ...any) (map[id.ID]export.Page, []id.ID,
	map[id.ID]string, error) {
	rows, err := l.db.Pool().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	loaded := map[id.ID]export.Page{}
	spaces := map[id.ID]string{}
	var order []id.ID
	for rows.Next() {
		var page export.Page
		var teamspaceID *string
		var content string
		if err := rows.Scan(&page.ID, &page.ParentID, &teamspaceID, &page.Title, &page.Icon, &page.CoverURL,
			&content); err != nil {
			return nil, nil, nil, export.ErrCorrupt
		}
		// Unreadable content exports as an empty page.
		page.Content, _ = doc.ParseBlocks([]byte(content))
		if page.Content == nil {
			page.Content = []any{}
		}
		if teamspaceID != nil {
			spaces[page.ID] = *teamspaceID
		}
		order = append(order, page.ID)
		loaded[page.ID] = page
	}
	return loaded, order, spaces, rows.Err()
}

// depthFirst appends the pages of the trees at stack to list, each once, children in sibling order.
func depthFirst(stack []id.ID, tree map[id.ID][]id.ID, loaded map[id.ID]export.Page, seen map[id.ID]bool,
	list []export.Page) []export.Page {
	for len(stack) > 0 {
		next := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[next] {
			continue
		}
		seen[next] = true
		if page, ok := loaded[next]; ok {
			list = append(list, page)
			delete(loaded, next)
		}
		kids := tree[next]
		for i := len(kids) - 1; i >= 0; i-- {
			stack = append(stack, kids[i])
		}
	}
	return list
}

func (l *Loader) finish(ctx context.Context, workspaceID, actorID id.ID, list []export.Page,
	titles map[id.ID]string, rootDirs map[id.ID][]string) (*export.Source, error) {
	files, err := l.loadFiles(ctx, workspaceID, list)
	if err != nil {
		return nil, err
	}
	members, err := l.loadMembers(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	loadedDatabases, err := l.loadDatabases(ctx, list, titles, databases.UTCScope(workspaceID, actorID))
	if err != nil {
		return nil, err
	}
	return &export.Source{Pages: list, Titles: titles, Files: files, Members: members, RootDirs: rootDirs,
		Databases: loadedDatabases}, nil
}

func (l *Loader) loadFiles(ctx context.Context, workspaceID id.ID, list []export.Page) (map[export.FileKey]export.File,
	error) {
	exported, err := jsonIDs(pageIDs(list))
	if err != nil {
		return nil, err
	}
	rows, err := l.db.Pool().QueryContext(ctx, "SELECT page_files.id, page_files.page_id, page_files.blob_id, "+
		"page_files.file_name, page_files.mime_type, page_files.size_bytes, attachment_blobs.storage_key "+
		"FROM page_files JOIN attachment_blobs ON attachment_blobs.id = page_files.blob_id "+
		"WHERE page_files.workspace_id = $1 AND page_files.page_id IN ("+pages.JSONTextArray(l.db.Backend(), 2)+")",
		workspaceID, exported)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := map[export.FileKey]export.File{}
	for rows.Next() {
		var file export.File
		var size int64
		if err := rows.Scan(&file.ID, &file.PageID, &file.BlobID, &file.FileName, &file.MimeType, &size,
			&file.StorageKey); err != nil {
			return nil, export.ErrCorrupt
		}
		if size > 0 {
			file.SizeBytes = uint64(size)
		}
		files[export.FileKey{PageID: file.PageID, FileID: file.ID}] = file
	}
	return files, rows.Err()
}

// loadDatabases is the exported database pages, and the databases that database blocks of exported pages show
// when the actor sees them (titles), with the linked view blocks they use.
func (l *Loader) loadDatabases(ctx context.Context, list []export.Page, titles map[id.ID]string,
	scope databases.ComputeScope) (map[id.ID]export.Database, error) {
	wanted := map[id.ID]map[id.ID]bool{}
	exported, err := jsonIDs(pageIDs(list))
	if err != nil {
		return nil, err
	}
	databasePages, err := queryIDs(ctx, l.db.Pool(), "SELECT id FROM pages WHERE kind = 'database' AND id IN ("+
		pages.JSONTextArray(l.db.Backend(), 1)+")", exported)
	if err != nil {
		return nil, err
	}
	for _, databaseID := range databasePages {
		wanted[databaseID] = map[id.ID]bool{}
	}
	for _, page := range list {
		for _, block := range databaseBlocks(page.Content) {
			if _, ok := titles[block.database]; !ok {
				continue
			}
			links, ok := wanted[block.database]
			if !ok {
				links = map[id.ID]bool{}
				wanted[block.database] = links
			}
			if block.link != nil {
				links[*block.link] = true
			}
		}
	}
	if len(wanted) == 0 {
		return map[id.ID]export.Database{}, nil
	}
	// An unavailable database is a 500, and anything else is Corrupt (a 500 as well).
	data, err := databases.ExportData(ctx, l.db, wanted, scope)
	if err != nil {
		return nil, err
	}
	out := make(map[id.ID]export.Database, len(data))
	for databaseID, database := range data {
		out[databaseID] = database
	}
	return out, nil
}

func (l *Loader) loadMembers(ctx context.Context, workspaceID id.ID) (map[id.ID]string, error) {
	rows, err := l.db.Pool().QueryContext(ctx, "SELECT users.id, users.display_name FROM memberships "+
		"JOIN users ON users.id = memberships.user_id WHERE memberships.workspace_id = $1", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	members := map[id.ID]string{}
	for rows.Next() {
		var userID id.ID
		var name string
		if err := rows.Scan(&userID, &name); err != nil {
			return nil, export.ErrCorrupt
		}
		members[userID] = name
	}
	return members, rows.Err()
}

type databaseBlock struct {
	database id.ID
	link     *id.ID
}

// databaseBlocks is (databaseId, linkId) of every database block in content, nested ones too.
func databaseBlocks(content []any) []databaseBlock {
	var found []databaseBlock
	stack := append([]any{}, content...)
	for len(stack) > 0 {
		block, _ := stack[len(stack)-1].(map[string]any)
		stack = stack[:len(stack)-1]
		if kind, _ := block["type"].(string); kind == "database" {
			props, _ := block["props"].(map[string]any)
			prop := func(name string) *id.ID {
				text, _ := props[name].(string)
				parsed, err := id.Parse(text)
				if err != nil {
					return nil
				}
				return &parsed
			}
			if databaseID := prop("databaseId"); databaseID != nil {
				found = append(found, databaseBlock{database: *databaseID, link: prop("linkId")})
			}
		}
		if children, ok := block["children"].([]any); ok {
			stack = append(stack, children...)
		}
	}
	return found
}

func pageIDs(list []export.Page) []id.ID {
	ids := make([]id.ID, len(list))
	for i, page := range list {
		ids[i] = page.ID
	}
	return ids
}

func jsonIDs(ids []id.ID) (string, error) {
	texts := make([]string, len(ids))
	for i, value := range ids {
		texts[i] = value.String()
	}
	encoded, err := json.Marshal(texts)
	return string(encoded), err
}

func queryIDs(ctx context.Context, q db.Querier, query string, args ...any) ([]id.ID, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []id.ID
	for rows.Next() {
		var value id.ID
		if err := rows.Scan(&value); err != nil {
			return nil, export.ErrCorrupt
		}
		ids = append(ids, value)
	}
	return ids, rows.Err()
}
