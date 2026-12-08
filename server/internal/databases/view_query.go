package databases

// Keyset pages of a database view (spec 2026-11-24 "database rows at scale", 3 and 3.1): the view's filter,
// search and sorts run in memory (query.go), and a cursor holds the sort keys of the last row it returned, so rows
// edited between pages do not shift the others. MCP and the token API page their queries with the same cursor.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

const (
	maxViewQueryRows     = 200
	defaultViewQueryRows = 100
	maxCursorChars       = 8_192
	maxSearchChars       = 200
	maxRangeDays         = 3_700
)

// ErrInvalidCursor: the cursor does not decode, or was made for another query (400 invalid_cursor).
var ErrInvalidCursor = errors.New("the database query cursor is invalid")

// ViewQuery is what a client pages through: a view, an unsaved config, both, or neither (all rows in manual
// order).
type ViewQuery struct {
	// A view of the database, or of Link when it is set.
	ViewID *id.ID
	// Replaces the view's saved config for this request.
	Config *ViewConfig
	// Keeps the rows whose title or a shown property contains it, ignoring case.
	Search string
	// Only the rows of one board column, or of one lane of it.
	Group *BoardPick
	// Calendar and timeline: only the rows that cover a day of the range.
	Range *DayRange
	// Calendar and timeline: only the rows that the view cannot place.
	Undated bool
	Cursor  *string
	Limit   *int
	// A linked view block of the database.
	Link *id.ID
}

// BoardPick is one column of a board view (Key: an option id, a user id, or nil for "No <property>"), and with
// InLane one lane of it (Lane nil: the "No <property>" lane).
type BoardPick struct {
	Key    *string
	InLane bool
	Lane   *string
}

// DayRange is local days of the request's time zone (YYYY-MM-DD), both included.
type DayRange struct {
	From, To string
}

// TimelineBounds is the first and the last day of a timeline's bars.
type TimelineBounds struct {
	// The earliest start day of a bar (YYYY-MM-DD).
	Start string `json:"start"`
	// The latest end day of a bar.
	End string `json:"end"`
}

// BoardGroupCount is a column of a board, in board order.
type BoardGroupCount struct {
	// An option id, a user id, or null for "No <property>".
	Key *string `json:"key"`
	// Rows of the column that match the filter and the search; a row with several values counts in each of their
	// columns.
	Count uint64 `json:"count"`
	// Listed under "Hidden groups".
	Hidden bool `json:"hidden"`
}

// BoardLaneCount is a lane of a board, in lane order, with the board's columns holding only its rows.
type BoardLaneCount struct {
	// An option id, a user id, "true" or "false" for a checkbox, or null for "No <property>".
	Key     *string           `json:"key"`
	Count   uint64            `json:"count"`
	Hidden  bool              `json:"hidden"`
	Columns []BoardLaneColumn `json:"columns"`
}

type BoardLaneColumn struct {
	Key   *string `json:"key"`
	Count uint64  `json:"count"`
}

// RowPage is one page of the rows of a view.
type RowPage struct {
	Rows []DatabaseRow `json:"rows"`
	// Send it as cursor with the same query for the next page; null on the last page.
	NextCursor *string `json:"next_cursor"`
	// Rows that match the filter and the search (and group, when it is set).
	Total uint64 `json:"total"`
	// Board with a group property, on a request without cursor and group: its columns in board order, hidden
	// ones included (hide_empty_groups leaves out the empty ones).
	Groups []BoardGroupCount `json:"groups,omitzero"`
	// As Groups, for a board with lanes (sub_group_by).
	Lanes []BoardLaneCount `json:"lanes,omitzero"`
	// The footer of each of the config's calculations (by property id), over every row that matches the filter,
	// the search and group, on a request without cursor.
	Calculations map[string]CalculationResult `json:"calculations,omitempty"`
	// Timeline, on a request without cursor: the first start day and the last end day of the bars of the rows
	// that match the filter and the search, whatever range and undated ask (absent when no row has a bar).
	Bounds *TimelineBounds `json:"bounds,omitempty"`
	// The pages that a relation value of Rows links to, by page id.
	RelatedPages map[string]RelatedPage `json:"related_pages"`
}

// cursor is a page's cursor: the hash of its query and the key of the last row it returned.
type cursor struct {
	V string `json:"v"`
	K RowKey `json:"k"`
}

// queryHash is what a cursor was made for: a hash of the resolved query (sha256 of the JSON text with sorted
// keys, the first 8 bytes as hex). extra holds the other parts of a view query (search, group, window), nil
// for MCP and the token API. The hash covers the type of each sorted property (with a formula's result type and
// a rollup's function), so a cursor made before a sorted property changes type does not compare keys of
// another kind.
func queryHash(filter FilterGroup, sorts []ViewSort, properties []Property, viewID, linkID *id.ID, tz string,
	extra any) string {
	idText := func(value *id.ID) any {
		if value == nil {
			return nil
		}
		return value.String()
	}
	byID := propertiesByID(properties)
	sortTypes := make([]any, len(sorts))
	for i, sort := range sorts {
		if property, ok := byID[sort.PropertyID]; ok {
			sortTypes[i] = []any{property.Kind.Type, property.Kind.Formula.ResultType.String(),
				property.Kind.Rollup.Function}
		}
	}
	text, _ := jsonx.Marshal(toValue(map[string]any{"filter": filter, "sorts": nonNil(sorts),
		"sort_types": sortTypes, "view_id": idText(viewID), "link_id": idText(linkID), "tz": tz, "extra": extra}))
	digest := sha256.Sum256(text)
	return hex.EncodeToString(digest[:8])
}

func encodeCursor(hash string, key RowKey) (string, error) {
	text, err := json.Marshal(cursor{V: hash, K: key})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(text), nil
}

// decodeCursor is the row a cursor continues after; ErrInvalidCursor when it does not decode or was made for
// another query.
func decodeCursor(text *string, hash string) (*RowKey, error) {
	if text == nil {
		return nil, nil
	}
	if len(*text) > maxCursorChars {
		return nil, ErrInvalidCursor
	}
	raw, err := base64.RawURLEncoding.DecodeString(*text)
	if err != nil {
		return nil, ErrInvalidCursor
	}
	var decoded cursor
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.V != hash {
		return nil, ErrInvalidCursor
	}
	return &decoded.K, nil
}

// loadedRows is every live row of a database with its computed values, for the engines that filter and sort in
// memory.
type loadedRows struct {
	properties []Property
	// The database's own views, or the link's.
	views []DatabaseView
	rows  []DatabaseRow
	// Every page that a relation value of rows links to, by page id.
	related map[string]RelatedPage
}

// loadRows reads a database the caller can see (through link when set) with every live row: a full load.
func (s *Store) loadRows(ctx context.Context, scope ComputeScope, databaseID id.ID, link *id.ID) (loadedRows,
	error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return loadedRows{}, err
	}
	defer tx.Rollback()
	if _, err := open(ctx, tx, scope.WorkspaceID, databaseID, scope.ActorID); err != nil {
		return loadedRows{}, err
	}
	set := ownViews
	if link != nil {
		if _, err := requireLink(ctx, tx, databaseID, *link); err != nil {
			return loadedRows{}, err
		}
		set = linkViews(*link)
	}
	var out loadedRows
	if out.properties, err = propertiesInTx(ctx, tx, databaseID); err != nil {
		return loadedRows{}, err
	}
	if out.views, err = viewsInTx(ctx, tx, databaseID, set, out.properties); err != nil {
		return loadedRows{}, err
	}
	if out.rows, err = rowsInTx(ctx, tx, databaseID, nil); err != nil {
		return loadedRows{}, err
	}
	computed, err := computedFill(ctx, tx, scope, databaseID, out.properties, out.rows)
	if err != nil {
		return loadedRows{}, err
	}
	out.related = computed.RelatedPages
	return out, tx.Rollback()
}

// queryContext is who reads the rows, for the filters and sorts of a query.
func queryContext(n *names, location *time.Location, related map[string]RelatedPage) *QueryContext {
	ctx := &QueryContext{UserID: n.actorID, Now: time.Now(), Location: location,
		Members: make(map[id.ID]string, len(n.members)), Related: make(map[string]string, len(related))}
	for _, m := range n.members {
		ctx.Members[m.id] = m.name
	}
	for pageID, page := range related {
		ctx.Related[pageID] = page.Title
	}
	return ctx
}

// QueryView is one page of the rows of a view, filtered, searched and sorted in memory.
func (s *Store) QueryView(ctx context.Context, scope ComputeScope, databaseID id.ID, input ViewQuery) (RowPage,
	error) {
	limit := defaultViewQueryRows
	if input.Limit != nil {
		limit = *input.Limit
	}
	if limit < 1 || limit > maxViewQueryRows {
		return RowPage{}, fieldError("limit")
	}
	if utf8.RuneCountInString(input.Search) > maxSearchChars {
		return RowPage{}, fieldError("search")
	}
	location, ok := queryZone(scope.TZ)
	if !ok {
		return RowPage{}, fieldError("tz")
	}
	var days *daySpan
	if input.Range != nil {
		span, err := parseDayRange(*input.Range)
		if err != nil {
			return RowPage{}, err
		}
		days = &span
		if input.Undated {
			return RowPage{}, fieldError("range")
		}
	}
	loaded, err := s.loadRows(ctx, scope, databaseID, input.Link)
	if err != nil {
		return RowPage{}, err
	}
	members, err := s.members(ctx, scope.WorkspaceID)
	if err != nil {
		return RowPage{}, err
	}
	n := &names{properties: loaded.properties, members: members, actorID: scope.ActorID}
	viewType, config := ViewTable, ViewConfig{}
	if input.ViewID != nil {
		index := slices.IndexFunc(loaded.views, func(view DatabaseView) bool { return view.ID == *input.ViewID })
		if index < 0 {
			return RowPage{}, ErrViewNotFound
		}
		viewType, config = loaded.views[index].Type, loaded.views[index].Config
	}
	if input.Config != nil {
		config = *input.Config
		if err := unsavedConfig(&config, viewType, n.properties); err != nil {
			return RowPage{}, err
		}
	}
	search := newSearch(input.Search, viewType, config, n.properties)
	place := placementOf(viewType, config, n.properties)
	if (days != nil || input.Undated) && place == nil {
		if days != nil {
			return RowPage{}, fieldError("range")
		}
		return RowPage{}, fieldError("undated")
	}
	property := func(propertyID *id.ID) *Property {
		if propertyID == nil {
			return nil
		}
		return findProperty(n.properties, *propertyID)
	}
	var groupBy, laneBy *Property
	if viewType == ViewBoard {
		groupBy = property(config.GroupBy)
	}
	if groupBy != nil {
		laneBy = property(config.SubGroupBy)
	}
	hash := queryHash(config.Filter, config.Sorts, n.properties, input.ViewID, input.Link, scope.TZ,
		viewQueryExtra(search, input.Group, config, place, days))
	after, err := decodeCursor(input.Cursor, hash)
	if err != nil {
		return RowPage{}, err
	}
	qctx := queryContext(n, location, loaded.related)
	rows := filterRows(loaded.rows, n.properties, config.Filter, qctx)
	if search != nil {
		rows = slices.DeleteFunc(rows, func(row DatabaseRow) bool { return !search.matches(&row, qctx) })
	}
	var out RowPage
	if place != nil && place.timeline && after == nil {
		if span, ok := bounds(rows, place, location); ok {
			out.Bounds = &TimelineBounds{Start: span.start.Format(time.DateOnly), End: span.end.Format(time.DateOnly)}
		}
	}
	if days != nil || input.Undated {
		rows = windowRows(rows, place, window{days: days}, location)
	}
	if input.Group != nil {
		if rows, err = pickGroup(rows, *input.Group, groupBy, laneBy); err != nil {
			return RowPage{}, err
		}
	} else if groupBy != nil && after == nil {
		out.Groups, out.Lanes = boardCounts(rows, groupBy, laneBy, config, qctx.Members)
	}
	if after == nil {
		out.Calculations = footer(rows, config, n.properties, location)
	}
	page, err := sortPage(rows, n.properties, config.Sorts, qctx, after, limit)
	if err != nil {
		return RowPage{}, err
	}
	if page.next != nil {
		next, err := encodeCursor(hash, *page.next)
		if err != nil {
			return RowPage{}, err
		}
		out.NextCursor = &next
	}
	if err := galleryFill(ctx, s.db.Pool(), []DatabaseView{{Type: viewType, Config: config}}, page.rows); err != nil {
		return RowPage{}, err
	}
	out.Rows, out.Total = page.rows, uint64(page.total)
	out.RelatedPages = linkedPages(page.rows, n.properties, loaded.related)
	return out, nil
}

// viewQueryExtra is the parts of a view query besides its filter and sorts that a cursor's hash covers.
func viewQueryExtra(search *Search, group *BoardPick, config ViewConfig, place *placement, days *daySpan) any {
	extra := map[string]any{"search": nil, "group": nil, "window": nil}
	if search != nil {
		extra["search"] = search.key()
	}
	if group != nil {
		extra["group"] = []any{group.Key, group.InLane, group.Lane, config.GroupBy, config.SubGroupBy}
	}
	if place != nil {
		var span any
		if days != nil {
			span = []string{days.start.Format(time.DateOnly), days.end.Format(time.DateOnly)}
		}
		extra["window"] = []any{span, place.key()}
	}
	return extra
}

// parseDayRange is the local days of a range: two YYYY-MM-DD days, from not after to, at most 3,700 days apart.
func parseDayRange(r DayRange) (daySpan, error) {
	day := func(text string) (time.Time, bool) {
		point, ok := ParseDatePoint(text)
		if !ok || point.Moment {
			return time.Time{}, false
		}
		parsed, err := time.Parse(time.DateOnly, point.Text)
		return parsed, err == nil
	}
	start, okStart := day(r.From)
	end, okEnd := day(r.To)
	if !okStart || !okEnd || end.Before(start) || end.Sub(start) > maxRangeDays*24*time.Hour {
		return daySpan{}, fieldError("range")
	}
	return daySpan{start: start, end: end}, nil
}

// pickGroup is the rows of one board column (and lane).
func pickGroup(rows []DatabaseRow, pick BoardPick, groupBy, laneBy *Property) ([]DatabaseRow, error) {
	if groupBy == nil {
		return nil, fieldError("group")
	}
	if !boardFits(groupBy, pick.Key) {
		return nil, fieldError("group.key")
	}
	if pick.InLane && (laneBy == nil || !boardFits(laneBy, pick.Lane)) {
		return nil, fieldError("group.lane")
	}
	in := func(groups []*string, key *string) bool {
		return slices.ContainsFunc(groups, func(group *string) bool { return groupKey(group) == groupKey(key) })
	}
	return slices.DeleteFunc(rows, func(row DatabaseRow) bool {
		return !in(groupIDs(&row, groupBy), pick.Key) || pick.InLane && !in(groupIDs(&row, laneBy), pick.Lane)
	}), nil
}

// boardCounts is the column counts of a board, and its lane counts when it has lanes.
func boardCounts(rows []DatabaseRow, groupBy, laneBy *Property, config ViewConfig,
	members map[id.ID]string) ([]BoardGroupCount, []BoardLaneCount) {
	groups := []BoardGroupCount{}
	for _, group := range groupRows(rows, groupBy, config, members) {
		groups = append(groups, BoardGroupCount{Key: group.key, Count: uint64(len(group.rows)), Hidden: group.hidden})
	}
	if laneBy == nil {
		return groups, nil
	}
	lanes := []BoardLaneCount{}
	for _, lane := range laneRows(rows, groupBy, laneBy, config, members) {
		columns := make([]BoardLaneColumn, len(lane.columns))
		for i, column := range lane.columns {
			columns[i] = BoardLaneColumn{Key: column.key, Count: uint64(len(column.rows))}
		}
		lanes = append(lanes, BoardLaneCount{Key: lane.group.key, Count: uint64(len(lane.group.rows)),
			Hidden: lane.group.hidden, Columns: columns})
	}
	return groups, lanes
}

// footer is the result of each calculation of config whose property exists and fits it; nil when none does.
func footer(rows []DatabaseRow, config ViewConfig, properties []Property,
	location *time.Location) map[string]CalculationResult {
	var out map[string]CalculationResult
	for propertyID, function := range config.Calculations {
		property := findProperty(properties, propertyID)
		if property == nil || !function.fits(filterType(property.Kind)) {
			continue
		}
		if out == nil {
			out = map[string]CalculationResult{}
		}
		out[propertyID.String()] = calculationResult(rows, property, function, location)
	}
	return out
}

// linkedPages is the related pages that a relation value of rows links to.
func linkedPages(rows []DatabaseRow, properties []Property, related map[string]RelatedPage) map[string]RelatedPage {
	out := map[string]RelatedPage{}
	for _, property := range properties {
		if property.Kind.Type != TypeRelation {
			continue
		}
		for _, row := range rows {
			items, _ := row.Values[property.ID.String()].([]any)
			for _, item := range items {
				if pageID, ok := item.(string); ok {
					if page, ok := related[pageID]; ok {
						out[pageID] = page
					}
				}
			}
		}
	}
	return out
}

// unsavedConfig checks a view config the client holds but has not saved: what names a deleted property or no
// longer fits its type is dropped, as on a saved view's read, and the limits of a saved view apply.
func unsavedConfig(config *ViewConfig, viewType ViewType, properties []Property) error {
	config.repair(viewType, properties)
	config.dropUnfitRules(properties)
	if len(config.Sorts) > MaxSorts {
		return fieldError("config.sorts")
	}
	types := make(map[id.ID]PropertyType, len(properties))
	for _, property := range properties {
		types[property.ID] = filterType(property.Kind)
	}
	rules := 0
	return config.Filter.check("config.filter", 1, types, &rules)
}
