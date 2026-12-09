package databases

// Relation properties (spec P3 item 9, decision D-P3-5): links from rows of one database to rows of
// a target database (or the same one). Each link is one page_relations row, stored under the pair's primary
// property only. The synced property of a two-way pair (in the target database) reads the same rows from the
// other side: property_id = the primary property and related_page_id = its row. Nothing is ever copied between
// the two sides.
//
// Reads (relationsFill) list only related pages the reader can read and count the others in hidden_links;
// trashed pages are left out until a restore. Writes (writeCell) replace the cell's visible links and keep the
// hidden ones.

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// MaxLinks is the links one relation cell may hold for a write, on either side (spec 19).
const MaxLinks = MaxCellItems

// readable is the pages the reader can read: teamspace pages and the reader's private pages (binds the reader).
func readable(param int) string {
	return fmt.Sprintf("(pages.teamspace_id IS NOT NULL OR pages.owner_id = $%d)", param)
}

func (c RelationConfig) stored() RelationConfig {
	c.TwoWay = nil
	return c
}

// relationSide is the page_relations key of a property's cells: the property id, the cell's row column and the
// related page column.
type relationSide struct {
	key         id.ID
	mine, other string
}

// side is the key of this property's cells; ok false for a synced property whose primary is gone.
func (c RelationConfig) side(propertyID id.ID) (relationSide, bool) {
	if c.Primary {
		return relationSide{propertyID, "page_id", "related_page_id"}, true
	}
	if c.SyncedPropertyID == nil {
		return relationSide{}, false
	}
	return relationSide{*c.SyncedPropertyID, "related_page_id", "page_id"}, true
}

// parseRelationIDs parses a relation value: page ids, unique, at most 100 (one with limit: one). [] and null are
// empty.
func parseRelationIDs(config RelationConfig, raw any) ([]id.ID, error) {
	if raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, errInvalidValue
	}
	limit := MaxLinks
	if config.Limit == RelationOne {
		limit = 1
	}
	if len(list) > limit {
		return nil, errInvalidValue
	}
	ids := make([]id.ID, 0, len(list))
	for _, item := range list {
		text, ok := item.(string)
		if !ok {
			return nil, errInvalidValue
		}
		parsed, err := id.Parse(text)
		if err != nil || containsID(ids, parsed) {
			return nil, errInvalidValue
		}
		ids = append(ids, parsed)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return ids, nil
}

type relationLink struct {
	rowID, pageID, title string
	icon                 *string
	readable             bool
}

// links is the links of one relation property's cells in cell order. Trashed pages and templates are left out;
// among narrows to the cells of those rows, rowIDBatch per query (nil: every cell of the property).
func links(ctx context.Context, tx *sql.Tx, actorID id.ID, config RelationConfig, side relationSide,
	among []string) ([]relationLink, error) {
	order := "page_relations.created_at, pages.id"
	if config.Primary {
		order = "page_relations.position, page_relations.created_at, pages.id"
	}
	batches := [][]string{nil}
	if among != nil {
		batches = slices.Collect(slices.Chunk(among, rowIDBatch))
	}
	var out []relationLink
	for _, batch := range batches {
		query := db.NewSqlBuilder("SELECT page_relations." + side.mine + " AS row_id, pages.id AS page_id, " +
			"pages.title AS title, pages.icon AS icon, CASE WHEN (pages.teamspace_id IS NOT NULL OR " +
			"pages.owner_id = ").PushBind(actorID).Push(") THEN 1 ELSE 0 END AS readable FROM page_relations " +
			"JOIN pages ON pages.id = page_relations." + side.other + " WHERE page_relations.property_id = ").
			PushBind(side.key).Push(" AND pages.parent_id = ").PushBind(config.DatabaseID).
			Push(" AND pages.deleted_at IS NULL AND " + notTemplate)
		if batch != nil {
			query.Push(" AND page_relations." + side.mine + " IN (")
			list := query.Separated(", ")
			for _, rowID := range batch {
				list.PushBind(rowID)
			}
			query.Push(")")
		}
		query.Push(" ORDER BY " + order)
		if err := each(ctx, tx, query.SQL(), query.Args(), func(rows *sql.Rows) error {
			var link relationLink
			var flag int64
			if err := rows.Scan(&link.rowID, &link.pageID, &link.title, &link.icon, &flag); err != nil {
				return err
			}
			link.readable = flag == 1
			out = append(out, link)
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// templateValues is the relation values a row made from templateID starts with: the template's links to pages
// actorID can read, as PATCH …/values takes them.
func templateValues(ctx context.Context, tx *sql.Tx, actorID id.ID, properties []Property,
	templateID id.ID) ([]RawValue, error) {
	template := []string{templateID.String()}
	var values []RawValue
	for _, property := range properties {
		if property.Kind.Type != TypeRelation {
			continue
		}
		side, ok := property.Kind.Relation.side(property.ID)
		if !ok {
			continue
		}
		list, err := links(ctx, tx, actorID, property.Kind.Relation, side, template)
		if err != nil {
			return nil, err
		}
		var ids []any
		for _, link := range list {
			if link.readable {
				ids = append(ids, link.pageID)
			}
		}
		if len(ids) > 0 {
			values = append(values, RawValue{PropertyID: property.ID, Value: ids})
		}
	}
	return values, nil
}

// copyPageLinks gives the new page to (a template made from the row from) the links of from on both sides of
// every relation property of the database.
func copyPageLinks(ctx context.Context, tx *sql.Tx, properties []Property, from, to id.ID,
	now timestamp.Millis) error {
	for _, property := range properties {
		if property.Kind.Type != TypeRelation {
			continue
		}
		side, ok := property.Kind.Relation.side(property.ID)
		if !ok {
			continue
		}
		page, related := "page_id", "$3"
		if side.mine == "page_id" {
			page, related = "$3", "related_page_id"
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO page_relations (property_id, page_id, related_page_id, "+
			"workspace_id, position, created_at) SELECT property_id, "+page+", "+related+", workspace_id, position, $4 "+
			"FROM page_relations WHERE property_id = $1 AND "+side.mine+" = $2 "+
			"ON CONFLICT (property_id, page_id, related_page_id) DO NOTHING", side.key, from, to, now); err != nil {
			return err
		}
	}
	return nil
}

// relationsFill puts the relation values of rows into their Values (visible page ids, in order) and HiddenLinks,
// and returns the visible related pages.
func relationsFill(ctx context.Context, tx *sql.Tx, scope ComputeScope, properties []Property,
	rows []DatabaseRow) (Computed, error) {
	computed := Computed{RelatedPages: map[string]RelatedPage{}}
	// Up to linkedLoad rows read only their own cells; more (a whole database) read every cell at once.
	var only []string
	if len(rows) <= linkedLoad {
		only = make([]string, len(rows))
		for at, row := range rows {
			only[at] = row.ID.String()
		}
	}
	index := make(map[string]int, len(rows))
	for at, row := range rows {
		index[row.ID.String()] = at
	}
	for _, property := range properties {
		if property.Kind.Type != TypeRelation {
			continue
		}
		config := property.Kind.Relation
		side, ok := config.side(property.ID)
		if !ok {
			continue
		}
		list, err := links(ctx, tx, scope.ActorID, config, side, only)
		if err != nil {
			return Computed{}, err
		}
		type cellLinks struct {
			ids    []any
			hidden uint64
		}
		cells := map[int]*cellLinks{}
		for _, link := range list {
			at, ok := index[link.rowID]
			if !ok {
				continue
			}
			c := cells[at]
			if c == nil {
				c = &cellLinks{}
				cells[at] = c
			}
			if link.readable {
				c.ids = append(c.ids, link.pageID)
				if _, seen := computed.RelatedPages[link.pageID]; !seen {
					computed.RelatedPages[link.pageID] = RelatedPage{Title: link.title, Icon: link.icon,
						DatabaseID: config.DatabaseID}
				}
			} else {
				c.hidden++
			}
		}
		key := property.ID.String()
		for at, c := range cells {
			row := &rows[at]
			if len(c.ids) > 0 {
				row.Values[key] = c.ids
			}
			if c.hidden > 0 {
				if row.HiddenLinks == nil {
					row.HiddenLinks = map[string]uint64{}
				}
				row.HiddenLinks[key] = c.hidden
			}
		}
	}
	return computed, nil
}

// readableRows is the live rows of databaseID that actorID can read.
func readableRows(ctx context.Context, tx *sql.Tx, databaseID, actorID id.ID) (map[string]bool, error) {
	list, err := strings1(ctx, tx, "SELECT id FROM pages WHERE parent_id = $1 AND deleted_at IS NULL AND "+
		readable(2)+" AND "+notTemplate, databaseID, actorID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(list))
	for _, rowID := range list {
		out[rowID] = true
	}
	return out, nil
}

// writeCell replaces the visible links of one relation cell (rowID, propertyID) with ids, in order. Each id must
// be a live row of the target database that the writer can read; links to pages the writer cannot read (and to
// trashed pages) stay. A synced cell with more than MaxLinks links is read-only ("Edit from <other database>").
func writeCell(ctx context.Context, tx *sql.Tx, workspaceID, actorID, rowID, propertyID id.ID, ids []id.ID,
	now timestamp.Millis) error {
	invalid := fieldError("values." + propertyID.String())
	_, property, found, err := propertyByID(ctx, tx, propertyID)
	if err != nil {
		return err
	}
	if !found || property.Kind.Type != TypeRelation {
		return invalid
	}
	config := property.Kind.Relation
	side, ok := config.side(propertyID)
	if !ok {
		return invalid
	}
	allowed, err := readableRows(ctx, tx, config.DatabaseID, actorID)
	if err != nil {
		return err
	}
	for _, pageID := range ids {
		if !allowed[pageID.String()] {
			return invalid
		}
	}
	type current struct {
		page     string
		position int64
	}
	var list []current
	if err := each(ctx, tx, "SELECT "+side.other+" AS page_id, position FROM page_relations "+
		"WHERE property_id = $1 AND "+side.mine+" = $2 ORDER BY position", []any{side.key, rowID},
		func(rows *sql.Rows) error {
			var item current
			if err := rows.Scan(&item.page, &item.position); err != nil {
				return err
			}
			list = append(list, item)
			return nil
		}); err != nil {
		return err
	}
	var visible []string
	existing := map[string]bool{}
	for _, item := range list {
		existing[item.page] = true
		if allowed[item.page] {
			visible = append(visible, item.page)
		}
	}
	if !config.Primary && len(visible) > MaxLinks {
		return fieldError("values." + propertyID.String() + ".too_many_links")
	}
	wanted := make(map[string]bool, len(ids))
	for _, pageID := range ids {
		wanted[pageID.String()] = true
	}
	row := rowID.String()
	for _, page := range visible {
		if wanted[page] {
			continue
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM page_relations WHERE property_id = $1 AND "+side.mine+
			" = $2 AND "+side.other+" = $3", side.key, row, page); err != nil {
			return err
		}
	}
	for at, pageID := range ids {
		page := pageID.String()
		pageColumn, relatedColumn := page, row
		if config.Primary {
			pageColumn, relatedColumn = row, page
		}
		if existing[page] {
			if config.Primary {
				if _, err := tx.ExecContext(ctx, "UPDATE page_relations SET position = $1 "+
					"WHERE property_id = $2 AND page_id = $3 AND related_page_id = $4", int64(at), side.key, pageColumn,
					relatedColumn); err != nil {
					return err
				}
			}
			continue
		}
		// The reverse side of a new link goes last in the primary cell of the other row.
		position := int64(at)
		if !config.Primary {
			if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(position) + 1, 0) FROM page_relations "+
				"WHERE property_id = $1 AND page_id = $2", side.key, pageColumn).Scan(&position); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO page_relations (property_id, page_id, related_page_id, "+
			"workspace_id, position, created_at) VALUES ($1, $2, $3, $4, $5, $6) "+
			"ON CONFLICT (property_id, page_id, related_page_id) DO NOTHING", side.key, pageColumn, relatedColumn,
			workspaceID, position, now); err != nil {
			return err
		}
	}
	return nil
}

// propertyByID is a property and its database; found false when there is none.
func propertyByID(ctx context.Context, tx *sql.Tx, propertyID id.ID) (id.ID, Property, bool, error) {
	var rawID, databaseText, name, propertyType, config string
	var position int64
	err := tx.QueryRowContext(ctx, "SELECT id, database_id, name, type, config_json, position FROM "+
		"database_properties WHERE id = $1", propertyID).Scan(&rawID, &databaseText, &name, &propertyType, &config,
		&position)
	if isNoRows(err) {
		return id.ID{}, Property{}, false, nil
	}
	if err != nil {
		return id.ID{}, Property{}, false, err
	}
	databaseID, err := parseID(databaseText)
	if err != nil {
		return id.ID{}, Property{}, false, err
	}
	property, err := PropertyFromStored(rawID, name, propertyType, config, position)
	if err != nil {
		return id.ID{}, Property{}, false, err
	}
	return databaseID, property, true, nil
}

// relationsCheck checks the config of a new or changed relation or rollup property of databaseID before it is
// written: a relation needs read access to its target (two-way needs an unlocked target), a rollup a relation of
// this database and a target property it can read one level deep.
func relationsCheck(ctx context.Context, tx *sql.Tx, scope ComputeScope, databaseID id.ID, properties []Property,
	property *Property) error {
	switch property.Kind.Type {
	case TypeRelation:
		config := property.Kind.Relation
		target, err := open(ctx, tx, scope.WorkspaceID, config.DatabaseID, scope.ActorID)
		if err != nil {
			return fieldError("config.database_id")
		}
		if config.TwoWay != nil && *config.TwoWay && config.SyncedPropertyID == nil {
			return unlocked(target)
		}
		return nil
	case TypeRollup:
		return rollupsCheck(ctx, tx, databaseID, properties, &property.Kind.Rollup)
	}
	return nil
}

// syncPair runs after a relation property is inserted or its config changed: it creates the synced property when
// two_way turned on, deletes it when it turned off, and stores the config in its stored shape. previous is the
// config before a change. It returns the stored kind.
func syncPair(ctx context.Context, tx *sql.Tx, scope ComputeScope, databaseID id.ID, databaseTitle string,
	property Property, previous *RelationConfig, requestID string, now timestamp.Millis) (PropertyKind, error) {
	if property.Kind.Type != TypeRelation {
		return property.Kind, nil
	}
	config := property.Kind.Relation
	stored := config.stored()
	if previous != nil {
		if !previous.Primary && previous.DatabaseID != config.DatabaseID {
			return PropertyKind{}, fieldError("config.database_id")
		}
		if previous.DatabaseID != config.DatabaseID {
			// A new target: the old links and the old pair go.
			if err := dropPropertyLinks(ctx, tx, property.ID, *previous); err != nil {
				return PropertyKind{}, err
			}
			if previous.SyncedPropertyID != nil {
				if err := deleteSynced(ctx, tx, scope, *previous.SyncedPropertyID, requestID, now); err != nil {
					return PropertyKind{}, err
				}
			}
			stored.SyncedPropertyID = nil
			stored.Primary = true
		} else {
			stored.SyncedPropertyID = previous.SyncedPropertyID
			stored.Primary = previous.Primary
		}
	}
	switch {
	case config.TwoWay != nil && *config.TwoWay && stored.SyncedPropertyID == nil:
		synced, err := createSynced(ctx, tx, scope, databaseID, databaseTitle, property.ID, config.DatabaseID,
			requestID, now)
		if err != nil {
			return PropertyKind{}, err
		}
		stored.SyncedPropertyID = &synced
		stored.Primary = true
	case config.TwoWay != nil && !*config.TwoWay && stored.SyncedPropertyID != nil:
		// The pair is switched off on its primary side.
		if !stored.Primary {
			return PropertyKind{}, fieldError("config.two_way")
		}
		if err := deleteSynced(ctx, tx, scope, *stored.SyncedPropertyID, requestID, now); err != nil {
			return PropertyKind{}, err
		}
		stored.SyncedPropertyID = nil
	}
	kind := PropertyKind{Type: TypeRelation, Relation: stored}
	if _, err := tx.ExecContext(ctx, "UPDATE database_properties SET config_json = $1 WHERE id = $2",
		kind.ConfigText(), property.ID); err != nil {
		return PropertyKind{}, err
	}
	return kind, nil
}

// createSynced creates the synced property of primaryID in target (named after the source database, made
// unique), with a column in each of the target's views. It returns its id.
func createSynced(ctx context.Context, tx *sql.Tx, scope ComputeScope, source id.ID, sourceTitle string,
	primaryID, target id.ID, requestID string, now timestamp.Millis) (id.ID, error) {
	properties, err := propertiesInTx(ctx, tx, target)
	if err != nil {
		return id.ID{}, err
	}
	if len(properties) >= MaxProperties {
		return id.ID{}, ErrPropertyLimit
	}
	base := "Related"
	if title := strings.TrimSpace(sourceTitle); title != "" {
		base = takeChars(title, MaxNameChars-8)
	}
	taken := map[string]bool{}
	for _, property := range properties {
		taken[strings.ToLower(property.Name)] = true
	}
	name := base
	for n := 2; taken[strings.ToLower(name)]; n++ {
		name = fmt.Sprintf("%s %d", base, n)
	}
	primary := primaryID
	synced := Property{ID: id.New(), Name: name, Kind: PropertyKind{Type: TypeRelation, Relation: RelationConfig{
		DatabaseID: source, Limit: RelationNone, SyncedPropertyID: &primary, Primary: false}},
		Position: int64(len(properties))}
	if err := insertProperty(ctx, tx, scope.WorkspaceID, target, synced, now); err != nil {
		return id.ID{}, err
	}
	properties = append(properties, synced)
	if err := renumberRows(ctx, tx, "database_properties", propertiesIDs(properties)); err != nil {
		return id.ID{}, err
	}
	views, err := rawViews(ctx, tx, target, allViews)
	if err != nil {
		return id.ID{}, err
	}
	for _, view := range views {
		view.Config.Columns = append(view.Config.Columns, synced.column())
		if err := writeViewConfig(ctx, tx, view.ID, view.Config, now); err != nil {
			return id.ID{}, err
		}
	}
	if target != source {
		if err := recordWith(ctx, tx, scope.WorkspaceID, scope.ActorID, "database.property_created", target,
			map[string]any{}, requestID, now); err != nil {
			return id.ID{}, err
		}
	}
	return synced.ID, nil
}

// deleteSynced deletes the synced property synced (its links stay under the primary).
func deleteSynced(ctx context.Context, tx *sql.Tx, scope ComputeScope, synced id.ID, requestID string,
	now timestamp.Millis) error {
	target, _, found, err := propertyByID(ctx, tx, synced)
	if err != nil || !found {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM database_properties WHERE id = $1", synced); err != nil {
		return err
	}
	properties, err := propertiesInTx(ctx, tx, target)
	if err != nil {
		return err
	}
	if err := renumberRows(ctx, tx, "database_properties", propertiesIDs(properties)); err != nil {
		return err
	}
	views, err := rawViews(ctx, tx, target, allViews)
	if err != nil {
		return err
	}
	for _, view := range views {
		before, err := marshalText(view.Config)
		if err != nil {
			return err
		}
		view.Config.repair(view.Type, properties)
		after, err := marshalText(view.Config)
		if err != nil {
			return err
		}
		if after != before {
			if err := writeViewConfig(ctx, tx, view.ID, view.Config, now); err != nil {
				return err
			}
		}
	}
	return recordWith(ctx, tx, scope.WorkspaceID, scope.ActorID, "database.property_deleted", target,
		map[string]any{}, requestID, now)
}

// unpair makes propertyID (the other side of a pair) one-way and primary; with linksFrom, the links of that
// primary property move to it first (swapped).
func unpair(ctx context.Context, tx *sql.Tx, propertyID id.ID, linksFrom *id.ID) error {
	_, property, found, err := propertyByID(ctx, tx, propertyID)
	if err != nil || !found || property.Kind.Type != TypeRelation {
		return err
	}
	if linksFrom != nil {
		if _, err := tx.ExecContext(ctx, "INSERT INTO page_relations (property_id, page_id, related_page_id, "+
			"workspace_id, position, created_at) SELECT $1, related_page_id, page_id, workspace_id, created_at, "+
			"created_at FROM page_relations WHERE property_id = $2 "+
			"ON CONFLICT (property_id, page_id, related_page_id) DO NOTHING", propertyID, *linksFrom); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM page_relations WHERE property_id = $1", *linksFrom); err != nil {
			return err
		}
	}
	config := property.Kind.Relation
	config.SyncedPropertyID, config.Primary = nil, true
	kind := PropertyKind{Type: TypeRelation, Relation: config}
	_, err = tx.ExecContext(ctx, "UPDATE database_properties SET config_json = $1 WHERE id = $2", kind.ConfigText(),
		propertyID)
	return err
}

// dropPropertyLinks deletes the links that propertyID stores (a primary property; a synced one stores none).
func dropPropertyLinks(ctx context.Context, tx *sql.Tx, propertyID id.ID, config RelationConfig) error {
	if !config.Primary {
		return nil
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM page_relations WHERE property_id = $1", propertyID)
	return err
}

// detach runs before a relation property is deleted, or changes to another type (which clears its values): a
// primary with a synced property hands its links to it (the synced property becomes primary, spec 11.3) on
// delete, and drops them on a type change; a synced property leaves the primary one-way with its links.
func detach(ctx context.Context, tx *sql.Tx, property Property, deleting bool) error {
	if property.Kind.Type != TypeRelation {
		return nil
	}
	config := property.Kind.Relation
	switch {
	case config.Primary && config.SyncedPropertyID != nil && deleting:
		return unpair(ctx, tx, *config.SyncedPropertyID, &property.ID)
	case config.Primary && config.SyncedPropertyID != nil:
		if err := dropPropertyLinks(ctx, tx, property.ID, config); err != nil {
			return err
		}
		return unpair(ctx, tx, *config.SyncedPropertyID, nil)
	case config.Primary:
		return dropPropertyLinks(ctx, tx, property.ID, config)
	case config.SyncedPropertyID != nil:
		return unpair(ctx, tx, *config.SyncedPropertyID, nil)
	}
	return nil
}

// DropRowLinks: a row left its database (spec 11.3, item 8): its links go on both sides.
func DropRowLinks(ctx context.Context, tx *sql.Tx, pageID id.ID) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM page_relations WHERE page_id = $1 OR related_page_id = $2", pageID,
		pageID)
	return err
}

// copiedKind is the kind of a copied property in a duplicated database: relations keep their target and become
// one-way (spec 11.3), rollups follow the copied relation.
func copiedKind(kind PropertyKind, ids map[id.ID]id.ID) PropertyKind {
	switch kind.Type {
	case TypeRelation:
		config := kind.Relation.stored()
		config.SyncedPropertyID, config.Primary = nil, true
		kind.Relation = config
	case TypeRollup:
		if copy, ok := ids[kind.Rollup.RelationPropertyID]; ok {
			kind.Rollup.RelationPropertyID = copy
		}
	}
	return kind
}

// copyLinks copies the links of copied relation properties (ids: old property id → new) for the copied rows
// (pages: old page id → new). Each copy stores its links itself (one-way).
func copyLinks(ctx context.Context, tx *sql.Tx, workspaceID id.ID, properties []Property, ids map[id.ID]id.ID,
	pages map[id.ID]id.ID, now timestamp.Millis) error {
	originals := make([]string, 0, len(pages))
	for original := range pages {
		originals = append(originals, original.String())
	}
	slices.Sort(originals)
	for _, property := range properties {
		if property.Kind.Type != TypeRelation {
			continue
		}
		side, ok := property.Kind.Relation.side(property.ID)
		copy, copied := ids[property.ID]
		if !ok || !copied {
			continue
		}
		type link struct {
			row, page string
			position  int64
		}
		// Only the links of the copied pages: a batch of a large copy reads its own.
		var list []link
		for chunk := range slices.Chunk(originals, rowIDBatch) {
			query := db.NewSqlBuilder("SELECT " + side.mine + " AS row_id, " + side.other + " AS page_id, position " +
				"FROM page_relations WHERE property_id = ").PushBind(side.key).Push(" AND " + side.mine + " IN (")
			ids := query.Separated(", ")
			for _, original := range chunk {
				ids.PushBind(original)
			}
			query.Push(")")
			if err := each(ctx, tx, query.SQL(), query.Args(), func(rows *sql.Rows) error {
				var item link
				if err := rows.Scan(&item.row, &item.page, &item.position); err != nil {
					return err
				}
				list = append(list, item)
				return nil
			}); err != nil {
				return err
			}
		}
		for _, item := range list {
			rowID, err := parseID(item.row)
			if err != nil {
				return err
			}
			row, ok := pages[rowID]
			if !ok {
				continue
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO page_relations (property_id, page_id, related_page_id, "+
				"workspace_id, position, created_at) VALUES ($1, $2, $3, $4, $5, $6) "+
				"ON CONFLICT (property_id, page_id, related_page_id) DO NOTHING", copy, row, item.page, workspaceID,
				item.position, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// notifyDependents runs after a value write in databaseID: one realtime event for every other database whose
// relations target it (their cells, rollups and related titles read its rows).
func notifyDependents(ctx context.Context, tx *sql.Tx, workspaceID, actorID, databaseID id.ID, requestID string,
	now timestamp.Millis) error {
	needle := "%\"database_id\":\"" + databaseID.String() + "\"%"
	dependents, err := strings1(ctx, tx, "SELECT DISTINCT database_id FROM database_properties "+
		"WHERE workspace_id = $1 AND type = 'relation' AND config_json LIKE $2 AND database_id <> $3", workspaceID,
		needle, databaseID)
	if err != nil {
		return err
	}
	for _, dependent := range dependents {
		dependentID, err := parseID(dependent)
		if err != nil {
			return err
		}
		if err := recordWith(ctx, tx, workspaceID, actorID, "database.related_changed", dependentID,
			map[string]any{"database_id": databaseID.String()}, requestID, now); err != nil {
			return err
		}
	}
	return nil
}

// relationTitles is the titles of related pages of one relation cell, for exports: visible pages only.
func relationTitles(value any, related map[string]RelatedPage) string {
	list, ok := value.([]any)
	if !ok {
		return ""
	}
	var titles []string
	for _, item := range list {
		if text, ok := item.(string); ok {
			if page, ok := related[text]; ok {
				titles = append(titles, page.Title)
			}
		}
	}
	return strings.Join(titles, ", ")
}
