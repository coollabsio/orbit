package pages

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/collab"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Favorites are the caller's own ordered shortcuts. They are not audited and emit no realtime event. Only
// favorites of live pages the caller can see are listed; the rest keep their row, so a restored page returns in
// place.

func (s *Store) Favorites(ctx context.Context, workspaceID, actorID id.ID) (FavoriteList, error) {
	if _, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return FavoriteList{}, err
	}
	items, err := visibleFavorites(ctx, s.db.Pool(), workspaceID, actorID)
	return FavoriteList{Items: items}, err
}

// AddFavorite adds the page as the caller's last favorite; an existing favorite is left in place. A row template
// is not a favorite: not found, and nothing is stored.
func (s *Store) AddFavorite(ctx context.Context, workspaceID, pageID, actorID id.ID, now timestamp.Millis) (Favorite, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Favorite{}, err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return Favorite{}, err
	}
	if _, err := PageInTx(ctx, tx, workspaceID, pageID, actorID, false); err != nil {
		return Favorite{}, err
	}
	if template, err := isTemplate(ctx, tx, pageID); err != nil {
		return Favorite{}, err
	} else if template {
		return Favorite{}, ErrNotFound
	}
	order, err := favoriteOrder(ctx, tx, workspaceID, actorID)
	if err != nil {
		return Favorite{}, err
	}
	if indexOf(order, pageID) < 0 {
		if _, err := tx.ExecContext(ctx, "INSERT INTO page_favorites (workspace_id, user_id, page_id, position, created_at) "+
			"VALUES ($1, $2, $3, $4, $5)", workspaceID, actorID, pageID, int64(len(order)), now); err != nil {
			return Favorite{}, err
		}
		order = append(order, pageID)
		if err := renumberFavorites(ctx, tx, actorID, order); err != nil {
			return Favorite{}, err
		}
	}
	list, err := visibleFavorites(ctx, tx, workspaceID, actorID)
	if err != nil {
		return Favorite{}, err
	}
	if err := tx.Commit(); err != nil {
		return Favorite{}, err
	}
	for _, favorite := range list {
		if favorite.PageID == pageID {
			return favorite, nil
		}
	}
	return Favorite{}, ErrNotFound
}

// RemoveFavorite removes the page from the caller's favorites; removing a non-favorite is a no-op.
func (s *Store) RemoveFavorite(ctx context.Context, workspaceID, pageID, actorID id.ID) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return err
	}
	if _, err := PageInTx(ctx, tx, workspaceID, pageID, actorID, false); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM page_favorites WHERE workspace_id = $1 AND user_id = $2 AND page_id = $3",
		workspaceID, actorID, pageID)
	if err != nil {
		return err
	}
	if removed, err := result.RowsAffected(); err != nil {
		return err
	} else if removed > 0 {
		order, err := favoriteOrder(ctx, tx, workspaceID, actorID)
		if err != nil {
			return err
		}
		if err := renumberFavorites(ctx, tx, actorID, order); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MoveFavorite moves a favorite to index position among the caller's visible favorites (clamped to the end).
// Hidden favorites keep their place relative to their visible neighbours.
func (s *Store) MoveFavorite(ctx context.Context, workspaceID, pageID, actorID id.ID, position int64) (FavoriteList, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return FavoriteList{}, err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return FavoriteList{}, err
	}
	if _, err := PageInTx(ctx, tx, workspaceID, pageID, actorID, false); err != nil {
		return FavoriteList{}, err
	}
	order, err := favoriteOrder(ctx, tx, workspaceID, actorID)
	if err != nil {
		return FavoriteList{}, err
	}
	current := indexOf(order, pageID)
	if current < 0 {
		return FavoriteList{}, ErrNotFound
	}
	order = append(order[:current], order[current+1:]...)
	favorites, err := visibleFavorites(ctx, tx, workspaceID, actorID)
	if err != nil {
		return FavoriteList{}, err
	}
	var shown []id.ID
	for _, favorite := range favorites {
		if favorite.PageID != pageID {
			shown = append(shown, favorite.PageID)
		}
	}
	index := insertIndex(&position, len(shown))
	at := len(order)
	if index < len(shown) {
		if i := indexOf(order, shown[index]); i >= 0 {
			at = i
		}
	} else if len(shown) > 0 {
		if i := indexOf(order, shown[len(shown)-1]); i >= 0 {
			at = i + 1
		}
	}
	order = insertAt(order, at, pageID)
	if err := renumberFavorites(ctx, tx, actorID, order); err != nil {
		return FavoriteList{}, err
	}
	items, err := visibleFavorites(ctx, tx, workspaceID, actorID)
	if err != nil {
		return FavoriteList{}, err
	}
	return FavoriteList{Items: items}, tx.Commit()
}

// favoriteOrder is every favorite of the caller in the workspace (hidden ones too), in order.
func favoriteOrder(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID) ([]id.ID, error) {
	return queryIDs(ctx, tx, "SELECT page_id FROM page_favorites WHERE workspace_id = $1 AND user_id = $2 "+
		"ORDER BY position, page_id", workspaceID, actorID)
}

// visibleFavorites is the caller's favorites of live pages they can see, in order.
func visibleFavorites(ctx context.Context, q db.Querier, workspaceID, actorID id.ID) ([]Favorite, error) {
	rows, err := q.QueryContext(ctx, "SELECT page_favorites.page_id AS page_id, pages.title AS title, pages.icon AS icon, "+
		"pages.kind AS kind, parent.id AS database_id, parent.title AS database_title "+
		"FROM page_favorites JOIN pages ON pages.id = page_favorites.page_id "+
		"LEFT JOIN pages AS parent ON parent.id = pages.parent_id AND parent.kind = 'database' "+
		"WHERE page_favorites.workspace_id = $1 AND page_favorites.user_id = $2 "+
		"AND pages.workspace_id = page_favorites.workspace_id AND pages.deleted_at IS NULL "+
		"AND "+Visible(3)+" AND "+NotTemplate+" ORDER BY page_favorites.position, page_favorites.page_id",
		workspaceID, actorID, actorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Favorite{}
	for rows.Next() {
		var (
			f    Favorite
			kind string
		)
		if err := rows.Scan(&f.PageID, &f.Title, &f.Icon, &kind, &f.DatabaseID, &f.DatabaseTitle); err != nil {
			return nil, err
		}
		if f.Kind, err = parseKind(kind); err != nil {
			return nil, err
		}
		f.Position = int64(len(items))
		items = append(items, f)
	}
	return items, rows.Err()
}

func renumberFavorites(ctx context.Context, tx *sql.Tx, actorID id.ID, ids []id.ID) error {
	for position, pageID := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE page_favorites SET position = $1 WHERE user_id = $2 AND page_id = $3 "+
			"AND position <> $4", int64(position), actorID, pageID, int64(position)); err != nil {
			return err
		}
	}
	return nil
}

// SetLock locks (locked) or unlocks the page; any member who can see it may. Setting the state the page already
// has changes nothing (same version, no audit). A change bumps the version and closes the page's co-editing
// sockets with 4423 so every editor reloads the lock state.
func (s *Store) SetLock(ctx context.Context, workspaceID, pageID, actorID id.ID, locked bool, requestID string,
	now timestamp.Millis) (Record, error) {
	if err := s.getVisible(ctx, workspaceID, pageID, actorID); err != nil {
		return Record{}, err
	}
	// The room is held across the transaction, so no update lands between commit and flag.
	room, err := collab.Of(s.db).LockChange(ctx, collab.PageKey(pageID))
	if err != nil {
		return Record{}, err
	}
	defer room.Close()
	tx, err := s.db.ImmediateTransaction(ctx)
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
	if (current.LockedAt != nil) == locked {
		return current, tx.Rollback()
	}
	var (
		lockedAt *timestamp.Millis
		lockedBy *User
	)
	if locked {
		user, err := userInTx(ctx, tx, actorID)
		if err != nil {
			return Record{}, err
		}
		at := now
		lockedAt, lockedBy = &at, &user
	}
	var lockedByID *id.ID
	if lockedBy != nil {
		lockedByID = &lockedBy.ID
	}
	if _, err := tx.ExecContext(ctx, "UPDATE pages SET locked_at = $1, locked_by = $2, version = version + 1 "+
		"WHERE id = $3 AND workspace_id = $4 AND deleted_at IS NULL", lockedAt, lockedByID, pageID,
		workspaceID); err != nil {
		return Record{}, err
	}
	action := "page.unlocked"
	if locked {
		action = "page.locked"
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, action, "page", pageID, requestID, now); err != nil {
		return Record{}, err
	}
	if err := tx.Commit(); err != nil {
		return Record{}, err
	}
	room.Commit(locked)
	current.Version++
	current.LockedAt, current.LockedBy = lockedAt, lockedBy
	return current, nil
}

// RecordVisit records that the caller opened the page (POST .../visit), for their recent pages. Private to the
// member, not audited, no realtime event.
func (s *Store) RecordVisit(ctx context.Context, workspaceID, pageID, actorID id.ID, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return err
	}
	if _, err := PageInTx(ctx, tx, workspaceID, pageID, actorID, false); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO page_visits (workspace_id, user_id, page_id, visited_at) VALUES ($1, $2, $3, $4) "+
		"ON CONFLICT (user_id, page_id) DO UPDATE SET visited_at = CASE "+
		"WHEN excluded.visited_at > page_visits.visited_at THEN excluded.visited_at "+
		"ELSE page_visits.visited_at END", workspaceID, actorID, pageID, now); err != nil {
		return err
	}
	// Keep the newest few per member and workspace.
	if _, err := tx.ExecContext(ctx, "DELETE FROM page_visits WHERE workspace_id = $1 AND user_id = $2 AND page_id NOT IN ( "+
		"SELECT page_id FROM page_visits WHERE workspace_id = $1 AND user_id = $2 "+
		"ORDER BY visited_at DESC, page_id LIMIT $3)", workspaceID, actorID, int64(visitsKept)); err != nil {
		return err
	}
	return tx.Commit()
}

// RecentPages is the caller's most recently opened live, visible pages, newest first.
func (s *Store) RecentPages(ctx context.Context, workspaceID, actorID id.ID, limit int) (RecentPageList, error) {
	if _, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return RecentPageList{}, err
	}
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT pages.id AS id, pages.parent_id AS parent_id, "+
		"pages.teamspace_id AS teamspace_id, pages.title AS title, pages.icon AS icon, pages.kind AS kind, "+
		"parent.title AS database_title, page_visits.visited_at AS visited_at "+
		"FROM page_visits JOIN pages ON pages.id = page_visits.page_id "+
		"LEFT JOIN pages AS parent ON parent.id = pages.parent_id AND parent.kind = 'database' "+
		"WHERE page_visits.workspace_id = $1 AND page_visits.user_id = $2 "+
		"AND pages.workspace_id = page_visits.workspace_id AND pages.deleted_at IS NULL AND "+Visible(3)+" "+
		"AND "+NotTemplate+" ORDER BY page_visits.visited_at DESC, pages.id LIMIT $4",
		workspaceID, actorID, actorID, int64(limit))
	if err != nil {
		return RecentPageList{}, err
	}
	defer rows.Close()
	items := []RecentPage{}
	for rows.Next() {
		var (
			p    RecentPage
			kind string
		)
		if err := rows.Scan(&p.ID, &p.ParentID, &p.TeamspaceID, &p.Title, &p.Icon, &kind, &p.DatabaseTitle,
			&p.VisitedAt); err != nil {
			return RecentPageList{}, err
		}
		if p.Kind, err = parseKind(kind); err != nil {
			return RecentPageList{}, err
		}
		p.Private = p.TeamspaceID == nil
		items = append(items, p)
	}
	return RecentPageList{Items: items}, rows.Err()
}
