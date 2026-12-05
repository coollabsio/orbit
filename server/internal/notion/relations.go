package notion

import (
	"bytes"
	"context"
	"strings"

	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Notion relations and rollups that stay live (spec P3 11.9). The plan makes every Notion
// relation a text property of related titles and every rollup static values (database.go). While pass 1 creates
// the databases and rows, RelationPlan keeps each relation's schema and each row's linked Notion pages; after
// pass 1, RelationPlan.Apply turns relations whose target database came with the import into Orbit relations
// (`dual_property` becomes a two-way pair, `single_property` one-way), and then rollups over them into Orbit
// rollups. Links to pages outside the import stay as text in "<name> (titles)". Rows created by an earlier,
// interrupted run of the same import keep their text.

type notionRelation struct {
	database id.ID
	notionID string
	name     string
	// Normalized Notion data source and database ids of the target ("" when absent).
	targetSource   string
	targetDatabase string
	// synced is the other property of a `dual_property` pair, in the target; nil for a one-way relation.
	synced *string
}

type notionRollup struct {
	database id.ID
	notionID string
	relation string
	target   string
	function string
}

// Converted is what RelationPlan.Apply made live, so the report stops counting it as lossy.
type Converted struct {
	// RelationTitles counts planned title-text properties that went: every link of the side was inside.
	RelationTitles uint32
	// RollupValues counts rollups that compute again instead of keeping static values.
	RollupValues uint32
}

// relationKey is a relation property (planned id) of a database.
type relationKey struct {
	database id.ID
	property id.ID
}

// rowLinks is a row with its linked Notion page ids (normalized).
type rowLinks struct {
	row   id.ID
	pages []string
}

// RelationPlan collects the relations and rollups of the imported data sources. The zero value is ready to use.
type RelationPlan struct {
	relations []notionRelation
	rollups   []notionRollup
	links     map[relationKey][]rowLinks
}

func normalizedAt(value any, key string) string {
	raw, ok := StrAt(value, key)
	if !ok {
		return ""
	}
	normalized, _ := NormalizeID(raw)
	return normalized
}

// AddSchema keeps the relation and rollup schema of the data source that became database.
func (p *RelationPlan) AddSchema(database id.ID, source *Source) {
	for _, name := range SortedKeys(source.DataSource.Properties) {
		schema := source.DataSource.Properties[name]
		notionID, ok := StrAt(schema, "id")
		if !ok {
			continue
		}
		switch kind, _ := StrAt(schema, "type"); kind {
		case "relation":
			config, _ := jsonField(schema, "relation")
			relation := notionRelation{database: database, notionID: notionID, name: name,
				targetSource: normalizedAt(config, "data_source_id"), targetDatabase: normalizedAt(config, "database_id")}
			if kind, _ := StrAt(config, "type"); kind == "dual_property" {
				dual, _ := jsonField(config, "dual_property")
				if synced, ok := StrAt(dual, "synced_property_id"); ok {
					relation.synced = &synced
				}
			}
			p.relations = append(p.relations, relation)
		case "rollup":
			config, _ := jsonField(schema, "rollup")
			relation, okRelation := StrAt(config, "relation_property_id")
			target, okTarget := StrAt(config, "rollup_property_id")
			function, okFunction := StrAt(config, "function")
			if okRelation && okTarget && okFunction {
				p.rollups = append(p.rollups, notionRollup{database: database, notionID: notionID,
					relation: relation, target: target, function: function})
			}
		}
	}
}

// AddRow keeps the linked pages of a row (rowID in database), after its relation lists were read in full.
func (p *RelationPlan) AddRow(database, rowID id.ID, row *NotionPage) {
	for _, name := range SortedKeys(row.Properties) {
		value := row.Properties[name]
		if kind, ok := StrAt(value, "type"); !ok || kind != "relation" {
			continue
		}
		notionID, ok := StrAt(value, "id")
		if !ok {
			continue
		}
		pages := []string{}
		related, _ := jsonArray(value, "relation")
		for _, page := range related {
			if raw, ok := StrAt(page, "id"); ok {
				if normalized, ok := NormalizeID(raw); ok {
					pages = append(pages, normalized)
				}
			}
		}
		if p.links == nil {
			p.links = map[relationKey][]rowLinks{}
		}
		key := relationKey{database, PropertyID(database, notionID)}
		p.links[key] = append(p.links[key], rowLinks{row: rowID, pages: pages})
	}
}

// Apply converts what can stay live. pages: normalized Notion id → Orbit page id of every page the import created
// (databases by data source and database id); rows: normalized Notion id of every created row → its Orbit
// database; titles: Notion titles for links outside the import. A link is inside when it names a row of the
// relation's target.
func (p *RelationPlan) Apply(ctx context.Context, store *databases.Store, workspaceID, actorID id.ID,
	pages map[string]id.ID, rows map[string]id.ID, titles map[string]string, requestID string) (Converted, error) {
	var converted Converted
	targetOf := func(relation *notionRelation) (id.ID, bool) {
		if relation.targetSource != "" {
			if target, ok := pages[relation.targetSource]; ok {
				return target, true
			}
		}
		if relation.targetDatabase != "" {
			if target, ok := pages[relation.targetDatabase]; ok {
				return target, true
			}
		}
		return id.ID{}, false
	}
	key := func(relation *notionRelation) id.ID { return PropertyID(relation.database, relation.notionID) }
	inside := func(page string, target id.ID) bool {
		database, ok := rows[page]
		return ok && database == target
	}
	side := func(relation *notionRelation, linked []rowLinks, target id.ID) databases.ImportedSide {
		outside := make([]databases.OutsideTitles, len(linked))
		for i, row := range linked {
			var names []string
			for _, page := range row.pages {
				if inside(page, target) {
					continue
				}
				title, ok := titles[page]
				if !ok {
					title = "Untitled"
				}
				names = append(names, title)
			}
			outside[i] = databases.OutsideTitles{Row: row.row}
			if len(names) > 0 {
				text := strings.Join(names, ", ")
				outside[i].Text = &text
			}
		}
		return databases.ImportedSide{DatabaseID: relation.database, TextPropertyID: key(relation),
			RelationID: PropertyID(relation.database, relation.notionID+"#relation"), Name: relation.name,
			Outside: outside}
	}
	allInside := func(side *databases.ImportedSide) uint32 {
		for _, row := range side.Outside {
			if row.Text != nil {
				return 0
			}
		}
		return 1
	}
	// Relation property (planned id) → the live relation that replaced it.
	live := map[id.ID]id.ID{}
	for i := range p.relations {
		relation := &p.relations[i]
		target, ok := targetOf(relation)
		if !ok {
			continue
		}
		var partner *notionRelation
		if relation.synced != nil {
			synced := PropertyID(target, *relation.synced)
			for j := range p.relations {
				other := &p.relations[j]
				otherTarget, ok := targetOf(other)
				if other.database == target && key(other) == synced && ok && otherTarget == relation.database &&
					key(other) != key(relation) {
					partner = other
					break
				}
			}
		}
		// A pair is made once, from the side with the smaller property id.
		if partner != nil {
			partnerKey, ownKey := key(partner), key(relation)
			if bytes.Compare(partnerKey[:], ownKey[:]) < 0 {
				continue
			}
		}
		links := p.links[relationKey{relation.database, key(relation)}]
		primary := side(relation, links, target)
		var synced *databases.ImportedSide
		if partner != nil {
			other := side(partner, p.links[relationKey{partner.database, key(partner)}], relation.database)
			synced = &other
		}
		relationLinks := make([]databases.RelationLinks, len(links))
		for j, row := range links {
			ids := []id.ID{}
			for _, page := range row.pages {
				if !inside(page, target) {
					continue
				}
				pageID, ok := pages[page]
				if ok && !containsID(ids, pageID) {
					ids = append(ids, pageID)
				}
			}
			relationLinks[j] = databases.RelationLinks{Row: row.row, Pages: ids}
		}
		titlesGone := allInside(&primary)
		if synced != nil {
			titlesGone += allInside(synced)
		}
		made, err := store.ImportRelation(ctx, workspaceID, actorID, databases.ImportedRelation{Primary: primary,
			Synced: synced, TargetID: target, Links: relationLinks}, requestID, timestamp.Now())
		if err != nil {
			return converted, err
		}
		if made {
			converted.RelationTitles += titlesGone
		}
		live[key(relation)] = primary.RelationID
		if synced != nil {
			live[synced.TextPropertyID] = synced.RelationID
		}
	}
	for _, rollup := range p.rollups {
		relationPropertyID := PropertyID(rollup.database, rollup.relation)
		var relation *notionRelation
		for i := range p.relations {
			if p.relations[i].database == rollup.database && key(&p.relations[i]) == relationPropertyID {
				relation = &p.relations[i]
				break
			}
		}
		if relation == nil {
			continue
		}
		relationID, ok := live[key(relation)]
		if !ok {
			continue
		}
		target, ok := targetOf(relation)
		if !ok {
			continue
		}
		function, ok := rollupFunction(rollup.function)
		if !ok {
			continue
		}
		targetProperty := PropertyID(target, rollup.target)
		if replaced, ok := live[targetProperty]; ok {
			targetProperty = replaced
		}
		made, err := store.ImportRollup(ctx, workspaceID, actorID, databases.ImportedRollup{
			DatabaseID:       rollup.database,
			StaticPropertyID: PropertyID(rollup.database, rollup.notionID),
			RollupID:         PropertyID(rollup.database, rollup.notionID+"#rollup"),
			Config: databases.RollupConfig{RelationPropertyID: relationID, TargetPropertyID: targetProperty,
				Function: function},
		}, requestID, timestamp.Now())
		if err != nil {
			return converted, err
		}
		if made {
			converted.RollupValues++
		}
	}
	return converted, nil
}

func containsID(list []id.ID, value id.ID) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// rollupFunction maps Notion's rollup function names (API `rollup.function`); the per-group ones have no match.
func rollupFunction(name string) (databases.RollupFunction, bool) {
	switch name {
	case "show_original", "show_unique", "count_values", "percent_empty", "percent_not_empty", "sum", "average",
		"median", "min", "max", "range", "earliest_date", "latest_date", "date_range", "checked", "unchecked",
		"percent_checked", "percent_unchecked":
		return databases.RollupFunction(name), true
	case "count", "count_all":
		return "count_all", true
	case "unique", "count_unique_values":
		return "count_unique", true
	case "empty", "count_empty":
		return "count_empty", true
	case "not_empty", "count_not_empty":
		return "count_not_empty", true
	}
	return "", false
}
