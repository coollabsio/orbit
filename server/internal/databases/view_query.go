package databases

// Keyset pages of a database view (spec 2026-11-24 "database rows at scale", 3, 3.1 and 9.18): the view's filter,
// search and sorts run in SQL when the planner finds an exact form for every term (planner.go, sql_query.go), else
// in memory (query.go). A cursor holds the sort keys of the last row it returned, so rows edited between pages do
// not shift the others. MCP and the token API page their queries with the same cursor.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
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
	// The engine that answered (engineSQL or engineMemory), and the term that kept it in memory, for tests.
	engine  string
	blocker *Blocker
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

// openQuery checks that the caller can read the database (through link when set) and reads its properties and
// views (the link's views through a link), in the query's read transaction.
func openQuery(ctx context.Context, tx *sql.Tx, scope ComputeScope, databaseID id.ID, link *id.ID) ([]Property,
	[]DatabaseView, error) {
	if _, err := open(ctx, tx, scope.WorkspaceID, databaseID, scope.ActorID); err != nil {
		return nil, nil, err
	}
	set := ownViews
	if link != nil {
		if _, err := requireLink(ctx, tx, databaseID, *link); err != nil {
			return nil, nil, err
		}
		set = linkViews(*link)
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return nil, nil, err
	}
	views, err := viewsInTx(ctx, tx, databaseID, set, properties)
	return properties, views, err
}

// loadRows is every live row of the database with its computed values (a full load), for the memory engine,
// and the pages their relation values link to.
func loadRows(ctx context.Context, tx *sql.Tx, scope ComputeScope, databaseID id.ID,
	properties []Property) ([]DatabaseRow, map[string]RelatedPage, error) {
	rows, err := rowsInTx(ctx, tx, databaseID, nil)
	if err != nil {
		return nil, nil, err
	}
	computed, err := computedFill(ctx, tx, scope, databaseID, properties, rows)
	return rows, computed.RelatedPages, err
}

// queryContext is who reads the rows, for the filters and sorts of a query.
func queryContext(n *names, now time.Time, location *time.Location,
	related map[string]RelatedPage) *QueryContext {
	ctx := &QueryContext{UserID: n.actorID, Now: now, Location: location,
		Members: make(map[id.ID]string, len(n.members)), Related: make(map[string]string, len(related))}
	for _, m := range n.members {
		ctx.Members[m.id] = m.name
	}
	for pageID, page := range related {
		ctx.Related[pageID] = page.Title
	}
	return ctx
}

// QueryView is one page of the rows of a view, filtered, searched and sorted by the SQL engine when the plan
// allows it, else in memory.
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
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return RowPage{}, err
	}
	defer tx.Rollback()
	properties, views, err := openQuery(ctx, tx, scope, databaseID, input.Link)
	if err != nil {
		return RowPage{}, err
	}
	members, err := s.members(ctx, scope.WorkspaceID)
	if err != nil {
		return RowPage{}, err
	}
	n := &names{properties: properties, members: members, actorID: scope.ActorID}
	viewType, config := ViewTable, ViewConfig{}
	if input.ViewID != nil {
		index := slices.IndexFunc(views, func(view DatabaseView) bool { return view.ID == *input.ViewID })
		if index < 0 {
			return RowPage{}, ErrViewNotFound
		}
		viewType, config = views[index].Type, views[index].Config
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
	if input.Group != nil {
		if err := checkPick(*input.Group, groupBy, laneBy); err != nil {
			return RowPage{}, err
		}
	}
	result, err := s.runQuery(ctx, tx, scope, databaseID, n, location, rowQuery{
		filter: config.Filter, sorts: config.Sorts, search: search, columns: groupBy, lanes: laneBy, config: config,
		pick: input.Group, place: place, days: days, undated: input.Undated,
		calcs: footerCalcs(config, n.properties), cursor: input.Cursor, limit: limit,
		hash: func(engine string) string {
			return queryHash(config.Filter, config.Sorts, n.properties, input.ViewID, input.Link, scope.TZ,
				viewQueryExtra(search, input.Group, config, place, days, engine))
		},
	})
	if err != nil {
		return RowPage{}, err
	}
	if err := galleryFill(ctx, tx, []DatabaseView{{Type: viewType, Config: config}}, result.rows); err != nil {
		return RowPage{}, err
	}
	if err := tx.Rollback(); err != nil {
		return RowPage{}, err
	}
	s.queueStale(ctx, result.stale)
	return RowPage{Rows: result.rows, NextCursor: result.next, Total: uint64(result.total), Groups: result.groups,
		Lanes: result.lanes, Calculations: result.calculations, Bounds: result.bounds,
		RelatedPages: linkedPages(result.rows, n.properties, result.related), engine: result.engine,
		blocker: result.blocker}, nil
}

// Engines of a query.
const (
	engineSQL    = "sql"
	engineMemory = "memory"
)

// rowQuery is a resolved query of QueryView or AgentQuery.
type rowQuery struct {
	filter FilterGroup
	sorts  []ViewSort
	search *Search
	// A board's column and lane properties, its config (group order, hidden groups), and one column to read.
	columns, lanes *Property
	config         ViewConfig
	pick           *BoardPick
	// A calendar or a timeline: the range or undated.
	place   *placement
	days    *daySpan
	undated bool
	calcs   []footerCalc
	cursor  *string
	limit   int
	// hash is the cursor hash of the query on an engine. The SQL engine is part of it, so a cursor of one engine
	// is refused by the other.
	hash func(engine string) string
}

// rowResult is one page of a rowQuery.
type rowResult struct {
	engine       string
	blocker      *Blocker
	rows         []DatabaseRow
	total        int
	next         *string
	groups       []BoardGroupCount
	lanes        []BoardLaneCount
	calculations map[string]CalculationResult
	bounds       *TimelineBounds
	// The pages that relation values of rows link to.
	related map[string]RelatedPage
	// The job to queue after the read: some stored formula or rollup values are not current.
	stale *computedPayload
}

// runQuery answers q on the SQL engine when plan finds an exact SQL form for it, else on the memory engine.
func (s *Store) runQuery(ctx context.Context, tx *sql.Tx, scope ComputeScope, databaseID id.ID, n *names,
	location *time.Location, q rowQuery) (rowResult, error) {
	qctx := queryContext(n, s.now(), location, nil)
	input := planInput{backend: s.db.Backend(), properties: n.properties, ctx: qctx, filter: q.filter,
		sorts: q.sorts, search: q.search, columns: q.columns, lanes: q.lanes, pick: q.pick, place: q.place,
		days: q.days, undated: q.undated, bounds: q.place != nil && q.place.timeline, calcs: q.calcs}
	var sqlPlan *sqlPlan
	blocker := &Blocker{Kind: blockSmallSearch}
	live, err := liveRowCount(ctx, tx, scope.WorkspaceID, databaseID)
	if err != nil {
		return rowResult{}, err
	}
	small := q.search != nil && int64(live) <= s.searchMemoryRows
	var stale *computedPayload
	filling := true
	if !small {
		ready, err := keysReady(ctx, tx, input.backend, databaseID)
		if err != nil {
			return rowResult{}, err
		}
		input.keysReady = ready
		if ready {
			state, err := computedStateOf(ctx, tx, databaseID, n.properties)
			if err != nil {
				return rowResult{}, err
			}
			input.stored, input.unstored, stale, filling = state.usable, state.unstored, state.stale, state.filling
			if input.facts, err = readFacts(ctx, tx, standIns(n.properties, input.stored), input.stored, q.sorts,
				q.calcs, q.place, location); err != nil {
				return rowResult{}, err
			}
		}
		sqlPlan, blocker = plan(input)
	}
	if sqlPlan != nil {
		result, err := s.sqlQuery(ctx, tx, scope, databaseID, n, qctx, q, sqlPlan)
		result.stale = stale
		return result, err
	}
	// The memory engine loads every row: above its limit the query is refused instead (spec 9.21).
	if !small && int64(live) > memoryEngineRows(databaseID) {
		slog.DebugContext(ctx, "database query refused on a large database", "database_id", databaseID,
			"blocker", blocker.String())
		return rowResult{}, tooLarge(blocker, n.properties, filling)
	}
	slog.DebugContext(ctx, "database query runs on the memory engine", "database_id", databaseID,
		"blocker", blocker.String())
	result, err := s.memoryQuery(ctx, tx, scope, databaseID, n, location, q)
	result.blocker, result.stale = blocker, stale
	return result, err
}

// tooLarge is why a database above MemoryEngineRows refuses blocker: an IndexingError when the jobs will lift it
// (keys, or the values of a stored formula or rollup that are not current yet: soon when only marked rows wait,
// unless filling), else a QueryUnsupportedError such as
// `Sort by "Due" (a formula that reads a date) is not supported in a database this large.`
func tooLarge(blocker *Blocker, properties []Property, filling bool) error {
	switch {
	case blocker.Kind == blockKeys || blocker.Reason == reasonNotReady && filling:
		return &IndexingError{RetryAfter: IndexingRetrySeconds}
	case blocker.Reason == reasonNotReady:
		return &IndexingError{RetryAfter: IndexingMarksRetrySeconds}
	}
	term := "This query"
	if property := findProperty(properties, blocker.Property); property != nil {
		kind := string(blocker.Kind)
		term = strings.ToUpper(kind[:1]) + kind[1:] + " \"" + property.Name + "\" (" + blocker.Reason + ")"
	}
	return &QueryUnsupportedError{Reason: term + " is not supported in a database this large."}
}

// sqlQuery is runQuery on the SQL engine: the ids of the page, the total and the first page's summary in SQL,
// then the page's rows with their computed values.
func (s *Store) sqlQuery(ctx context.Context, tx *sql.Tx, scope ComputeScope, databaseID id.ID, n *names,
	qctx *QueryContext, q rowQuery, p *sqlPlan) (rowResult, error) {
	hash := q.hash(engineSQL)
	after, err := decodeCursor(q.cursor, hash)
	if err != nil {
		return rowResult{}, err
	}
	run := sqlRun{backend: s.db.Backend(), workspaceID: scope.WorkspaceID, databaseID: databaseID, plan: p}
	out := rowResult{engine: engineSQL}
	aggregates := run.aggregatesOf(after == nil)
	var counts *groupCounts
	if after == nil && run.plan.columns != nil {
		board, err := run.groupCounts(ctx, tx)
		if err != nil {
			return rowResult{}, err
		}
		counts = &board
		if run.plan.columns.items == nil && len(aggregates.exprs) == 1 {
			// Each row is in one column: the columns count every row.
			var total uint64
			for _, n := range board.columns {
				total += n
			}
			aggregates.values = []sql.NullFloat64{{Float64: float64(total), Valid: true}}
		}
	}
	ids, more, err := run.page(ctx, tx, after, q.limit, &aggregates)
	if err != nil {
		return rowResult{}, err
	}
	out.total = aggregates.total()
	if after == nil {
		if err := s.sqlSummary(ctx, tx, run, n, qctx, q, counts, aggregates, &out); err != nil {
			return rowResult{}, err
		}
	}
	rows, err := rowsAmong(ctx, tx, databaseID, ids)
	if err != nil {
		return rowResult{}, err
	}
	if rows == nil {
		rows = []DatabaseRow{}
	}
	order := make(map[string]int, len(ids))
	for i, rowID := range ids {
		order[rowID] = i
	}
	slices.SortFunc(rows, func(a, b DatabaseRow) int { return order[a.ID.String()] - order[b.ID.String()] })
	computed, err := computedFill(ctx, tx, scope, databaseID, n.properties, rows)
	if err != nil {
		return rowResult{}, err
	}
	out.rows, out.related = rows, computed.RelatedPages
	if more && len(rows) > 0 {
		last := rows[len(rows)-1]
		key := RowKey{Keys: []*sortKey{}, Position: last.Position, ID: last.ID}
		byID := propertiesByID(n.properties)
		for _, sort := range q.sorts {
			if property, ok := byID[sort.PropertyID]; ok {
				key.Keys = append(key.Keys, sortKeyOf(&last, property, qctx))
			}
		}
		next, err := encodeCursor(hash, key)
		if err != nil {
			return rowResult{}, err
		}
		out.next = &next
	}
	return out, nil
}

// sqlSummary fills the first page's board counts (counts, nil without columns), footer calculations and timeline
// bounds; aggregates is what the page's scan gave.
func (s *Store) sqlSummary(ctx context.Context, tx *sql.Tx, run sqlRun, n *names, qctx *QueryContext, q rowQuery,
	counts *groupCounts, aggregates aggregates, out *rowResult) error {
	if counts != nil {
		out.groups, out.lanes = sqlBoardCounts(*counts, q.columns, q.lanes, q.config, qctx.Members)
	}
	for i, calc := range run.plan.calcs {
		var folded []sql.NullFloat64
		if at := aggregates.at[i]; at >= 0 {
			folded = aggregates.values[at:]
		}
		result, err := run.calculation(ctx, tx, calc, out.total, folded)
		if err != nil {
			return err
		}
		if out.calculations == nil {
			out.calculations = map[string]CalculationResult{}
		}
		out.calculations[calc.propertyID.String()] = result
	}
	if run.plan.bounds != nil {
		span, ok, err := run.bounds(ctx, tx, qctx.Location)
		if err != nil {
			return err
		}
		if ok {
			out.bounds = &TimelineBounds{Start: span.start.Format(time.DateOnly), End: span.end.Format(time.DateOnly)}
		}
	}
	return nil
}

// memoryQuery is runQuery on the memory engine: every row is loaded, filtered, searched and sorted in Go.
func (s *Store) memoryQuery(ctx context.Context, tx *sql.Tx, scope ComputeScope, databaseID id.ID, n *names,
	location *time.Location, q rowQuery) (rowResult, error) {
	hash := q.hash(engineMemory)
	after, err := decodeCursor(q.cursor, hash)
	if err != nil {
		return rowResult{}, err
	}
	all, related, err := loadRows(ctx, tx, scope, databaseID, n.properties)
	if err != nil {
		return rowResult{}, err
	}
	qctx := queryContext(n, s.now(), location, related)
	rows := filterRows(all, n.properties, q.filter, qctx)
	if q.search != nil {
		rows = slices.DeleteFunc(rows, func(row DatabaseRow) bool { return !q.search.matches(&row, qctx) })
	}
	out := rowResult{engine: engineMemory}
	if q.place != nil && q.place.timeline && after == nil {
		if span, ok := bounds(rows, q.place, location); ok {
			out.bounds = &TimelineBounds{Start: span.start.Format(time.DateOnly), End: span.end.Format(time.DateOnly)}
		}
	}
	if q.days != nil || q.undated {
		rows = windowRows(rows, q.place, window{days: q.days}, location)
	}
	if q.pick != nil {
		rows = pickGroup(rows, *q.pick, q.columns, q.lanes)
	} else if q.columns != nil && after == nil {
		out.groups, out.lanes = boardCounts(rows, q.columns, q.lanes, q.config, qctx.Members)
	}
	if after == nil {
		for _, calc := range q.calcs {
			if out.calculations == nil {
				out.calculations = map[string]CalculationResult{}
			}
			out.calculations[calc.property.ID.String()] = calculationResult(rows, calc.property, calc.function, location)
		}
	}
	page, err := sortPage(rows, n.properties, q.sorts, qctx, after, q.limit)
	if err != nil {
		return rowResult{}, err
	}
	if page.next != nil {
		next, err := encodeCursor(hash, *page.next)
		if err != nil {
			return rowResult{}, err
		}
		out.next = &next
	}
	out.rows, out.total, out.related = page.rows, page.total, related
	return out, nil
}

// viewQueryExtra is the parts of a view query besides its filter and sorts that a cursor's hash covers, and the
// engine unless it is the memory engine.
func viewQueryExtra(search *Search, group *BoardPick, config ViewConfig, place *placement, days *daySpan,
	engine string) any {
	extra := map[string]any{"search": nil, "group": nil, "window": nil}
	if engine != engineMemory {
		extra["engine"] = engine
	}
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

// checkPick refuses a board pick that names no column or lane of the board.
func checkPick(pick BoardPick, groupBy, laneBy *Property) error {
	if groupBy == nil {
		return fieldError("group")
	}
	if !boardFits(groupBy, pick.Key) {
		return fieldError("group.key")
	}
	if pick.InLane && (laneBy == nil || !boardFits(laneBy, pick.Lane)) {
		return fieldError("group.lane")
	}
	return nil
}

// pickGroup is the rows of one board column (and lane) of a checked pick.
func pickGroup(rows []DatabaseRow, pick BoardPick, groupBy, laneBy *Property) []DatabaseRow {
	in := func(groups []*string, key *string) bool {
		return slices.ContainsFunc(groups, func(group *string) bool { return groupKey(group) == groupKey(key) })
	}
	return slices.DeleteFunc(rows, func(row DatabaseRow) bool {
		return !in(groupIDs(&row, groupBy), pick.Key) || pick.InLane && !in(groupIDs(&row, laneBy), pick.Lane)
	})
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

// footerCalcs is the calculations of config whose property exists and fits the function, in property order.
func footerCalcs(config ViewConfig, properties []Property) []footerCalc {
	var out []footerCalc
	for i := range properties {
		function, ok := config.Calculations[properties[i].ID]
		if ok && function.fits(filterType(properties[i].Kind)) {
			out = append(out, footerCalc{property: &properties[i], function: function})
		}
	}
	return out
}

// sqlBoardCounts is boardCounts from the SQL engine's group counts.
func sqlBoardCounts(counts groupCounts, groupBy, laneBy *Property, config ViewConfig,
	members map[id.ID]string) ([]BoardGroupCount, []BoardLaneCount) {
	named := func(found map[string]uint64) []string {
		var out []string
		for key := range found {
			if text, ok := strings.CutPrefix(key, "v"); ok {
				out = append(out, text)
			}
		}
		return out
	}
	columns := boardOrder(groupBy, named(counts.columns), config.GroupOrder, config.HiddenGroups, members)
	if config.HideEmptyGroups {
		columns = slices.DeleteFunc(columns, func(g boardGroup) bool { return counts.columns[groupKey(g.key)] == 0 })
	}
	groups := make([]BoardGroupCount, len(columns))
	for i, column := range columns {
		groups[i] = BoardGroupCount{Key: column.key, Count: counts.columns[groupKey(column.key)], Hidden: column.hidden}
	}
	if laneBy == nil {
		return groups, nil
	}
	lanes := []BoardLaneCount{}
	for _, lane := range boardOrder(laneBy, named(counts.lanes), config.SubGroupOrder, config.HiddenSubGroups,
		members) {
		count := counts.lanes[groupKey(lane.key)]
		if config.HideEmptyGroups && count == 0 {
			continue
		}
		cells := make([]BoardLaneColumn, len(columns))
		for i, column := range columns {
			cells[i] = BoardLaneColumn{Key: column.key,
				Count: counts.cells[[2]string{groupKey(column.key), groupKey(lane.key)}]}
		}
		lanes = append(lanes, BoardLaneCount{Key: lane.key, Count: count, Hidden: lane.hidden, Columns: cells})
	}
	return groups, lanes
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
