package databases

// Row filters and sorts on the server (spec P3 14.4, decision D-P3-2), for the API and MCP tools that
// query a database. The rules are those of @orbit/database (filter.ts, sort.ts); both engines answer the shared
// cases in packages/database/cases/.
//
// Formulas and rollups filter and sort as their result type, relations by their pages' titles.

import (
	"cmp"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// QueryContext is who reads, and when and where: "me" is UserID, relative dates count from Now, and times count
// as their day in Location.
type QueryContext struct {
	UserID   id.ID
	Now      time.Time
	Location *time.Location
	// Members: workspace members' display names by id, which person sorts compare.
	Members map[id.ID]string
	// Related: titles of the pages that relation values link to, by page id: text rules on a relation match them.
	Related map[string]string
}

// RowKey is the place of a row in the sorted order: its sort keys, then the manual order (position, then id)
// that breaks ties. A cursor holds it rather than an offset, so rows edited or deleted between two pages do not
// make the next page skip or repeat the others.
type RowKey struct {
	Keys     []*sortKey `json:"k"`
	Position int64      `json:"p"`
	ID       id.ID      `json:"i"`
}

// queryPage is one page of rows in sort order.
type queryPage struct {
	rows []DatabaseRow
	// Rows before paging, on every page.
	total int
	// The key of the last row of rows, when more rows follow it.
	next *RowKey
}

func propertiesByID(properties []Property) map[id.ID]*Property {
	byID := make(map[id.ID]*Property, len(properties))
	for i := range properties {
		byID[properties[i].ID] = &properties[i]
	}
	return byID
}

// filterRows is the rows that pass filter, in their given order.
func filterRows(rows []DatabaseRow, properties []Property, filter FilterGroup, ctx *QueryContext) []DatabaseRow {
	byID := propertiesByID(properties)
	kept := rows[:0:0]
	for _, row := range rows {
		if matchesFilter(row, filter, byID, ctx) {
			kept = append(kept, row)
		}
	}
	return kept
}

// point is a day (civil date at UTC midnight) or a time of a date value.
type point struct {
	isDay bool
	at    time.Time
}

func parsePoint(p DatePoint) (point, bool) {
	if !p.Moment {
		day, err := time.Parse(time.DateOnly, p.Text)
		return point{isDay: true, at: day}, err == nil
	}
	moment, ok := parseTimestamp(p.Text)
	return point{at: moment}, ok
}

func civilDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// day is the viewer's calendar day of the point.
func (p point) day(location *time.Location) time.Time {
	if p.isDay {
		return p.at
	}
	return civilDay(p.at.In(location))
}

// millis is milliseconds since the epoch; a day counts from its local midnight.
func (p point) millis(location *time.Location) int64 {
	if p.isDay {
		return time.Date(p.at.Year(), p.at.Month(), p.at.Day(), 0, 0, 0, 0, location).UnixMilli()
	}
	return p.at.UnixMilli()
}

// class is how a property filters and sorts. Computed types follow their result, as formulaBase and rollupBase
// of @orbit/database.
type class uint8

const (
	classText class = iota
	classNumber
	classChoice
	// classMany: multi-select options or people: contains any of the rule's ids.
	classMany
	classCheckbox
	classDate
	// classPages: related pages: text rules match their titles; they do not sort.
	classPages
	// classInert: files and buttons: only the empty rules filter them.
	classInert
)

func classOf(kind PropertyKind) class {
	switch kind.Type {
	case TypeNumber, TypeUniqueID:
		return classNumber
	case TypeSelect, TypeStatus:
		return classChoice
	case TypeMultiSelect, TypePerson, TypeCreatedBy, TypeLastEditedBy:
		return classMany
	case TypeCheckbox:
		return classCheckbox
	case TypeDate, TypeCreatedTime, TypeLastEditedTime:
		return classDate
	case TypeRelation:
		return classPages
	case TypeFiles, TypeButton:
		return classInert
	case TypeFormula:
		return formulaClass(kind.Formula.ResultType)
	case TypeRollup:
		switch rollupResult(kind.Rollup.Function) {
		case rollupList:
			return classText
		case rollupDate:
			return classDate
		}
		return classNumber
	}
	return classText
}

func formulaClass(result FormulaType) class {
	if result.Lists == 1 && result.Base == FormulaPerson {
		return classMany
	}
	if result.Lists == 1 && result.Base == FormulaPage {
		return classPages
	}
	if result.Lists > 0 {
		return classText
	}
	switch result.Base {
	case FormulaNumber:
		return classNumber
	case FormulaBoolean:
		return classCheckbox
	case FormulaDate:
		return classDate
	case FormulaPerson:
		return classMany
	case FormulaPage:
		return classPages
	}
	return classText
}

type rollupResultKind uint8

const (
	rollupList rollupResultKind = iota
	rollupDate
	rollupNumber
)

// rollupResult is rollupResult of relations.ts.
func rollupResult(function RollupFunction) rollupResultKind {
	switch function {
	case "show_original", "show_unique":
		return rollupList
	case "earliest_date", "latest_date", "date_range":
		return rollupDate
	}
	return rollupNumber
}

type cellKind uint8

const (
	cellText cellKind = iota
	cellNumber
	cellChoice
	cellChoices
	cellPeople
	cellDate
	cellChecked
	cellPages
	cellFiles
	// cellList: a rollup's show_original or show_unique result; filters, sorts and search read it joined with ", ".
	cellList
)

// cell is the non-empty value a row shows for a property, as cellOf and parseValue in values.ts.
type cell struct {
	kind   cellKind
	text   string    // cellText, cellChoice
	number float64   // cellNumber
	ids    []string  // cellChoices, cellPages, cellList
	people []id.ID   // cellPeople
	start  point     // cellDate
	end    *point    // cellDate
	files  []FileRef // cellFiles
}

// joined is the text of a text or list cell, "" for the others.
func (c *cell) joined() string {
	switch c.kind {
	case cellText:
		return c.text
	case cellList:
		return strings.Join(c.ids, ", ")
	}
	return ""
}

func cellOf(row *DatabaseRow, property *Property) *cell {
	raw, has := row.Values[property.ID.String()]
	stored := func() *cell {
		if !has {
			return nil
		}
		value, err := parseValue(property.Kind, jsonValue(raw))
		if err != nil || value == nil {
			return nil
		}
		return fromValue(*value)
	}
	moment := func(millis int64) *cell {
		return &cell{kind: cellDate, start: point{at: time.UnixMilli(millis).UTC()}}
	}
	switch property.Kind.Type {
	case TypeTitle:
		if row.Title == "" {
			return nil
		}
		return &cell{kind: cellText, text: row.Title}
	case TypeCreatedTime:
		return moment(int64(row.CreatedAt))
	case TypeLastEditedTime:
		return moment(int64(row.UpdatedAt))
	case TypeCreatedBy:
		return &cell{kind: cellPeople, people: []id.ID{row.CreatedBy}}
	case TypeLastEditedBy:
		return &cell{kind: cellPeople, people: []id.ID{row.UpdatedBy}}
	case TypeStatus:
		if c := stored(); c != nil {
			return c
		}
		for _, option := range property.Kind.Options {
			if option.Group == GroupTodo {
				return &cell{kind: cellChoice, text: option.ID}
			}
		}
		return nil
	case TypeButton:
		return nil
	case TypeFormula:
		if !has {
			return nil
		}
		return formulaCell(property.Kind.Formula.ResultType, jsonValue(raw))
	case TypeRollup:
		if !has {
			return nil
		}
		return rollupCell(property.Kind.Rollup.Function, jsonValue(raw))
	}
	return stored()
}

func fromValue(value CellValue) *cell {
	switch value.Kind {
	case CellText, CellURL:
		return &cell{kind: cellText, text: value.Text}
	case CellNumber:
		return &cell{kind: cellNumber, number: value.Number}
	case CellUniqueID:
		return &cell{kind: cellNumber, number: float64(value.UniqueID)}
	case CellChoice:
		return &cell{kind: cellChoice, text: value.Text}
	case CellChoices:
		return &cell{kind: cellChoices, ids: value.Choices}
	case CellPeople:
		return &cell{kind: cellPeople, people: value.People}
	case CellChecked:
		return &cell{kind: cellChecked}
	case CellDate:
		start, ok := parsePoint(value.Date.Start)
		if !ok {
			return nil
		}
		c := &cell{kind: cellDate, start: start}
		if value.Date.End != nil {
			if end, ok := parsePoint(*value.Date.End); ok {
				c.end = &end
			}
		}
		return c
	case CellPages:
		return &cell{kind: cellPages, ids: idStrings(value.Pages)}
	case CellFiles:
		return &cell{kind: cellFiles, files: value.Files}
	}
	return nil
}

// jsonValue is raw as a decoded JSON value: computed values are Go values, stored ones decoded JSON.
func jsonValue(raw any) any {
	switch raw.(type) {
	case nil, bool, string, json.Number, []any, map[string]any:
		return raw
	}
	return toValue(raw)
}

// formulaCell is a formula result as its base type reads it (formulaRaw of formula/values.ts): one person or
// page is a list of one, and other lists read as their items' text. An error is empty.
func formulaCell(result FormulaType, raw any) *cell {
	oneOrMany := func() []string {
		switch value := raw.(type) {
		case string:
			return []string{value}
		case []any:
			var out []string
			for _, item := range value {
				if text, ok := item.(string); ok {
					out = append(out, text)
				}
			}
			return out
		}
		return nil
	}
	switch formulaClass(result) {
	case classNumber:
		if number, ok := asF64(raw); ok {
			return &cell{kind: cellNumber, number: number}
		}
		return nil
	case classCheckbox:
		if raw == true {
			return &cell{kind: cellChecked}
		}
		return nil
	case classDate:
		return dateCell(raw)
	case classMany:
		var ids []id.ID
		for _, text := range oneOrMany() {
			if parsed, err := id.Parse(text); err == nil {
				ids = append(ids, parsed)
			}
		}
		if len(ids) == 0 {
			return nil
		}
		return &cell{kind: cellPeople, people: ids}
	case classPages:
		ids := oneOrMany()
		if len(ids) == 0 {
			return nil
		}
		return &cell{kind: cellPages, ids: ids}
	}
	var text string
	if result == formulaScalar(FormulaText) {
		text, _ = raw.(string)
	} else {
		text = itemText(raw)
	}
	if text == "" {
		return nil
	}
	return &cell{kind: cellText, text: text}
}

func dateCell(raw any) *cell {
	value, err := parseValue(PropertyKind{Type: TypeDate, Date: defaultDateConfig()}, raw)
	if err != nil || value == nil {
		return nil
	}
	return fromValue(*value)
}

// itemText is itemText of formula/values.ts.
func itemText(raw any) string {
	switch value := raw.(type) {
	case []any:
		parts := make([]string, 0, len(value))
		for _, item := range value {
			if text := itemText(item); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, ", ")
	case map[string]any:
		start, ok := value["start"].(string)
		if !ok {
			return ""
		}
		if end, ok := value["end"].(string); ok {
			return start + " → " + end
		}
		return start
	case string:
		return value
	case json.Number:
		number, err := value.Float64()
		if err != nil {
			return ""
		}
		return formatNumber(number)
	case bool:
		if value {
			return "true"
		}
		return "false"
	}
	return ""
}

// rollupCell is a rollup result: a list of texts, a number or a date.
func rollupCell(function RollupFunction, raw any) *cell {
	switch rollupResult(function) {
	case rollupList:
		list, ok := raw.([]any)
		if !ok {
			return nil
		}
		var items []string
		for _, item := range list {
			if text, ok := item.(string); ok && text != "" {
				items = append(items, text)
			}
		}
		if len(items) == 0 {
			return nil
		}
		return &cell{kind: cellList, ids: items}
	case rollupDate:
		return dateCell(raw)
	}
	if number, ok := asF64(raw); ok {
		return &cell{kind: cellNumber, number: number}
	}
	return nil
}

// matchesFilter is whether row passes group: an and group needs every child, an or group one, and an empty
// group matches every row. A rule on a property that is not in properties matches.
func matchesFilter(row DatabaseRow, group FilterGroup, properties map[id.ID]*Property, ctx *QueryContext) bool {
	if len(group.Children) == 0 {
		return true
	}
	passes := func(child FilterNode) bool {
		if child.Group != nil {
			return matchesFilter(row, *child.Group, properties, ctx)
		}
		property, ok := properties[child.Rule.PropertyID]
		return !ok || matchesRule(&row, *child.Rule, property, ctx)
	}
	if group.Op == GroupOr {
		return slices.ContainsFunc(group.Children, passes)
	}
	for _, child := range group.Children {
		if !passes(child) {
			return false
		}
	}
	return true
}

// matchesRule is matches of filter.ts: a rule without a value (null, "", []) matches every row, text compares
// ignore case, and dates compare the viewer's local days (a range by its start, except is, which matches a day
// inside the range).
func matchesRule(row *DatabaseRow, rule FilterRule, property *Property, ctx *QueryContext) bool {
	c := cellOf(row, property)
	switch rule.Operator {
	case OpIsEmpty:
		return c == nil
	case OpIsNotEmpty:
		return c != nil
	}
	value := jsonValue(rule.Value)
	switch v := value.(type) {
	case nil:
		return true
	case string:
		if v == "" {
			return true
		}
	case []any:
		if len(v) == 0 {
			return true
		}
	}
	switch classOf(property.Kind) {
	case classText, classPages:
		needle, ok := value.(string)
		if !ok {
			return true
		}
		var text string
		if c != nil && c.kind == cellPages {
			text = pageTitles(c.ids, ctx)
		} else if c != nil {
			text = c.joined()
		}
		return matchText(text, rule.Operator, needle)
	case classNumber:
		target, ok := ruleF64(value)
		if !ok {
			return true
		}
		var number *float64
		if c != nil && c.kind == cellNumber {
			number = &c.number
		}
		return matchNumber(number, rule.Operator, target)
	case classChoice:
		ids := idList(value, ctx)
		hit := c != nil && c.kind == cellChoice && slices.Contains(ids, c.text)
		if rule.Operator == OpIsNot {
			return !hit
		}
		return hit
	case classMany:
		ids := idList(value, ctx)
		hit := false
		if c != nil && c.kind == cellChoices {
			hit = slices.ContainsFunc(c.ids, func(held string) bool { return slices.Contains(ids, held) })
		} else if c != nil && c.kind == cellPeople {
			hit = slices.ContainsFunc(c.people, func(held id.ID) bool { return slices.Contains(ids, held.String()) })
		}
		if rule.Operator == OpNotContains || rule.Operator == OpIsNot {
			return !hit
		}
		return hit
	case classCheckbox:
		ticked, ok := value.(bool)
		return !ok || (c != nil) == ticked
	case classDate:
		text, ok := value.(string)
		if !ok {
			return true
		}
		target, ok := ruleDay(text, ctx)
		if !ok {
			return true
		}
		return matchDate(c, rule.Operator, target, ctx)
	}
	return true
}

// pageTitles is the titles of the related pages the reader can see, joined with ", "; an empty title reads
// "Untitled" (relatedTitle of relations.ts).
func pageTitles(ids []string, ctx *QueryContext) string {
	var titles []string
	for _, pageID := range ids {
		if title, ok := ctx.Related[pageID]; ok {
			if title == "" {
				title = "Untitled"
			}
			titles = append(titles, title)
		}
	}
	return strings.Join(titles, ", ")
}

// ruleF64 is a rule value as a float64: any JSON number.
func ruleF64(value any) (float64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := number.Float64()
	return parsed, err == nil
}

func matchText(text string, operator FilterOperator, needle string) bool {
	text, needle = strings.ToLower(text), strings.ToLower(needle)
	switch operator {
	case OpEquals:
		return text == needle
	case OpNotEquals:
		return text != needle
	case OpContains:
		return strings.Contains(text, needle)
	case OpNotContains:
		return !strings.Contains(text, needle)
	case OpStartsWith:
		return strings.HasPrefix(text, needle)
	case OpEndsWith:
		return strings.HasSuffix(text, needle)
	}
	return true
}

// matchNumber: an empty number fails every comparison except !=.
func matchNumber(number *float64, operator FilterOperator, target float64) bool {
	if number == nil {
		return operator == OpNe
	}
	n := *number
	switch operator {
	case OpEq:
		return n == target
	case OpNe:
		return n != target
	case OpGt:
		return n > target
	case OpLt:
		return n < target
	case OpGe:
		return n >= target
	case OpLe:
		return n <= target
	}
	return true
}

func matchDate(c *cell, operator FilterOperator, target time.Time, ctx *QueryContext) bool {
	if c == nil || c.kind != cellDate {
		return false
	}
	startDay := c.start.day(ctx.Location)
	switch operator {
	case OpIs:
		endDay := startDay
		if c.end != nil {
			endDay = c.end.day(ctx.Location)
		}
		return !target.Before(startDay) && !endDay.Before(target)
	case OpBefore:
		return startDay.Before(target)
	case OpAfter:
		return startDay.After(target)
	case OpOnOrBefore:
		return !startDay.After(target)
	case OpOnOrAfter:
		return !startDay.Before(target)
	}
	return true
}

// addMonths adds months: the day clamps to the month's last day (Jan 31 + 1 month = Feb 28).
func addMonths(day time.Time, months int) time.Time {
	first := time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, months, 0)
	last := first.AddDate(0, 1, -1).Day()
	return first.AddDate(0, 0, min(day.Day(), last)-1)
}

// ruleDay is the local day a rule names: a relative name counted from ctx.Now, or a date or a time.
func ruleDay(value string, ctx *QueryContext) (time.Time, bool) {
	today := civilDay(ctx.Now.In(ctx.Location))
	switch value {
	case "today":
		return today, true
	case "tomorrow":
		return today.AddDate(0, 0, 1), true
	case "yesterday":
		return today.AddDate(0, 0, -1), true
	case "one_week_ago":
		return today.AddDate(0, 0, -7), true
	case "one_week_from_now":
		return today.AddDate(0, 0, 7), true
	case "one_month_ago":
		return addMonths(today, -1), true
	case "one_month_from_now":
		return addMonths(today, 1), true
	}
	date, ok := ParseDatePoint(value)
	if !ok {
		return time.Time{}, false
	}
	p, ok := parsePoint(date)
	if !ok {
		return time.Time{}, false
	}
	return p.day(ctx.Location), true
}

// idList is the option or user ids of a rule, with "me" (alone or in the list) as the viewer.
func idList(value any, ctx *QueryContext) []string {
	one := func(item any) (string, bool) {
		text, ok := item.(string)
		if ok && text == "me" {
			return ctx.UserID.String(), true
		}
		return text, ok
	}
	if items, ok := value.([]any); ok {
		var out []string
		for _, item := range items {
			if text, ok := one(item); ok {
				out = append(out, text)
			}
		}
		return out
	}
	if text, ok := one(value); ok {
		return []string{text}
	}
	return nil
}

type sortKeyKind uint8

const (
	keyNumber sortKeyKind = iota
	keyText
	// keyOrder: option positions of a multi-select, compared item by item.
	keyOrder
)

// sortKey is a sort key; nil (an empty value) sorts last in both directions.
type sortKey struct {
	kind   sortKeyKind
	number float64
	text   string
	order  []int
}

// sortKeyJSON is a sort key in a cursor: exactly one field is set.
type sortKeyJSON struct {
	Number *float64 `json:"n,omitempty"`
	Text   *string  `json:"t,omitempty"`
	Order  []int    `json:"o,omitempty"`
}

func (k *sortKey) MarshalJSON() ([]byte, error) {
	var out sortKeyJSON
	switch k.kind {
	case keyNumber:
		out.Number = &k.number
	case keyText:
		out.Text = &k.text
	case keyOrder:
		out.Order = nonNil(k.order)
	}
	return json.Marshal(out)
}

func (k *sortKey) UnmarshalJSON(data []byte) error {
	var in sortKeyJSON
	if err := json.Unmarshal(data, &in); err != nil {
		return err
	}
	switch {
	case in.Number != nil && in.Text == nil && in.Order == nil:
		*k = sortKey{kind: keyNumber, number: *in.Number}
	case in.Text != nil && in.Number == nil && in.Order == nil:
		*k = sortKey{kind: keyText, text: *in.Text}
	case in.Order != nil && in.Number == nil && in.Text == nil:
		*k = sortKey{kind: keyOrder, order: in.Order}
	default:
		return errors.New("a sort key holds one of n, t and o")
	}
	return nil
}

// sortPage is rows ordered by sorts (sortRows of sort.ts): at most limit of them, the first one strictly after
// after. Empty values sort last in both directions, options by their order in the config, people by display
// name, texts by their first sortTextRunes characters, unticked checkboxes before ticked ones, dates by their
// start, files by their count; relations do not sort. Ties fall back to the manual order (position, then id).
// Sorts on unknown properties are skipped. A cursor key of other sorts is ErrInvalidCursor.
func sortPage(rows []DatabaseRow, properties []Property, sorts []ViewSort, ctx *QueryContext, after *RowKey,
	limit int) (queryPage, error) {
	byID := propertiesByID(properties)
	var active []*Property
	var descending []bool
	for _, sort := range sorts {
		if property, ok := byID[sort.PropertyID]; ok {
			active = append(active, property)
			descending = append(descending, sort.Direction == SortDesc)
		}
	}
	if after != nil && len(after.Keys) != len(active) {
		return queryPage{}, ErrInvalidCursor
	}
	type keyed struct {
		key RowKey
		row DatabaseRow
	}
	list := make([]keyed, len(rows))
	for i := range rows {
		keys := make([]*sortKey, len(active))
		for j, property := range active {
			keys[j] = sortKeyOf(&rows[i], property, ctx)
		}
		list[i] = keyed{key: RowKey{Keys: keys, Position: rows[i].Position, ID: rows[i].ID}, row: rows[i]}
	}
	slices.SortFunc(list, func(left, right keyed) int { return compareRows(&left.key, &right.key, descending) })
	total := len(list)
	start := 0
	if after != nil {
		start, _ = slices.BinarySearchFunc(list, after, func(item keyed, after *RowKey) int {
			if compareRows(&item.key, after, descending) > 0 {
				return 1
			}
			return -1
		})
	}
	end := min(start+limit, total)
	page := queryPage{rows: make([]DatabaseRow, 0, end-start), total: total}
	for _, item := range list[start:end] {
		page.rows = append(page.rows, item.row)
	}
	if end < total && end > start {
		next := list[end-1].key
		page.next = &next
	}
	return page, nil
}

// compareRows orders two row keys of the same sorts.
func compareRows(left, right *RowKey, descending []bool) int {
	for j, desc := range descending {
		l, r := left.Keys[j], right.Keys[j]
		var order int
		switch {
		case l == nil && r == nil:
		case l == nil:
			return 1
		case r == nil:
			return -1
		default:
			order = compareKeys(l, r)
		}
		if order != 0 {
			if desc {
				return -order
			}
			return order
		}
	}
	if left.Position != right.Position {
		return cmp.Compare(left.Position, right.Position)
	}
	return strings.Compare(left.ID.String(), right.ID.String())
}

func sortKeyOf(row *DatabaseRow, property *Property, ctx *QueryContext) *sortKey {
	c := cellOf(row, property)
	k := classOf(property.Kind)
	if k == classCheckbox {
		if c != nil {
			return &sortKey{kind: keyNumber, number: 1}
		}
		return &sortKey{kind: keyNumber}
	}
	if k == classPages || k == classInert {
		if c != nil && c.kind == cellFiles {
			return &sortKey{kind: keyNumber, number: float64(len(c.files))}
		}
		return nil
	}
	if c == nil {
		return nil
	}
	switch c.kind {
	case cellText, cellList:
		return textKey(c.joined())
	case cellNumber:
		return &sortKey{kind: keyNumber, number: c.number}
	case cellPeople:
		var names []string
		for _, person := range c.people {
			if name := ctx.Members[person]; name != "" {
				names = append(names, name)
			}
		}
		if len(names) == 0 {
			return nil
		}
		return textKey(strings.Join(names, ", "))
	case cellChoice:
		if at := optionPosition(property.Kind, c.text); at >= 0 {
			return &sortKey{kind: keyNumber, number: float64(at)}
		}
		return nil
	case cellChoices:
		var order []int
		for _, choice := range c.ids {
			if at := optionPosition(property.Kind, choice); at >= 0 {
				order = append(order, at)
			}
		}
		if len(order) == 0 {
			return nil
		}
		return &sortKey{kind: keyOrder, order: order}
	case cellDate:
		return &sortKey{kind: keyNumber, number: float64(c.start.millis(ctx.Location))}
	}
	return nil
}

// sortTextRunes is how much of a text a sort compares. A cursor holds the sort keys of its last row, so a cut key
// keeps every cursor under maxCursorChars (TestCursorOfTheLongestKeysFitsTheLimit); texts that share their first
// sortTextRunes characters keep the manual order.
const sortTextRunes = 64

// textKey is the sort key of text: its first sortTextRunes characters, for every row alike.
func textKey(text string) *sortKey { return &sortKey{kind: keyText, text: sortText(text)} }

// sortText is the part of text that a sort compares: its first sortTextRunes characters. The stored text_key
// (TextKey) is made from the same part, so both engines give one order.
func sortText(text string) string {
	runes := 0
	for at := range text {
		if runes == sortTextRunes {
			return text[:at]
		}
		runes++
	}
	return text
}

func optionPosition(kind PropertyKind, optionID string) int {
	if !kind.HasOptions() {
		return -1
	}
	return slices.IndexFunc(kind.Options, func(option StatusOption) bool { return option.ID == optionID })
}

func compareKeys(left, right *sortKey) int {
	switch {
	case left.kind == keyNumber && right.kind == keyNumber:
		if left.number < right.number {
			return -1
		}
		if left.number > right.number {
			return 1
		}
		return 0
	case left.kind == keyText && right.kind == keyText:
		return compareText(left.text, right.text)
	case left.kind == keyOrder && right.kind == keyOrder:
		return slices.Compare(left.order, right.order)
	}
	return 0
}

// compareText is a text order close to Intl.Collator(locale, {sensitivity: 'base', numeric: true}): letter case
// is ignored and digit runs compare as numbers ("Item 2" before "Item 10"). Accents count (the collator ignores
// them), so the shared cases use ASCII text.
func compareText(left, right string) int {
	for {
		switch {
		case left == "" && right == "":
			return 0
		case left == "":
			return -1
		case right == "":
			return 1
		}
		a, aSize := utf8.DecodeRuneInString(left)
		b, bSize := utf8.DecodeRuneInString(right)
		if isASCIIDigit(a) && isASCIIDigit(b) {
			var aRun, bRun string
			aRun, left = digitRun(left)
			bRun, right = digitRun(right)
			aRun, bRun = strings.TrimLeft(aRun, "0"), strings.TrimLeft(bRun, "0")
			if order := compareInts(len(aRun), len(bRun)); order != 0 {
				return order
			}
			if order := strings.Compare(aRun, bRun); order != 0 {
				return order
			}
			continue
		}
		left, right = left[aSize:], right[bSize:]
		if order := strings.Compare(strings.ToLower(string(a)), strings.ToLower(string(b))); order != 0 {
			return order
		}
	}
}

func isASCIIDigit(r rune) bool { return r >= '0' && r <= '9' }

func digitRun(s string) (run, rest string) {
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	return s[:end], s[end:]
}

func compareInts(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// text is the ISO day (2026-11-05) or time (2026-11-05T10:00:00Z).
func (p point) text() string {
	if p.isDay {
		return p.at.Format(time.DateOnly)
	}
	return p.at.UTC().Format(time.RFC3339Nano)
}

// secondText is text with a time to the second, as stored date values are.
func (p point) secondText() string {
	if p.isDay {
		return p.at.Format(time.DateOnly)
	}
	return p.at.UTC().Format("2006-01-02T15:04:05Z")
}

// Search is the search of applyView (view.ts): a row matches when the display text of its title or of a property
// the view shows contains the term, ignoring case.
type Search struct {
	term       string
	properties []*Property
}

// newSearch is nil for a term that is empty after trimming. A board, a calendar and a gallery show their
// card_properties; other views every column that is not hidden, and a property with no column (repairConfig
// appends it as a visible one).
func newSearch(term string, viewType ViewType, config ViewConfig, properties []Property) *Search {
	term = strings.ToLower(strings.TrimSpace(term))
	if term == "" {
		return nil
	}
	cards := viewType == ViewBoard || viewType == ViewCalendar || viewType == ViewGallery
	shown := func(property *Property) bool {
		if cards {
			return slices.Contains(config.CardProperties, property.ID)
		}
		return !slices.ContainsFunc(config.Columns, func(column ViewColumn) bool {
			return column.PropertyID == property.ID && column.Hidden
		})
	}
	search := &Search{term: term}
	for i := range properties {
		if properties[i].Kind.Type == TypeTitle || shown(&properties[i]) {
			search.properties = append(search.properties, &properties[i])
		}
	}
	return search
}

// key is the term and the searched properties, for a cursor's hash.
func (s *Search) key() any {
	ids := make([]string, len(s.properties))
	for i, property := range s.properties {
		ids[i] = property.ID.String()
	}
	return []any{s.term, ids}
}

func (s *Search) matches(row *DatabaseRow, ctx *QueryContext) bool {
	for _, property := range s.properties {
		if strings.Contains(strings.ToLower(searchCellText(row, property, ctx)), s.term) {
			return true
		}
	}
	return false
}

// searchCellText is the text a search matches, as displayText of values.ts, except that numbers read as their
// plain text (1234.5) and dates as their ISO day or time (2026-11-05 → 2026-11-07): the server has no locale to
// format them.
func searchCellText(row *DatabaseRow, property *Property, ctx *QueryContext) string {
	c := cellOf(row, property)
	if c == nil {
		return ""
	}
	name := func(optionID string) string {
		for _, option := range kindOptions(property.Kind) {
			if option.ID == optionID {
				return option.Name
			}
		}
		return ""
	}
	switch c.kind {
	case cellText, cellList:
		return c.joined()
	case cellNumber:
		if property.Kind.Type == TypeUniqueID {
			return uniqueIDText(property.Kind, int64(c.number))
		}
		return formatNumber(c.number)
	case cellChoice:
		return name(c.text)
	case cellChoices:
		names := make([]string, len(c.ids))
		for i, choice := range c.ids {
			names[i] = name(choice)
		}
		return strings.Join(names, ", ")
	case cellPeople:
		var names []string
		for _, person := range c.people {
			if name := ctx.Members[person]; name != "" {
				names = append(names, name)
			}
		}
		return strings.Join(names, ", ")
	case cellDate:
		if c.end != nil {
			return c.start.text() + " → " + c.end.text()
		}
		return c.start.text()
	case cellChecked:
		return "true"
	case cellPages:
		return pageTitles(c.ids, ctx)
	case cellFiles:
		names := make([]string, len(c.files))
		for i, file := range c.files {
			names[i] = file.Name
		}
		return strings.Join(names, ", ")
	}
	return ""
}
