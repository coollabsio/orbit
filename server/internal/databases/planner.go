package databases

// Which engine answers a view query (spec 2026-11-24 "database rows at scale", 5.3 and 9.18): the SQL engine
// when every stored value has keys and every term of the request has an exact SQL form, else the memory engine.
// Planning compiles each term into SQL with every value resolved in Go ("me", relative dates, the request's time
// zone, option and member ids), so the SQL engine only renders and binds it. The first term without an exact form
// is the Blocker. plan is pure: what it needs to know about the stored values (planFacts) is read before.

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/fts"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

const (
	// maxOffsetChanges: a date sort binds one offset per change of the local midnight's UTC offset in the span of
	// the stored dates; more than this and the memory engine sorts.
	maxOffsetChanges = 64
	// maxSortMembers: members whose names a person sort binds.
	maxSortMembers = 500
	// smallSearchRows: a search of a database of at most this many rows keeps the memory engine's substring
	// search (the SQL engine matches word prefixes, spec 9.12).
	smallSearchRows = 5_000
)

// Every option position fits three digits (a multi-select sort key).
var _ = [1]struct{}{}[MaxOptions/1_000]

// blockerKind is the kind of term a Blocker names.
type blockerKind string

const (
	blockKeys        blockerKind = "keys"
	blockSmallSearch blockerKind = "small_search"
	blockSearch      blockerKind = "search in"
	blockFilter      blockerKind = "filter on"
	blockSort        blockerKind = "sort by"
	blockBoard       blockerKind = "group by"
	blockWindow      blockerKind = "dates of"
	blockCalculation blockerKind = "calculation of"
)

// Blocker is the first term of a request that keeps it on the memory engine, and why it has no SQL form.
type Blocker struct {
	Kind     blockerKind
	Property id.ID
	Reason   string
}

func (b Blocker) String() string {
	switch b.Kind {
	case blockKeys:
		return "some stored values have no keys yet"
	case blockSmallSearch:
		return "a search of a small database"
	}
	return fmt.Sprintf("%s %s: %s", b.Kind, b.Property, b.Reason)
}

const (
	reasonNotReady  = "its stored values are not ready"
	reasonRelation  = "relation titles depend on the reader"
	reasonShifts    = "too many offset changes in the span of the dates"
	reasonStepsBack = "the local date steps back across the day"
)

// planFacts is what the stored values of the sorted, counted and placed properties hold, read before planning.
type planFacts struct {
	// Date properties: the smallest date_key and the largest end (or start) key. Read only for a time zone with
	// offset changes.
	dateSpans map[id.ID][2]int64
	// Person properties: the most people one value holds.
	mostPeople map[id.ID]int
}

// planInput is a resolved query.
type planInput struct {
	backend    db.Backend
	properties []Property
	ctx        *QueryContext
	keysReady  bool
	facts      planFacts
	// The formulas and rollups whose stored values are current, by how they read; why each other one is never
	// stored.
	stored   map[id.ID]storedForm
	unstored map[id.ID]string
	filter   FilterGroup
	sorts    []ViewSort
	search   *Search
	// A board's column property, and its lane property (nil without lanes).
	columns, lanes *Property
	// One column (and lane) of the board, checked against columns and lanes.
	pick *BoardPick
	// A calendar's or a timeline's placement, with the range days or undated.
	place   *placement
	days    *daySpan
	undated bool
	// A timeline's first page, which returns its bounds.
	bounds bool
	calcs  []footerCalc
}

// footerCalc is a footer calculation whose property exists and fits the function.
type footerCalc struct {
	property *Property
	function Calculation
}

// sqlFrag is SQL text with bound values between its parts: text[i] comes before args[i]. A fragment is rendered
// into each statement that uses it, so its placeholders are numbered there.
type sqlFrag struct {
	text []string
	args []any
}

func sqlText(text string) sqlFrag { return sqlFrag{text: []string{text}} }

func (f *sqlFrag) push(text string) *sqlFrag {
	if len(f.text) == 0 {
		f.text = []string{""}
	}
	f.text[len(f.text)-1] += text
	return f
}

func (f *sqlFrag) bind(value any) *sqlFrag {
	if len(f.text) == 0 {
		f.text = []string{""}
	}
	f.args = append(f.args, value)
	f.text = append(f.text, "")
	return f
}

func (f *sqlFrag) add(other sqlFrag) *sqlFrag {
	for i, text := range other.text {
		f.push(text)
		if i < len(other.args) {
			f.bind(other.args[i])
		}
	}
	return f
}

func (f *sqlFrag) bindList(values []string) *sqlFrag {
	for i, value := range values {
		if i > 0 {
			f.push(", ")
		}
		f.bind(value)
	}
	return f
}

func (f sqlFrag) render(b *db.SqlBuilder) {
	for i, text := range f.text {
		b.Push(text)
		if i < len(f.args) {
			b.PushBind(f.args[i])
		}
	}
}

// joined is the fragments with sep between them, in parentheses.
func joined(parts []sqlFrag, sep string) sqlFrag {
	out := sqlText("(")
	for i, part := range parts {
		if i > 0 {
			out.push(sep)
		}
		out.add(part)
	}
	out.push(")")
	return out
}

var (
	sqlTrue  = sqlText("1 = 1")
	sqlFalse = sqlText("1 = 0")
)

// sqlPlan is a view query as SQL. Value joins v0, v1, … follow joins (LEFT JOIN page_property_values, or
// page_computed_values for a stored formula or rollup); the count reads only the first filterJoins of them.
type sqlPlan struct {
	joins       []id.ID
	stored      map[id.ID]storedForm
	filterJoins int
	// The view's filter and the search: the rows whose timeline bounds the first page returns.
	base sqlFrag
	// base with the window and the board pick: the rows of the pages, the total and the footer.
	filter sqlFrag
	sorts  []sqlSort
	// A board's group keys (nil with a pick).
	columns, lanes *groupExpr
	calcs          []sqlCalc
	// The first start and the last end of the bars, as local ms.
	bounds *[2]sqlFrag
}

// keyType is what a sort key binds a cursor key as.
type keyType uint8

const (
	keyFloat keyType = iota
	keyInt
	// keyTextKey: the TextKey of the cursor's text.
	keyTextKey
	// keyPositions: an option order as three digits per position.
	keyPositions
	// keyNone: every row has no key (a relation or a button sorts nothing).
	keyNone
)

// sqlSort is a sort key expression; NULL is an empty value, which sorts last in both directions.
type sqlSort struct {
	key        sqlFrag
	keyType    keyType
	descending bool
}

// cursorValue is a cursor's sort key as this sort binds it; false when the key does not fit the sort.
func (s sqlSort) cursorValue(key *sortKey) (any, bool) {
	if key == nil {
		return nil, true
	}
	switch s.keyType {
	case keyFloat:
		return key.number, key.kind == keyNumber
	case keyInt:
		return int64(key.number), key.kind == keyNumber && key.number == float64(int64(key.number))
	case keyTextKey:
		return TextKey(key.text), key.kind == keyText
	case keyPositions:
		var digits strings.Builder
		for _, at := range key.order {
			if at < 0 || at >= 1_000 {
				return nil, false
			}
			fmt.Fprintf(&digits, "%03d", at)
		}
		return digits.String(), key.kind == keyOrder
	}
	return nil, false
}

// groupExpr is the group a row of a board is in as SQL text (NULL: "No <property>"): expr, or the items of
// items (one group per item).
type groupExpr struct {
	expr  sqlFrag
	items *id.ID
}

type calcKind uint8

const (
	// calcRows: the rows that pass the filter.
	calcRows calcKind = iota
	// calcCount: the rows that also pass cond.
	calcCount
	// calcItems: the items of the values of property (page_computed_items with computed).
	calcItems
	// calcDistinctItems: the different items of property.
	calcDistinctItems
	// calcDistinct: the different values of expr among the rows that pass cond.
	calcDistinct
	// calcNumbers: the num_key of join at.
	calcNumbers
	// calcDates: the earliest start and the latest end.
	calcDates
	// calcNothing: nothing to count (0 values; no number or date).
	calcNothing
)

// sqlCalc is what a footer calculation reads.
type sqlCalc struct {
	propertyID id.ID
	function   Calculation
	kind       calcKind
	cond, expr sqlFrag
	property   id.ID
	computed   bool
	at         int
	// calcDates: the local ms, the stored key and its date_day of the start and of the end.
	start, end dateExpr
}

// dateExpr is a date point of a row: its local ms (a day at its local midnight), and the stored key and day flag
// it is read back from.
type dateExpr struct {
	ms, stored sqlFrag
	day        string
}

// plan is the SQL plan of input, or the first term that keeps it on the memory engine.
func plan(input planInput) (*sqlPlan, *Blocker) {
	if !input.keysReady {
		return nil, &Blocker{Kind: blockKeys}
	}
	input.properties = standIns(input.properties, input.stored)
	c := &compiler{planInput: input}
	base, blocker := c.group(input.filter)
	if blocker != nil {
		return nil, blocker
	}
	if input.search != nil {
		search, blocker := c.searchCond(input.search)
		if blocker != nil {
			return nil, blocker
		}
		base = joined([]sqlFrag{base, search}, " AND ")
	}
	out := &sqlPlan{base: base}
	conds := []sqlFrag{base}
	if input.place != nil && (input.days != nil || input.undated) {
		window, blocker := c.window(input.place)
		if blocker != nil {
			return nil, blocker
		}
		conds = append(conds, window)
	}
	if input.pick != nil && input.columns != nil {
		conds = append(conds, c.pick(input.columns, input.pick.Key))
		if input.pick.InLane && input.lanes != nil {
			conds = append(conds, c.pick(input.lanes, input.pick.Lane))
		}
	}
	out.filter = base
	if len(conds) > 1 {
		out.filter = joined(conds, " AND ")
	}
	out.filterJoins = len(c.joins)
	byID := propertiesByID(input.properties)
	for _, sort := range input.sorts {
		property, ok := byID[sort.PropertyID]
		if !ok {
			continue
		}
		key, blocker := c.sortKey(property)
		if blocker != nil {
			return nil, blocker
		}
		key.descending = sort.Direction == SortDesc
		out.sorts = append(out.sorts, key)
	}
	if input.columns != nil && input.pick == nil {
		var blocker *Blocker
		if out.columns, blocker = c.groupKey(input.columns); blocker != nil {
			return nil, blocker
		}
		if input.lanes != nil {
			if out.lanes, blocker = c.groupKey(input.lanes); blocker != nil {
				return nil, blocker
			}
		}
	}
	for _, calc := range input.calcs {
		term, blocker := c.calculation(byID[calc.property.ID], calc.function)
		if blocker != nil {
			return nil, blocker
		}
		out.calcs = append(out.calcs, term)
	}
	if input.bounds && input.place != nil {
		bounds, blocker := c.bounds(input.place)
		if blocker != nil {
			return nil, blocker
		}
		out.bounds = bounds
	}
	out.joins, out.stored = c.joins, input.stored
	return out, nil
}

// standIns is properties with each stored formula and rollup as the plain kind its stored values read as, so the
// compiler renders it against page_computed_values.
func standIns(properties []Property, stored map[id.ID]storedForm) []Property {
	if len(stored) == 0 {
		return properties
	}
	out := slices.Clone(properties)
	for i := range out {
		form, ok := stored[out[i].ID]
		if !ok {
			continue
		}
		switch form {
		case formNumber:
			out[i].Kind = DefaultKind(TypeNumber)
		case formCheckbox:
			out[i].Kind = PropertyKind{Type: TypeCheckbox}
		case formDate:
			out[i].Kind = PropertyKind{Type: TypeDate, Date: defaultDateConfig()}
		default:
			out[i].Kind = PropertyKind{Type: TypeText}
		}
	}
	return out
}

type compiler struct {
	planInput
	joins []id.ID
}

// at is the value join of property, added on first use.
func (c *compiler) at(property id.ID) int {
	if at := slices.Index(c.joins, property); at >= 0 {
		return at
	}
	c.joins = append(c.joins, property)
	return len(c.joins) - 1
}

// computedReason is why a property's values have no SQL form; "" for a stored kind. A stored formula or rollup
// reaches the compiler as its stand-in, so one that is still a formula or rollup is not usable.
func (c *compiler) computedReason(property *Property) string {
	switch property.Kind.Type {
	case TypeFormula, TypeRollup:
		if reason, ok := c.unstored[property.ID]; ok {
			return reason
		}
		return reasonNotReady
	case TypeRelation:
		return reasonRelation
	}
	return ""
}

// statusDefault is the option a status without a value reads as: its first todo option.
func statusDefault(kind PropertyKind) (string, bool) {
	if kind.Type != TypeStatus {
		return "", false
	}
	for _, option := range kind.Options {
		if option.Group == GroupTodo {
			return option.ID, true
		}
	}
	return "", false
}

func (c *compiler) group(group FilterGroup) (sqlFrag, *Blocker) {
	if len(group.Children) == 0 {
		return sqlTrue, nil
	}
	parts := make([]sqlFrag, 0, len(group.Children))
	for _, child := range group.Children {
		var part sqlFrag
		var blocker *Blocker
		if child.Group != nil {
			part, blocker = c.group(*child.Group)
		} else {
			part, blocker = c.rule(*child.Rule)
		}
		if blocker != nil {
			return sqlFrag{}, blocker
		}
		parts = append(parts, part)
	}
	if group.Op == GroupOr {
		return joined(parts, " OR "), nil
	}
	return joined(parts, " AND "), nil
}

// rule is matchesRule as a condition. No condition is ever SQL NULL, so NOT and OR keep the memory engine's
// two-valued logic.
func (c *compiler) rule(rule FilterRule) (sqlFrag, *Blocker) {
	property := findProperty(c.properties, rule.PropertyID)
	if property == nil {
		return sqlTrue, nil
	}
	blocked := func(reason string) (sqlFrag, *Blocker) {
		return sqlFrag{}, &Blocker{Kind: blockFilter, Property: property.ID, Reason: reason}
	}
	if reason := c.computedReason(property); reason != "" {
		return blocked(reason)
	}
	switch rule.Operator {
	case OpIsEmpty:
		return c.empty(property, true), nil
	case OpIsNotEmpty:
		return c.empty(property, false), nil
	}
	value, ok := filterValue(rule)
	if !ok {
		return sqlTrue, nil
	}
	switch classOf(property.Kind) {
	case classText:
		needle, ok := value.(string)
		if !ok {
			return sqlTrue, nil
		}
		switch rule.Operator {
		case OpEquals, OpNotEquals, OpContains, OpNotContains, OpStartsWith, OpEndsWith:
		default:
			return sqlTrue, nil
		}
		// SQLite's lower() folds ASCII only: an ASCII needle without NUL matches as strings.ToLower does.
		if !isASCII(needle) || strings.ContainsRune(needle, 0) {
			return blocked("a text rule with a non-ASCII value")
		}
		return c.textRule(c.textOf(property), rule.Operator, strings.ToLower(needle)), nil
	case classNumber:
		target, ok := ruleF64(value)
		if !ok {
			return sqlTrue, nil
		}
		key := fmt.Sprintf("v%d.num_key", c.at(property.ID))
		var out sqlFrag
		switch rule.Operator {
		case OpEq, OpGt, OpLt, OpGe, OpLe:
			out.push("(" + key + " IS NOT NULL AND " + key + " " + string(rule.Operator) + " ").bind(target).push(")")
		case OpNe:
			out.push("(" + key + " IS NULL OR " + key + " <> ").bind(target).push(")")
		default:
			out.push(key + " IS NOT NULL")
		}
		return out, nil
	case classChoice:
		ids := idList(value, c.ctx)
		return c.choice(property, ids, rule.Operator == OpIsNot), nil
	case classMany:
		ids := idList(value, c.ctx)
		return c.many(property, ids, rule.Operator == OpNotContains || rule.Operator == OpIsNot), nil
	case classCheckbox:
		ticked, ok := value.(bool)
		if !ok {
			return sqlTrue, nil
		}
		return c.keyNull(property.ID, "num_key", !ticked), nil
	case classDate:
		text, ok := value.(string)
		if !ok {
			return sqlTrue, nil
		}
		day, ok := ruleDay(text, c.ctx)
		if !ok {
			return sqlTrue, nil
		}
		bounds, ok := dayBoundsOf(day, c.ctx.Location)
		if !ok {
			return blocked(reasonStepsBack)
		}
		return c.dateRule(c.dateOf(property), rule.Operator, bounds), nil
	}
	return sqlTrue, nil
}

// filterValue is the rule's value, false when it has none (null, "", []), which matches every row.
func filterValue(rule FilterRule) (any, bool) {
	value := jsonValue(rule.Value)
	switch v := value.(type) {
	case nil:
		return nil, false
	case string:
		return v, v != ""
	case []any:
		return v, len(v) > 0
	}
	return value, true
}

// empty is is_empty (empty) or is_not_empty: whether the row has no value.
func (c *compiler) empty(property *Property, empty bool) sqlFrag {
	constant := func(value bool) sqlFrag {
		if value {
			return sqlTrue
		}
		return sqlFalse
	}
	switch property.Kind.Type {
	case TypeTitle:
		if empty {
			return sqlText("pages.title = ''")
		}
		return sqlText("pages.title <> ''")
	case TypeStatus:
		if _, ok := statusDefault(property.Kind); ok {
			return constant(!empty)
		}
		return c.keyNull(property.ID, "text_key", empty)
	case TypeCreatedTime, TypeCreatedBy, TypeLastEditedTime, TypeLastEditedBy:
		return constant(!empty)
	case TypeButton:
		return constant(empty)
	case TypeMultiSelect, TypePerson, TypeFiles:
		return c.itemsExist(property.ID, !empty)
	case TypeNumber, TypeUniqueID, TypeCheckbox:
		return c.keyNull(property.ID, "num_key", empty)
	case TypeDate:
		return c.keyNull(property.ID, "date_key", empty)
	}
	return c.keyNull(property.ID, "text_key", empty)
}

// keyNull is whether the key column of property's value join is NULL (empty) or not.
func (c *compiler) keyNull(property id.ID, column string, empty bool) sqlFrag {
	not := "NOT "
	if empty {
		not = ""
	}
	return sqlText(fmt.Sprintf("v%d.%s IS %sNULL", c.at(property), column, not))
}

func (c *compiler) itemsExist(property id.ID, exist bool) sqlFrag {
	var out sqlFrag
	if !exist {
		out.push("NOT ")
	}
	out.push("EXISTS (SELECT 1 FROM page_property_items i WHERE i.page_id = pages.id AND i.property_id = ").
		bind(property.String()).push(")")
	return out
}

// choice is "a select or status is one of ids" (negate: is not); a status without a value counts as its
// default option.
func (c *compiler) choice(property *Property, ids []string, negate bool) sqlFrag {
	var out sqlFrag
	if negate {
		out.push("NOT ")
	}
	if len(ids) == 0 {
		return *out.push("(1 = 0)")
	}
	at := c.at(property.ID)
	empty := "IS NOT NULL AND"
	if defaultID, ok := statusDefault(property.Kind); ok && slices.Contains(ids, defaultID) {
		empty = "IS NULL OR"
	}
	out.push(fmt.Sprintf("(v%d.text_key %s v%d.text_key IN (", at, empty, at)).bindList(ids).push("))")
	return out
}

// many is "a multi-select, person, creator or editor holds one of ids" (negate: holds none).
func (c *compiler) many(property *Property, ids []string, negate bool) sqlFrag {
	var out sqlFrag
	if negate {
		out.push("NOT ")
	}
	if len(ids) == 0 {
		return *out.push("(1 = 0)")
	}
	switch property.Kind.Type {
	case TypeCreatedBy:
		out.push("(pages.creator_id IN (").bindList(ids).push("))")
	case TypeLastEditedBy:
		out.push("(pages.updated_by IN (").bindList(ids).push("))")
	default:
		out.push("EXISTS (SELECT 1 FROM page_property_items i WHERE i.page_id = pages.id AND i.property_id = ").
			bind(property.ID.String()).push(" AND i.item IN (").bindList(ids).push("))")
	}
	return out
}

// textOf is the lower-case text a text rule reads, empty for none: the title, or the stored text of value_json
// (text_key is cut). The two capitals whose lower case is ASCII (Kelvin sign, dotted I) are folded first, so an
// ASCII needle matches as strings.ToLower.
func (c *compiler) textOf(property *Property) string {
	fold := func(raw string) string {
		return "lower(replace(replace(" + raw + ", 'K', 'k'), 'İ', 'i'))"
	}
	if property.Kind.Type == TypeTitle {
		return fold("pages.title")
	}
	at := c.at(property.ID)
	return fmt.Sprintf("(CASE WHEN v%d.text_key IS NULL THEN '' ELSE %s END)", at, fold(c.storedText(at)))
}

// storedText is the text of a stored text value: the JSON string of value_json, or text_json (the display text)
// of a stored formula or rollup. A NUL, which Postgres cannot hold in a text, reads as U+FFFD. Each escaped
// backslash is first written as \u005c, the same character, so the only \u0000 left is a NUL escape: replace scans
// left to right, and in a JSON string a backslash pair starts where an escape starts.
func (c *compiler) storedText(at int) string {
	column := "value_json"
	if _, ok := c.stored[c.joins[at]]; ok {
		column = "text_json"
	}
	safe := fmt.Sprintf(`replace(replace(v%d.%s, '\\', '\u005c'), '\u0000', '�')`, at, column)
	if c.backend == db.Postgres {
		return "(" + safe + "::jsonb #>> '{}')"
	}
	return "json_extract(" + safe + ", '$')"
}

func (c *compiler) textRule(text string, operator FilterOperator, needle string) sqlFrag {
	var out sqlFrag
	length := int64(len(needle))
	switch operator {
	case OpEquals:
		out.push(text + " = ").bind(needle)
	case OpNotEquals:
		out.push(text + " <> ").bind(needle)
	case OpContains, OpNotContains:
		out.push(c.position() + "(" + text + ", ").bind(needle)
		if operator == OpContains {
			out.push(") > 0")
		} else {
			out.push(") = 0")
		}
	case OpStartsWith:
		out.push("substr(" + text + ", 1, CAST(").bind(length).push(" AS INTEGER)) = ").bind(needle)
	case OpEndsWith:
		// Both keep the whole text when it is shorter than the needle.
		if c.backend == db.Postgres {
			out.push("right(" + text + ", CAST(").bind(length).push(" AS INTEGER)) = ").bind(needle)
		} else {
			out.push("substr(" + text + ", -CAST(").bind(length).push(" AS INTEGER)) = ").bind(needle)
		}
	}
	return out
}

func (c *compiler) position() string {
	if c.backend == db.Postgres {
		return "strpos"
	}
	return "instr"
}

// dateOf is where a date property's start and end are: a value join (day or time, date_day tells) or a page
// timestamp (a time).
type dateOf struct {
	at   int
	page string
}

func (c *compiler) dateOf(property *Property) dateOf {
	switch property.Kind.Type {
	case TypeCreatedTime:
		return dateOf{page: "pages.created_at"}
	case TypeLastEditedTime:
		return dateOf{page: "pages.updated_at"}
	}
	return dateOf{at: c.at(property.ID)}
}

// dayBounds is a local day D as key bounds: day values compare their UTC midnight with D and D + 1 at UTC
// midnight, time values with the first instants of D and D + 1 in the request's zone.
type dayBounds struct {
	day, time [2]int64
}

func dayBoundsOf(day time.Time, location *time.Location) (dayBounds, bool) {
	next := day.AddDate(0, 0, 1)
	start, ok := dayStart(day, location)
	end, okNext := dayStart(next, location)
	return dayBounds{day: [2]int64{day.UnixMilli(), next.UnixMilli()}, time: [2]int64{start, end}},
		ok && okNext
}

// dayStart is the first instant whose local date is day; false when the local date steps back near it, so the
// instants of one local day are not one interval, or the day does not exist.
func dayStart(day time.Time, location *time.Location) (int64, bool) {
	start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, location)
	if civilDay(start.In(location)).Before(day) {
		// Go resolves a midnight in a gap to the day before: the day starts where the gap ends.
		if _, end := start.ZoneBounds(); !end.IsZero() {
			start = end
		}
	}
	near := 50 * time.Hour
	if !localDatesAscend(start.Add(-near), start.Add(near), location) ||
		!civilDay(start.In(location)).Equal(day) || !civilDay(start.Add(-time.Millisecond).In(location)).Before(day) {
		return 0, false
	}
	return start.UnixMilli(), true
}

// localDatesAscend is whether the local date never steps back (a clock set back across a midnight) between from
// and until.
func localDatesAscend(from, until time.Time, location *time.Location) bool {
	at := from.In(location)
	for {
		_, end := at.ZoneBounds()
		if end.IsZero() || end.After(until) {
			return true
		}
		if civilDay(end.In(location)).Before(civilDay(end.Add(-time.Second).In(location))) {
			return false
		}
		at = end
	}
}

// dateRule is a date condition of the start (and for is, the end) against a rule's day.
func (c *compiler) dateRule(of dateOf, operator FilterOperator, bounds dayBounds) sqlFrag {
	compare := func(start, end string, b [2]int64) sqlFrag {
		var out sqlFrag
		switch operator {
		case OpBefore:
			out.push(start + " < ").bind(b[0])
		case OpOnOrBefore:
			out.push(start + " < ").bind(b[1])
		case OpAfter:
			out.push(start + " >= ").bind(b[1])
		case OpOnOrAfter:
			out.push(start + " >= ").bind(b[0])
		case OpIs:
			out.push(start + " < ").bind(b[1]).push(" AND " + end + " >= ").bind(b[0])
		default:
			out.push(start + " IS NOT NULL")
		}
		return out
	}
	if of.page != "" {
		return compare(of.page, of.page, bounds.time)
	}
	key := fmt.Sprintf("v%d.date_key", of.at)
	end := fmt.Sprintf("COALESCE(v%d.date_end_key, v%d.date_key)", of.at, of.at)
	out := sqlText(fmt.Sprintf("(%s IS NOT NULL AND ((v%d.date_day = 1 AND ", key, of.at))
	out.add(compare(key, end, bounds.day))
	out.push(fmt.Sprintf(") OR (v%d.date_day = 0 AND ", of.at))
	out.add(compare(key, end, bounds.time))
	out.push(")))")
	return out
}

// searchCond is the rows a search keeps (spec 9.12): a title with the term's words, a shown text, number, unique
// id or date that contains the term and whose row has its words in property_text, or a shown option, member or
// ticked box whose name contains the term.
func (c *compiler) searchCond(search *Search) (sqlFrag, *Blocker) {
	term := search.term
	named := func(options []StatusOption) []string {
		var ids []string
		for _, option := range options {
			if strings.Contains(strings.ToLower(option.Name), term) {
				ids = append(ids, option.ID)
			}
		}
		return ids
	}
	var members []string
	for memberID, name := range c.ctx.Members {
		if strings.Contains(strings.ToLower(name), term) {
			members = append(members, memberID.String())
		}
	}
	slices.Sort(members)
	anyOf := []sqlFrag{c.words("title", term)}
	var shown []sqlFrag
	for _, property := range search.properties {
		blocked := func(reason string) (sqlFrag, *Blocker) {
			return sqlFrag{}, &Blocker{Kind: blockSearch, Property: property.ID, Reason: reason}
		}
		if _, ok := c.stored[property.ID]; ok {
			// The display text is stored whole: a substring match, as the memory engine's.
			if !isASCII(term) || strings.ContainsRune(term, 0) {
				return blocked("a non-ASCII term on a computed value")
			}
			anyOf = append(anyOf, c.textRule(c.displayText(property), OpContains, term))
			continue
		}
		switch property.Kind.Type {
		case TypeTitle, TypeButton:
		case TypeText, TypeURL, TypeEmail, TypePhone:
			shown = append(shown, c.textRule(c.textOf(property), OpContains, term))
		case TypeNumber, TypeUniqueID, TypeDate:
			shown = append(shown, c.shownText(property, term))
		case TypeSelect, TypeStatus:
			if ids := named(property.Kind.Options); len(ids) > 0 {
				anyOf = append(anyOf, c.choice(property, ids, false))
			}
		case TypeMultiSelect:
			if ids := named(property.Kind.Options); len(ids) > 0 {
				anyOf = append(anyOf, c.many(property, ids, false))
			}
		case TypePerson, TypeCreatedBy, TypeLastEditedBy:
			if len(members) > 0 {
				anyOf = append(anyOf, c.many(property, members, false))
			}
		case TypeCheckbox:
			if strings.Contains("true", term) {
				anyOf = append(anyOf, c.keyNull(property.ID, "num_key", false))
			}
		case TypeRelation:
			return blocked(reasonRelation)
		case TypeFiles:
			return blocked("file names are not indexed")
		case TypeFormula, TypeRollup:
			return blocked(c.computedReason(property))
		default:
			return blocked("times are not indexed")
		}
	}
	if len(shown) > 0 {
		anyOf = append(anyOf, joined([]sqlFrag{c.words("props", term), joined(shown, " OR ")}, " AND "))
	}
	return joined(anyOf, " OR "), nil
}

// displayText is the lower-case display text of a stored formula or rollup, empty for none, folded as textOf.
func (c *compiler) displayText(property *Property) string {
	return "COALESCE(lower(replace(replace(" + c.storedText(c.at(property.ID)) + ", 'K', 'k'), 'İ', 'i')), '')"
}

// words is the rows whose page_search text of column (title, props) has the words of term: each a whole word,
// the last a prefix. A term without a letter or digit matches nothing.
func (c *compiler) words(column, term string) sqlFrag {
	var expression string
	var ok bool
	if c.backend == db.Postgres {
		weight := "A"
		if column == "props" {
			weight = "C"
		}
		expression, ok = fts.TSQuery(term, weight)
	} else {
		expression, ok = fts.Query(term, column)
	}
	if !ok {
		return sqlFalse
	}
	out := sqlText("pages.id IN (SELECT page_search_rows.page_id FROM page_search JOIN page_search_rows " +
		"ON page_search_rows.id = page_search.rowid WHERE ")
	if c.backend == db.Postgres {
		out.push("page_search.search_vector @@ to_tsquery('orbit_search', ").bind(expression).push("))")
	} else {
		out.push("page_search MATCH ").bind(expression).push(")")
	}
	return out
}

// shownText is "the lower-case display text of a number, unique id or date contains needle", read from
// value_json: a number as its JSON number, a unique id with its prefix, a date as start or start → end.
func (c *compiler) shownText(property *Property, needle string) sqlFrag {
	at := c.at(property.ID)
	field := func(key string) string {
		if c.backend == db.Postgres {
			return fmt.Sprintf("(v%d.value_json::jsonb ->> '%s')", at, key)
		}
		return fmt.Sprintf("json_extract(v%d.value_json, '$.%s')", at, key)
	}
	var out sqlFrag
	out.push(c.position() + "(")
	switch property.Kind.Type {
	case TypeNumber:
		out.push(fmt.Sprintf("COALESCE(lower(v%d.value_json), '')", at))
	case TypeUniqueID:
		prefix := ""
		if property.Kind.UniqueID.Prefix != nil {
			prefix = strings.ToLower(*property.Kind.UniqueID.Prefix) + "-"
		}
		out.push("COALESCE(").bind(prefix).push(fmt.Sprintf(" || v%d.value_json, '')", at))
	default:
		out.push(fmt.Sprintf("COALESCE(lower(%s || COALESCE(' → ' || %s, '')), '')", field("start"), field("end")))
	}
	out.push(", ").bind(needle).push(") > 0")
	return out
}

// pick is the rows in the group key of property (groupIDs of the board). A stored value never names a deleted
// option.
func (c *compiler) pick(property *Property, key *string) sqlFrag {
	switch {
	case property.Kind.Type == TypeCheckbox:
		return c.keyNull(property.ID, "num_key", key == nil || *key != "true")
	case property.Kind.Type == TypeMultiSelect || property.Kind.Type == TypePerson:
		if key == nil {
			return c.itemsExist(property.ID, false)
		}
		return c.many(property, []string{*key}, false)
	case key == nil:
		// A status has no "No <status>" group (boardFits).
		return c.keyNull(property.ID, "text_key", true)
	}
	return c.choice(property, []string{*key}, false)
}

func (c *compiler) groupKey(property *Property) (*groupExpr, *Blocker) {
	switch property.Kind.Type {
	case TypeSelect, TypeStatus:
		at := c.at(property.ID)
		if defaultID, ok := statusDefault(property.Kind); ok {
			var expr sqlFrag
			expr.push(fmt.Sprintf("COALESCE(v%d.text_key, ", at)).bind(defaultID).push(")")
			return &groupExpr{expr: expr}, nil
		}
		return &groupExpr{expr: sqlText(fmt.Sprintf("v%d.text_key", at))}, nil
	case TypeMultiSelect, TypePerson:
		return &groupExpr{items: &property.ID}, nil
	case TypeCheckbox:
		return &groupExpr{expr: sqlText(fmt.Sprintf("CASE WHEN v%d.num_key IS NULL THEN 'false' ELSE 'true' END",
			c.at(property.ID)))}, nil
	}
	return nil, &Blocker{Kind: blockBoard, Property: property.ID, Reason: "not a group property"}
}

// span is where a placed row starts, and where it ends (placement.span): at the end property's start, at the
// start's own end, or at the start.
func (c *compiler) span(p *placement) (dateOf, dateOf, bool, *Blocker) {
	for _, property := range []*Property{p.start, p.end} {
		if property != nil && classOf(property.Kind) == classDate && property.Kind.Type != TypeDate &&
			property.Kind.Type != TypeCreatedTime && property.Kind.Type != TypeLastEditedTime {
			return dateOf{}, dateOf{}, false, &Blocker{Kind: blockWindow, Property: property.ID,
				Reason: "not a stored date"}
		}
	}
	start := c.dateOf(p.start)
	if p.end != nil {
		return start, c.dateOf(p.end), false, nil
	}
	return start, start, start.page == "", nil
}

// window is the rows the request's window keeps: a span that overlaps its days, or no span (undated). A span
// ends on the later of its end day and its start day.
func (c *compiler) window(p *placement) (sqlFrag, *Blocker) {
	start, end, ownEnd, blocker := c.span(p)
	if blocker != nil {
		return sqlFrag{}, blocker
	}
	if c.days == nil {
		if start.page != "" {
			return sqlFalse, nil
		}
		return sqlText(fmt.Sprintf("v%d.date_key IS NULL", start.at)), nil
	}
	first, okFirst := dayBoundsOf(c.days.start, c.ctx.Location)
	last, okLast := dayBoundsOf(c.days.end, c.ctx.Location)
	if !okFirst || !okLast {
		return sqlFrag{}, &Blocker{Kind: blockWindow, Property: p.start.ID, Reason: reasonStepsBack}
	}
	endsAfter := c.dateRule(end, OpOnOrAfter, first)
	if ownEnd {
		// The start's own end: OpIs reads COALESCE(date_end_key, date_key) as the end.
		endsAfter = c.endOnOrAfter(end.at, first)
	}
	return joined([]sqlFrag{c.dateRule(start, OpOnOrBefore, last),
		joined([]sqlFrag{endsAfter, c.dateRule(start, OpOnOrAfter, first)}, " OR ")}, " AND "), nil
}

// endOnOrAfter is "the end (else the start) of value join at is on or after the bounds' day".
func (c *compiler) endOnOrAfter(at int, bounds dayBounds) sqlFrag {
	end := fmt.Sprintf("COALESCE(v%d.date_end_key, v%d.date_key)", at, at)
	var out sqlFrag
	out.push(fmt.Sprintf("(v%d.date_key IS NOT NULL AND ((v%d.date_day = 1 AND %s >= ", at, at, end)).
		bind(bounds.day[0]).push(fmt.Sprintf(") OR (v%d.date_day = 0 AND %s >= ", at, end)).bind(bounds.time[0]).
		push(")))")
	return out
}

// shifts is how far a day value's local midnight is from its UTC midnight: from the first day of the span of
// the stored dates on, and from each later day where it changes (UTC midnight, shift).
type shifts struct {
	base    int64
	changes [][2]int64
}

// shiftsOf is the shifts of property's day values; false when they change more than maxOffsetChanges times.
func (c *compiler) shiftsOf(property id.ID) (shifts, bool) {
	span, ok := c.facts.dateSpans[property]
	if !ok {
		return shifts{}, true
	}
	return dayShifts(span[0], span[1], c.ctx.Location)
}

func dayShifts(low, high int64, location *time.Location) (shifts, bool) {
	first := civilDay(time.UnixMilli(low).UTC())
	last := civilDay(time.UnixMilli(high).UTC())
	shift := func(day time.Time) int64 {
		return time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, location).UnixMilli() - day.UnixMilli()
	}
	out := shifts{base: shift(first)}
	until := last.Add(72 * time.Hour)
	at := first.Add(-72 * time.Hour).In(location)
	for {
		_, end := at.ZoneBounds()
		if end.IsZero() || end.After(until) {
			break
		}
		local := civilDay(end.In(location))
		for offset := -1; offset <= 2; offset++ {
			day := local.AddDate(0, 0, offset)
			if !day.After(first) || day.After(last) {
				continue
			}
			now := shift(day)
			change := [2]int64{day.UnixMilli(), now}
			if now != shift(day.AddDate(0, 0, -1)) && !slices.ContainsFunc(out.changes,
				func(held [2]int64) bool { return held[0] == change[0] }) {
				out.changes = append(out.changes, change)
			}
		}
		if len(out.changes) > maxOffsetChanges {
			return shifts{}, false
		}
		at = end
	}
	slices.SortFunc(out.changes, func(a, b [2]int64) int { return cmp.Compare(a[0], b[0]) })
	return out, true
}

// localMs is the epoch ms of key (a date key of join at): a day at its local midnight, a time as it is.
func localMs(at int, key string, s shifts) sqlFrag {
	// Postgres types a bound value in an addition as text unless it is cast.
	out := sqlText(fmt.Sprintf("CASE WHEN v%d.date_day = 1 THEN %s + ", at, key))
	if len(s.changes) == 0 {
		out.push("CAST(").bind(s.base).push(" AS BIGINT)")
	} else {
		out.push("CASE")
		for i := len(s.changes) - 1; i >= 0; i-- {
			out.push(" WHEN " + key + " >= ").bind(s.changes[i][0]).push(" THEN CAST(").bind(s.changes[i][1]).
				push(" AS BIGINT)")
		}
		out.push(" ELSE CAST(").bind(s.base).push(" AS BIGINT) END")
	}
	out.push(" ELSE " + key + " END")
	return out
}

// dateExprOf is the start (end false) or the end (else the start) of a placed or counted date.
func (c *compiler) dateExprOf(of dateOf, property id.ID, end bool) (dateExpr, bool) {
	if of.page != "" {
		return dateExpr{ms: sqlText(of.page), stored: sqlText(of.page), day: "0"}, true
	}
	s, ok := c.shiftsOf(property)
	key := fmt.Sprintf("v%d.date_key", of.at)
	if end {
		key = fmt.Sprintf("COALESCE(v%d.date_end_key, v%d.date_key)", of.at, of.at)
	}
	return dateExpr{ms: localMs(of.at, key, s), stored: sqlText(key), day: fmt.Sprintf("v%d.date_day", of.at)}, ok
}

// sortKey is sortKeyOf of the memory engine as an SQL key.
func (c *compiler) sortKey(property *Property) (sqlSort, *Blocker) {
	blocked := func(reason string) (sqlSort, *Blocker) {
		return sqlSort{}, &Blocker{Kind: blockSort, Property: property.ID, Reason: reason}
	}
	switch property.Kind.Type {
	case TypeFormula, TypeRollup:
		return blocked(c.computedReason(property))
	case TypeRelation, TypeButton:
		return sqlSort{key: sqlText("CAST(NULL AS BIGINT)"), keyType: keyNone}, nil
	case TypeTitle:
		return sqlSort{key: sqlText("NULLIF(pages.title_key, '')"), keyType: keyTextKey}, nil
	case TypeText, TypeURL, TypeEmail, TypePhone:
		return sqlSort{key: sqlText(fmt.Sprintf("v%d.text_key", c.at(property.ID))), keyType: keyTextKey}, nil
	case TypeNumber, TypeUniqueID:
		return sqlSort{key: sqlText(fmt.Sprintf("v%d.num_key", c.at(property.ID))), keyType: keyFloat}, nil
	case TypeCheckbox:
		return sqlSort{key: sqlText(fmt.Sprintf("CAST(CASE WHEN v%d.num_key IS NULL THEN 0 ELSE 1 END AS BIGINT)",
			c.at(property.ID))), keyType: keyInt}, nil
	case TypeSelect, TypeStatus:
		key := sqlText(fmt.Sprintf("CAST(CASE v%d.text_key", c.at(property.ID)))
		defaultAt := -1
		defaultID, hasDefault := statusDefault(property.Kind)
		for position, option := range property.Kind.Options {
			key.push(" WHEN ").bind(option.ID).push(fmt.Sprintf(" THEN %d", position))
			if hasDefault && option.ID == defaultID {
				defaultAt = position
			}
		}
		if defaultAt >= 0 {
			key.push(fmt.Sprintf(" ELSE %d END AS BIGINT)", defaultAt))
		} else {
			key.push(" ELSE NULL END AS BIGINT)")
		}
		return sqlSort{key: key, keyType: keyInt}, nil
	case TypeMultiSelect:
		return sqlSort{key: c.aggregate(property.ID, "", func(item *sqlFrag) {
			item.push("CASE i.item")
			for position, option := range property.Kind.Options {
				item.push(" WHEN ").bind(option.ID).push(fmt.Sprintf(" THEN '%03d'", position))
			}
			item.push(" ELSE NULL END")
		}), keyType: keyPositions}, nil
	case TypePerson, TypeCreatedBy, TypeLastEditedBy:
		names, longest, ok := c.memberKeys()
		if !ok {
			return blocked("more than 500 named members")
		}
		nameOf := func(column string) func(*sqlFrag) {
			return func(key *sqlFrag) {
				key.push("CASE " + column)
				for _, name := range names {
					key.push(" WHEN ").bind(name[0]).push(" THEN ").bind(name[1])
				}
				key.push(" ELSE NULL END")
			}
		}
		var key sqlFrag
		switch property.Kind.Type {
		case TypeCreatedBy:
			nameOf("pages.creator_id")(&key)
		case TypeLastEditedBy:
			nameOf("pages.updated_by")(&key)
		default:
			// Joined name keys are the key of the joined names while the joined names fit the part a sort
			// compares.
			if most := c.facts.mostPeople[property.ID]; most > 1 && most*(longest+2)-2 > sortTextRunes {
				return blocked("the names of one value can pass the compared length")
			}
			key = c.aggregate(property.ID, ", ", nameOf("i.item"))
		}
		return sqlSort{key: key, keyType: keyTextKey}, nil
	case TypeDate:
		s, ok := c.shiftsOf(property.ID)
		if !ok {
			return blocked(reasonShifts)
		}
		at := c.at(property.ID)
		return sqlSort{key: localMs(at, fmt.Sprintf("v%d.date_key", at), s), keyType: keyInt}, nil
	case TypeCreatedTime:
		return sqlSort{key: sqlText("pages.created_at"), keyType: keyInt}, nil
	case TypeLastEditedTime:
		return sqlSort{key: sqlText("pages.updated_at"), keyType: keyInt}, nil
	case TypeFiles:
		var key sqlFrag
		key.push("(SELECT CAST(NULLIF(COUNT(*), 0) AS BIGINT) FROM page_property_items i " +
			"WHERE i.page_id = pages.id AND i.property_id = ").bind(property.ID.String()).push(")")
		return sqlSort{key: key, keyType: keyInt}, nil
	}
	return blocked("no sort key")
}

// memberKeys is the (user id, TextKey of the name) of each member with a name, and the longest name in
// characters; false when there are too many to bind.
func (c *compiler) memberKeys() ([][2]string, int, bool) {
	var names [][2]string
	longest := 0
	for memberID, name := range c.ctx.Members {
		if name == "" {
			continue
		}
		names = append(names, [2]string{memberID.String(), TextKey(name)})
		longest = max(longest, utf8.RuneCountInString(name))
	}
	slices.SortFunc(names, func(a, b [2]string) int { return strings.Compare(a[0], b[0]) })
	return names, longest, len(names) <= maxSortMembers
}

// aggregate is the texts item gives for the items of a row's value, in list order, joined with separator; NULL
// when none gives one.
func (c *compiler) aggregate(property id.ID, separator string, item func(*sqlFrag)) sqlFrag {
	out := sqlText("(SELECT group_concat(")
	if c.backend == db.Postgres {
		out = sqlText("(SELECT string_agg(")
	}
	item(&out)
	out.push(", '" + separator + "' ORDER BY i.position) FROM page_property_items i " +
		"WHERE i.page_id = pages.id AND i.property_id = ").bind(property.String()).push(")")
	return out
}

// calculation is the SQL form of function over property, as calculationResult reads it.
func (c *compiler) calculation(property *Property, function Calculation) (sqlCalc, *Blocker) {
	out := sqlCalc{propertyID: property.ID, function: function}
	if reason := c.computedReason(property); reason != "" {
		return out, &Blocker{Kind: blockCalculation, Property: property.ID, Reason: reason}
	}
	if c.stored[property.ID] == formTextList && property.Kind.Type == TypeText {
		// A rollup list counts its items.
		switch function {
		case "count_values":
			out.kind, out.property, out.computed = calcItems, property.ID, true
			return out, nil
		case "count_unique":
			out.kind, out.property, out.computed = calcDistinctItems, property.ID, true
			return out, nil
		}
	}
	many := property.Kind.Type == TypeMultiSelect || property.Kind.Type == TypePerson
	switch function {
	case "count_all":
		out.kind = calcRows
	case "count_values":
		if many {
			out.kind, out.property = calcItems, property.ID
		} else {
			out.kind, out.cond = calcCount, c.empty(property, false)
		}
	case "count_empty", "count_not_empty", "percent_empty", "percent_not_empty", "checked", "unchecked",
		"percent_checked", "percent_unchecked":
		out.kind, out.cond = calcCount, c.empty(property, false)
	case "count_unique":
		return c.distinct(property, out)
	case "sum", "average", "median", "min", "max", "range":
		out.kind = calcNothing
		if property.Kind.Type == TypeNumber || property.Kind.Type == TypeUniqueID {
			out.kind, out.at = calcNumbers, c.at(property.ID)
		}
	default:
		out.kind = calcNothing
		if classOf(property.Kind) != classDate {
			break
		}
		of := c.dateOf(property)
		start, okStart := c.dateExprOf(of, property.ID, false)
		end, okEnd := c.dateExprOf(of, property.ID, true)
		if !okStart || !okEnd {
			return out, &Blocker{Kind: blockCalculation, Property: property.ID, Reason: reasonShifts}
		}
		out.kind, out.start, out.end = calcDates, start, end
	}
	return out, nil
}

// distinct is count_unique: the different items, equal exactly when their API values are.
func (c *compiler) distinct(property *Property, out sqlCalc) (sqlCalc, *Blocker) {
	out.kind = calcDistinct
	set := func(expr, present string) (sqlCalc, *Blocker) {
		out.expr, out.cond = sqlText(expr), sqlText(present)
		return out, nil
	}
	key := func(column string) (sqlCalc, *Blocker) {
		name := fmt.Sprintf("v%d.%s", c.at(property.ID), column)
		return set(name, name+" IS NOT NULL")
	}
	switch property.Kind.Type {
	case TypeTitle:
		return set("pages.title", "pages.title <> ''")
	case TypeText, TypeURL, TypeEmail, TypePhone:
		at := c.at(property.ID)
		return set(c.storedText(at), fmt.Sprintf("v%d.text_key IS NOT NULL", at))
	case TypeFiles:
		return out, &Blocker{Kind: blockCalculation, Property: property.ID,
			Reason: "files are unique by their whole list"}
	case TypeNumber, TypeUniqueID, TypeCheckbox:
		return key("num_key")
	case TypeStatus:
		if defaultID, ok := statusDefault(property.Kind); ok {
			var expr sqlFrag
			expr.push(fmt.Sprintf("COALESCE(v%d.text_key, ", c.at(property.ID))).bind(defaultID).push(")")
			out.expr, out.cond = expr, sqlTrue
			return out, nil
		}
		return key("text_key")
	case TypeSelect:
		return key("text_key")
	case TypeMultiSelect, TypePerson:
		out.kind, out.property = calcDistinctItems, property.ID
		return out, nil
	case TypeDate:
		at := c.at(property.ID)
		return set(fmt.Sprintf("v%d.date_key, v%d.date_end_key, v%d.date_day", at, at, at),
			fmt.Sprintf("v%d.date_key IS NOT NULL", at))
	case TypeCreatedTime:
		return set("pages.created_at", "1 = 1")
	case TypeLastEditedTime:
		return set("pages.updated_at", "1 = 1")
	case TypeCreatedBy:
		return set("pages.creator_id", "1 = 1")
	case TypeLastEditedBy:
		return set("pages.updated_by", "1 = 1")
	}
	out.kind = calcNothing
	return out, nil
}

// bounds is the first start and the last end of the bars, which become local days in Go: the local date must
// not step back anywhere in the span of the dates.
func (c *compiler) bounds(p *placement) (*[2]sqlFrag, *Blocker) {
	start, end, ownEnd, blocker := c.span(p)
	if blocker != nil {
		return nil, blocker
	}
	for _, property := range []*Property{p.start, p.end} {
		if property == nil {
			continue
		}
		low, high := int64(0), c.ctx.Now.UnixMilli()
		if property.Kind.Type == TypeDate {
			span, ok := c.facts.dateSpans[property.ID]
			if !ok {
				continue
			}
			low, high = span[0], span[1]
		}
		near := 50 * time.Hour
		if !localDatesAscend(time.UnixMilli(low).Add(-near), time.UnixMilli(high).Add(near), c.ctx.Location) {
			return nil, &Blocker{Kind: blockWindow, Property: property.ID,
				Reason: "the local date steps back in the span of the dates"}
		}
	}
	endProperty := p.start
	if p.end != nil {
		endProperty = p.end
	}
	startExpr, okStart := c.dateExprOf(start, p.start.ID, false)
	endExpr, okEnd := c.dateExprOf(end, endProperty.ID, ownEnd)
	if !okStart || !okEnd {
		return nil, &Blocker{Kind: blockWindow, Property: p.start.ID, Reason: reasonShifts}
	}
	return &[2]sqlFrag{startExpr.ms, endExpr.ms}, nil
}
