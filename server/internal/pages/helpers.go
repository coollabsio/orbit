package pages

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
)

// Renumber gives the sibling pages ids positions in this order, writing only the ones that change: index for a
// page list, sparse positions for the rows of a database (databases.PlaceRows), where moved (the page just put
// into the list, or the zero id) takes a free position between its neighbours.
func Renumber(ctx context.Context, tx *sql.Tx, ids []id.ID, moved id.ID) error {
	if len(ids) == 0 {
		return nil
	}
	var databaseID id.ID
	err := tx.QueryRowContext(ctx, "SELECT parent.id FROM pages AS child JOIN pages AS parent ON parent.id = "+
		"child.parent_id WHERE child.id = $1 AND parent.kind = 'database'", ids[0]).Scan(&databaseID)
	if err == nil {
		return databases.PlaceRows(ctx, tx, databaseID, ids, moved)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for position, pageID := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE pages SET position = $1 WHERE id = $2 AND position <> $3",
			int64(position), pageID, int64(position)); err != nil {
			return err
		}
	}
	return nil
}

// positionOf is the stored position of a page.
func positionOf(ctx context.Context, tx *sql.Tx, pageID id.ID) (int64, error) {
	var position int64
	err := tx.QueryRowContext(ctx, "SELECT position FROM pages WHERE id = $1", pageID).Scan(&position)
	return position, err
}

// isAncestor: whether ancestor is on the parent chain of pageID.
func isAncestor(ctx context.Context, tx *sql.Tx, ancestor, pageID id.ID) (bool, error) {
	var found db.Flag
	err := tx.QueryRowContext(ctx, "WITH RECURSIVE ancestors(id) AS ( "+
		"SELECT parent_id FROM pages WHERE id = $1 "+
		"UNION "+
		"SELECT pages.parent_id FROM pages JOIN ancestors ON pages.id = ancestors.id "+
		") "+
		"SELECT EXISTS(SELECT 1 FROM ancestors WHERE id = $2)", pageID, ancestor).Scan(&found)
	return bool(found), err
}

// IsDatabase: whether pageID is a database page (in any state).
func IsDatabase(ctx context.Context, q db.Querier, pageID id.ID) (bool, error) {
	var found db.Flag
	err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pages WHERE id = $1 AND kind = 'database')", pageID).
		Scan(&found)
	return bool(found), err
}

// isTemplate: whether the page is a row template of its database.
func isTemplate(ctx context.Context, q db.Querier, pageID id.ID) (bool, error) {
	var found db.Flag
	err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM database_templates WHERE page_id = $1)", pageID).
		Scan(&found)
	return bool(found), err
}

// livePageSpace is the space of a live page the caller can see; nil when it is missing, trashed, or someone
// else's private page.
func livePageSpace(ctx context.Context, tx *sql.Tx, workspaceID, pageID, actorID id.ID) (*Space, error) {
	var teamspaceID *id.ID
	err := tx.QueryRowContext(ctx, "SELECT teamspace_id FROM pages WHERE id = $1 AND workspace_id = $2 "+
		"AND deleted_at IS NULL AND "+Visible(3), pageID, workspaceID, actorID).Scan(&teamspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	space := PrivateSpace(actorID)
	if teamspaceID != nil {
		space = TeamspaceSpace(*teamspaceID)
	}
	return &space, nil
}

// resolveSpace applies the space rules: under a parent the page takes the parent's space (a contradicting
// request is invalid); at the root it takes the requested space, else fallback, else the workspace's default
// teamspace.
func resolveSpace(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, parentID *id.ID,
	request SpaceRequest, fallback *Space) (Space, error) {
	wantsPrivate := request.Private != nil && *request.Private
	if wantsPrivate && request.TeamspaceID != nil {
		return Space{}, invalid("teamspace_id")
	}
	if parentID != nil {
		space, err := livePageSpace(ctx, tx, workspaceID, *parentID, actorID)
		if err != nil {
			return Space{}, err
		}
		if space == nil {
			return Space{}, ErrNotFound
		}
		if request.Private != nil && *request.Private != space.Private {
			return Space{}, invalid("private")
		}
		if request.TeamspaceID != nil && *space != TeamspaceSpace(*request.TeamspaceID) {
			return Space{}, invalid("teamspace_id")
		}
		return *space, nil
	}
	if wantsPrivate {
		return PrivateSpace(actorID), nil
	}
	if request.TeamspaceID != nil {
		exists, err := teamspaces.Exists(ctx, tx, workspaceID, *request.TeamspaceID)
		if err != nil {
			return Space{}, err
		}
		if !exists {
			return Space{}, ErrTeamspaceNotFound
		}
		return TeamspaceSpace(*request.TeamspaceID), nil
	}
	if fallback != nil {
		// `private: false` asks to leave the private space.
		if !(fallback.Private && request.Private != nil && !*request.Private) {
			return *fallback, nil
		}
	}
	teamspaceID, err := teamspaces.DefaultTeamspace(ctx, tx, workspaceID)
	if err != nil {
		return Space{}, err
	}
	if teamspaceID == nil {
		return Space{}, ErrTeamspaceNotFound
	}
	return TeamspaceSpace(*teamspaceID), nil
}

// createdWholeSubtree: whether actorID created the page and every descendant, trashed ones too (they move along).
func createdWholeSubtree(ctx context.Context, tx *sql.Tx, pageID, actorID id.ID) (bool, error) {
	var others int64
	err := tx.QueryRowContext(ctx, "WITH RECURSIVE subtree(id) AS ( "+
		"SELECT $1 "+
		"UNION ALL "+
		"SELECT pages.id FROM pages JOIN subtree ON pages.parent_id = subtree.id "+
		") "+
		"SELECT CAST(COUNT(*) AS BIGINT) FROM pages "+
		"WHERE id IN (SELECT id FROM subtree) AND creator_id != $2", pageID, actorID).Scan(&others)
	return others == 0, err
}

// moveDescendants moves every descendant (trashed ones too, so a later restore stays consistent) into space, one
// depth level at a time so each row's parent is already in the new space when the pages_parent_space_update
// trigger checks it.
func moveDescendants(ctx context.Context, tx *sql.Tx, pageID id.ID, space Space) error {
	for depth := int64(1); ; depth++ {
		result, err := tx.ExecContext(ctx, "WITH RECURSIVE subtree(id, depth) AS ( "+
			"SELECT $1, 0 "+
			"UNION ALL "+
			"SELECT pages.id, subtree.depth + 1 FROM pages JOIN subtree ON pages.parent_id = subtree.id "+
			"WHERE subtree.depth < $2 "+
			") "+
			"UPDATE pages SET teamspace_id = $3, owner_id = $4 "+
			"WHERE id IN (SELECT id FROM subtree WHERE depth = $5)",
			pageID, depth, space.teamspaceColumn(), space.ownerColumn(), depth)
		if err != nil {
			return err
		}
		if moved, err := result.RowsAffected(); err != nil || moved == 0 {
			return err
		}
	}
}

// LiveSubtree is the live sub-pages of pageID, all levels deep: parents first, siblings in order.
func LiveSubtree(ctx context.Context, tx *sql.Tx, pageID id.ID) ([]Record, error) {
	rows, err := tx.QueryContext(ctx, "WITH RECURSIVE subtree(page_id, depth) AS ( "+
		"SELECT $1, 0 "+
		"UNION ALL "+
		"SELECT pages.id, subtree.depth + 1 FROM pages "+
		"JOIN subtree ON pages.parent_id = subtree.page_id WHERE pages.deleted_at IS NULL "+
		") "+
		"SELECT "+pageColumns+" FROM pages JOIN subtree ON subtree.page_id = pages.id "+
		"WHERE subtree.depth > 0 ORDER BY subtree.depth, pages.parent_id, pages.position, pages.id", pageID)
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

// PageInTx is a live (deleted false) or trashed (deleted true) page of the workspace that the caller can see, or
// ErrNotFound.
func PageInTx(ctx context.Context, tx *sql.Tx, workspaceID, pageID, actorID id.ID, deleted bool) (Record, error) {
	flag := int64(0)
	if deleted {
		flag = 1
	}
	record, err := scanRecord(tx.QueryRowContext(ctx, "SELECT "+pageColumns+" FROM pages WHERE id = $1 "+
		"AND workspace_id = $2 AND "+Visible(3)+
		" AND (($4 = 1 AND deleted_at IS NOT NULL) OR ($5 = 0 AND deleted_at IS NULL))",
		pageID, workspaceID, actorID, flag, flag))
	return record, noRows(err, ErrNotFound)
}

// pageByIDInTx is a page by id in any state (live or trashed), without a visibility check; nil when missing.
func pageByIDInTx(ctx context.Context, q db.Querier, pageID id.ID) (*Record, error) {
	record, err := scanRecord(q.QueryRowContext(ctx, "SELECT "+pageColumns+" FROM pages WHERE id = $1", pageID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &record, nil
}

// userInTx is the user's id and display name.
func userInTx(ctx context.Context, tx *sql.Tx, userID id.ID) (User, error) {
	var name string
	err := tx.QueryRowContext(ctx, "SELECT display_name FROM users WHERE id = $1", userID).Scan(&name)
	if err != nil {
		return User{}, noRows(err, ErrCorrupt)
	}
	return User{ID: userID, DisplayName: name}, nil
}

// collabGeneration is the epoch reported for pages without a collaborative document yet.
func collabGeneration(ctx context.Context, tx *sql.Tx) (string, error) {
	var generation string
	err := tx.QueryRowContext(ctx, "SELECT generation FROM page_collab_meta WHERE id = 1").Scan(&generation)
	return generation, err
}

// Revision is a concurrency token that changes with every change of a record, co-edits included. Co-edits do not
// bump version, but every co-edit that reaches the stored content moves updated_at forward, so the pair covers
// both. Below 2^53, so JavaScript reads it exactly.
func Revision(version uint64, updatedAt timestamp.Millis) uint64 {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%d:%d", version, updatedAt.Int64())))
	return binary.BigEndian.Uint64(digest[:8]) >> 11
}

// expected is what a write must match to show that its caller saw the current page: a version, or (revision
// true) the page's Revision.
type expected struct {
	value    uint64
	revision bool
}

func (e expected) check(current *Record) error {
	seen := e.value == current.Version
	if e.revision {
		seen = e.value == Revision(current.Version, current.UpdatedAt)
	}
	if seen {
		return nil
	}
	return e.conflict(current)
}

// conflict is the conflict of a write whose caller did not see current; a revision conflict names the value the
// caller sends next as `version`.
func (e expected) conflict(current *Record) error {
	value, err := asJSONValue(current)
	if err != nil {
		return ErrCorrupt
	}
	if e.revision {
		if object, ok := value.(map[string]any); ok {
			object["version"] = Revision(current.Version, current.UpdatedAt)
		}
	}
	return &VersionConflictError{Current: value}
}

func checkVersion(expectedVersion, current uint64, record *Record) error {
	if expectedVersion == current {
		return nil
	}
	return expected{value: expectedVersion}.conflict(record)
}

func asJSONValue(v any) (any, error) {
	encoded, err := httpx.MarshalJSON(v)
	if err != nil {
		return nil, err
	}
	return doc.Parse(encoded)
}

// siblingIDs is the live siblings in space under parentID (the space's root when nil), without exclude, in order.
func siblingIDs(ctx context.Context, tx *sql.Tx, workspaceID id.ID, space Space, parentID *id.ID,
	exclude id.ID) ([]id.ID, error) {
	return queryIDs(ctx, tx, "SELECT id FROM pages WHERE workspace_id = $1 AND teamspace_id IS NOT DISTINCT FROM $2 "+
		"AND owner_id IS NOT DISTINCT FROM $3 AND parent_id IS NOT DISTINCT FROM $4 AND deleted_at IS NULL "+
		"AND id <> $5 ORDER BY position, id",
		workspaceID, space.teamspaceColumn(), space.ownerColumn(), parentID, exclude)
}

func queryIDs(ctx context.Context, q db.Querier, query string, args ...any) ([]id.ID, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []id.ID
	for rows.Next() {
		var value id.ID
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		list = append(list, value)
	}
	return list, rows.Err()
}

func queryStrings(ctx context.Context, q db.Querier, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		list = append(list, value)
	}
	return list, rows.Err()
}

// insertIndex is position clamped to [0, len]; len (append) when position is nil.
func insertIndex(position *int64, length int) int {
	if position == nil {
		return length
	}
	return int(min(max(*position, 0), int64(length)))
}

func insertAt(list []id.ID, index int, value id.ID) []id.ID {
	list = append(list, id.ID{})
	copy(list[index+1:], list[index:])
	list[index] = value
	return list
}

func indexOf(list []id.ID, value id.ID) int {
	for i, item := range list {
		if item == value {
			return i
		}
	}
	return -1
}

// copyTitle is "<title> (copy)" within the title limit; "Untitled (copy)" when the title is blank.
func copyTitle(title string) string {
	base := title
	if strings.TrimSpace(title) == "" {
		base = "Untitled"
	}
	keep := titleMaxChars - utf8.RuneCountInString(copySuffix)
	if utf8.RuneCountInString(base) > keep {
		runes := []rune(base)
		base = string(runes[:keep])
	}
	return base + copySuffix
}

// withoutPageBlocks is content without the `page` blocks (at any depth) that link to one of pageIDs.
func withoutPageBlocks(content []any, pageIDs []string) []any {
	out := make([]any, 0, len(content))
	for _, block := range content {
		object, isObject := block.(map[string]any)
		if isObject && object["type"] == "page" {
			props, _ := object["props"].(map[string]any)
			if linked, ok := props["pageId"].(string); ok && containsString(pageIDs, linked) {
				continue
			}
		}
		if isObject {
			if children, ok := object["children"].([]any); ok {
				clone := make(map[string]any, len(object))
				for key, value := range object {
					clone[key] = value
				}
				clone["children"] = withoutPageBlocks(children, pageIDs)
				block = clone
			}
		}
		out = append(out, block)
	}
	return out
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// SanitizeBlocks cleans blocks from a REST write or a stored version the way the live document cleans them, so
// content_json never holds a link or file URL that the editor would drop (sanitize_page_blocks).
func SanitizeBlocks(content []any, workspaceID, pageID id.ID) []any {
	if content == nil {
		content = []any{}
	}
	return doc.SanitizeBlocksFor(content, doc.LinkPolicy{Kind: doc.DocKindPage, WorkspaceID: workspaceID.String(),
		DocID: pageID.String()})
}

// ContentText collects every string under a "text" key, in document order, joined with spaces; a mention
// contributes @<name> (so search finds who a page mentions).
func ContentText(content []any) string {
	var parts []string
	for _, block := range content {
		collectText(block, &parts)
	}
	return strings.Join(parts, " ")
}

func collectText(value any, parts *[]string) {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			collectText(item, parts)
		}
	case map[string]any:
		if v["type"] == "mention" {
			props, _ := v["props"].(map[string]any)
			if name, ok := props["name"].(string); ok && strings.TrimSpace(name) != "" {
				*parts = append(*parts, "@"+name)
			}
			return
		}
		// Object keys are sorted (as the stored JSON has them), so a block's own text comes before its children.
		if text, ok := v["text"].(string); ok && text != "" {
			*parts = append(*parts, text)
		}
		if content, ok := v["content"]; ok {
			collectText(content, parts)
		}
		keys := make([]string, 0, len(v))
		for key := range v {
			if key != "text" && key != "content" && key != "children" {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		for _, key := range keys {
			collectText(v[key], parts)
		}
		if children, ok := v["children"]; ok {
			collectText(children, parts)
		}
	}
}
