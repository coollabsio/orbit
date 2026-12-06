package databases

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Linked view blocks. A link shows a database in a block of another page, with its own views.

// MaxLinkViews is the most views one linked view block keeps.
const MaxLinkViews = 20

type DatabaseLink struct {
	ID         id.ID `json:"id"`
	DatabaseID id.ID `json:"database_id"`
	// The page whose block shows the link.
	HostPageID id.ID            `json:"host_page_id"`
	CreatedAt  timestamp.Millis `json:"created_at"`
}

// LinkedViews is a new link and its views (DatabaseLinkedViews).
type LinkedViews struct {
	Link  DatabaseLink   `json:"link"`
	Views []DatabaseView `json:"views"`
}

// CreateLink links the database to a block of hostPageID, with one view: a copy of fromView (an own view; by
// default the first one).
func (s *Store) CreateLink(ctx context.Context, workspaceID, databaseID, actorID, hostPageID id.ID, fromView *id.ID,
	requestID string, now timestamp.Millis) (LinkedViews, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return LinkedViews{}, err
	}
	defer tx.Rollback()
	if _, err := open(ctx, tx, workspaceID, databaseID, actorID); err != nil {
		return LinkedViews{}, err
	}
	host, err := pageInTx(ctx, tx, workspaceID, hostPageID, actorID)
	if err == ErrNotFound {
		return LinkedViews{}, fieldError("host_page_id")
	}
	if err != nil {
		return LinkedViews{}, err
	}
	if err := unlocked(host); err != nil {
		return LinkedViews{}, err
	}
	own, err := rawViews(ctx, tx, databaseID, ownViews)
	if err != nil {
		return LinkedViews{}, err
	}
	var source *DatabaseView
	if fromView != nil {
		for i := range own {
			if own[i].ID == *fromView {
				source = &own[i]
			}
		}
		if source == nil {
			return LinkedViews{}, fieldError("from_view_id")
		}
	} else {
		if len(own) == 0 {
			return LinkedViews{}, ErrCorrupt
		}
		source = &own[0]
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return LinkedViews{}, err
	}
	link := DatabaseLink{ID: id.New(), DatabaseID: databaseID, HostPageID: hostPageID, CreatedAt: now}
	if err := insertLink(ctx, tx, workspaceID, link, &actorID); err != nil {
		return LinkedViews{}, err
	}
	view := *source
	view.ID, view.Position = id.New(), 0
	if err := insertView(ctx, tx, workspaceID, databaseID, &link.ID, view, now); err != nil {
		return LinkedViews{}, err
	}
	if err := recordWith(ctx, tx, workspaceID, actorID, "database.link_created", databaseID,
		map[string]any{"link_id": link.ID.String(), "host_page_id": hostPageID.String()}, requestID, now); err != nil {
		return LinkedViews{}, err
	}
	if err := tx.Commit(); err != nil {
		return LinkedViews{}, err
	}
	view.Config.repair(view.Type, properties)
	return LinkedViews{Link: link, Views: []DatabaseView{view}}, nil
}

// LinkHost is the page whose block shows linkID, for a caller that can read the database.
func (s *Store) LinkHost(ctx context.Context, workspaceID, databaseID, linkID, actorID id.ID) (id.ID, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return id.ID{}, err
	}
	defer tx.Rollback()
	if _, err := open(ctx, tx, workspaceID, databaseID, actorID); err != nil {
		return id.ID{}, err
	}
	return requireLink(ctx, tx, databaseID, linkID)
}

// DeleteLink deletes a link and its views (cleanup tools; the editor never calls it).
func (s *Store) DeleteLink(ctx context.Context, workspaceID, databaseID, linkID, actorID id.ID, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := writableViews(ctx, tx, workspaceID, databaseID, actorID, &linkID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM database_links WHERE id = $1", linkID); err != nil {
		return err
	}
	if err := recordWith(ctx, tx, workspaceID, actorID, "database.link_deleted", databaseID,
		map[string]any{"link_id": linkID.String()}, requestID, now); err != nil {
		return err
	}
	return tx.Commit()
}

// requireLink is the host page of linkID, a link of databaseID.
func requireLink(ctx context.Context, tx *sql.Tx, databaseID, linkID id.ID) (id.ID, error) {
	var host string
	err := tx.QueryRowContext(ctx, "SELECT host_page_id FROM database_links WHERE id = $1 AND database_id = $2",
		linkID, databaseID).Scan(&host)
	if isNoRows(err) {
		return id.ID{}, ErrLinkNotFound
	}
	if err != nil {
		return id.ID{}, err
	}
	return parseID(host)
}

func insertLink(ctx context.Context, tx *sql.Tx, workspaceID id.ID, link DatabaseLink, createdBy *id.ID) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO database_links (id, workspace_id, database_id, host_page_id, "+
		"created_by, created_at) VALUES ($1, $2, $3, $4, $5, $6)", link.ID, workspaceID, link.DatabaseID,
		link.HostPageID, createdBy, link.CreatedAt)
	return err
}

// LinkBlock is the database block that shows linkID of databaseID, for the end of a document.
func LinkBlock(databaseID, linkID id.ID) map[string]any {
	return map[string]any{"id": id.New().String(), "type": "database",
		"props":    map[string]any{"databaseId": databaseID.String(), "linkId": linkID.String()},
		"children": []any{}}
}

// WithoutLinkBlocks is blocks without the database blocks that show linkID, nested blocks included.
func WithoutLinkBlocks(blocks []any, linkID id.ID) []any {
	link := linkID.String()
	out := []any{}
	for _, item := range blocks {
		block, ok := item.(map[string]any)
		if !ok {
			out = append(out, item)
			continue
		}
		if props, ok := block["props"].(map[string]any); ok && block["type"] == "database" && props["linkId"] == link {
			continue
		}
		copy := map[string]any{}
		for key, value := range block {
			copy[key] = value
		}
		if children, ok := block["children"].([]any); ok {
			copy["children"] = WithoutLinkBlocks(children, linkID)
		}
		out = append(out, copy)
	}
	return out
}

// BlockLinks is the linkIds of the database blocks in blocks, nested blocks included, first seen first.
func BlockLinks(blocks []any) []id.ID {
	var found []id.ID
	stack := make([]any, 0, len(blocks))
	for i := len(blocks) - 1; i >= 0; i-- {
		stack = append(stack, blocks[i])
	}
	for len(stack) > 0 {
		item := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		block, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if props, ok := block["props"].(map[string]any); ok && block["type"] == "database" {
			if text, ok := props["linkId"].(string); ok {
				if linkID, err := id.Parse(text); err == nil && !containsID(found, linkID) {
					found = append(found, linkID)
				}
			}
		}
		if children, ok := block["children"].([]any); ok {
			for i := len(children) - 1; i >= 0; i-- {
				stack = append(stack, children[i])
			}
		}
	}
	return found
}

func containsID(list []id.ID, value id.ID) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// LinkedDatabases is the database of each link in links that exists in the workspace (link id → database id).
func LinkedDatabases(ctx context.Context, tx *sql.Tx, workspaceID id.ID, links []id.ID) (map[id.ID]id.ID, error) {
	found := map[id.ID]id.ID{}
	for _, linkID := range links {
		var database string
		err := tx.QueryRowContext(ctx, "SELECT database_id FROM database_links WHERE id = $1 AND workspace_id = $2",
			linkID, workspaceID).Scan(&database)
		if isNoRows(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		databaseID, err := parseID(database)
		if err != nil {
			return nil, err
		}
		found[linkID] = databaseID
	}
	return found, nil
}

// LinkCopy is a link to copy with a duplicated page.
type LinkCopy struct {
	LinkID id.ID
	CopyID id.ID
	// The original link's database (a copied database is looked up in pages).
	DatabaseID id.ID
	// The copy of the page whose block shows the link.
	HostPageID id.ID
}

// CopyLinks writes each copy with copies of its link's views. A link to a copied database (pages: original id
// → copy id) shows the copy, its views pointing at the copied properties.
func CopyLinks(ctx context.Context, tx *sql.Tx, workspaceID id.ID, copies []LinkCopy, pages map[id.ID]id.ID,
	propertyIDs map[id.ID]id.ID, actorID id.ID, now timestamp.Millis) error {
	for _, copy := range copies {
		databaseID := copy.DatabaseID
		if mapped, ok := pages[copy.DatabaseID]; ok {
			databaseID = mapped
		}
		link := DatabaseLink{ID: copy.CopyID, DatabaseID: databaseID, HostPageID: copy.HostPageID, CreatedAt: now}
		if err := insertLink(ctx, tx, workspaceID, link, &actorID); err != nil {
			return err
		}
		views, err := rawViews(ctx, tx, copy.DatabaseID, linkViews(copy.LinkID))
		if err != nil {
			return err
		}
		for _, view := range views {
			view.Config.remap(propertyIDs)
			view.ID = id.New()
			if err := insertView(ctx, tx, workspaceID, databaseID, &link.ID, view, now); err != nil {
				return err
			}
		}
	}
	return nil
}
