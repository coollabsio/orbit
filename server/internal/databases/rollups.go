package databases

// Rollup properties (spec P3 11.5), a value computed on read from one property of the pages a
// relation of the same row links to. Only related pages the reader can read count (the relation pass already
// left the others out).
//
// Result shapes in values: a number for the count, percent (0 to 1), number and checkbox functions; a date value
// {start, end} for the date functions; a list of display texts for show_original and show_unique. An empty
// result is left out, as an empty stored value.

import (
	"context"
	"database/sql"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// rollupClass is what a property's values are, for the functions that need numbers, dates or checkboxes.
type rollupClass uint8

const (
	rollupNumberClass rollupClass = iota
	rollupDateClass
	rollupCheckboxClass
	rollupOtherClass
	// rollupAnyClass: a formula, whose result type is only known when it runs.
	rollupAnyClass
)

func (f RollupFunction) fits(class rollupClass) bool {
	var needs rollupClass
	switch f {
	case "sum", "average", "median", "min", "max", "range":
		needs = rollupNumberClass
	case "earliest_date", "latest_date", "date_range":
		needs = rollupDateClass
	case "checked", "unchecked", "percent_checked", "percent_unchecked":
		needs = rollupCheckboxClass
	default:
		return true
	}
	return class == needs || class == rollupAnyClass
}

func (f RollupFunction) resultClass() rollupClass {
	switch rollupResult(f) {
	case rollupList:
		return rollupOtherClass
	case rollupDate:
		return rollupDateClass
	}
	return rollupNumberClass
}

func rollupClassOf(kind PropertyKind) rollupClass {
	switch kind.Type {
	case TypeNumber, TypeUniqueID:
		return rollupNumberClass
	case TypeDate, TypeCreatedTime, TypeLastEditedTime:
		return rollupDateClass
	case TypeCheckbox:
		return rollupCheckboxClass
	case TypeRollup:
		return kind.Rollup.Function.resultClass()
	case TypeFormula:
		return rollupAnyClass
	}
	return rollupOtherClass
}

// rollupsCheck checks a rollup config of a property of databaseID: the relation is a relation property of the
// database, the target property exists in its target and fits the function, and a rollup over a rollup goes one
// level deep only (spec 11.5).
func rollupsCheck(ctx context.Context, tx *sql.Tx, databaseID id.ID, properties []Property,
	config *RollupConfig) error {
	relation := findProperty(properties, config.RelationPropertyID)
	if relation == nil || relation.Kind.Type != TypeRelation {
		return fieldError("config.relation_property_id")
	}
	targets := properties
	if relation.Kind.Relation.DatabaseID != databaseID {
		var err error
		if targets, err = propertiesInTx(ctx, tx, relation.Kind.Relation.DatabaseID); err != nil {
			return err
		}
	}
	target := findProperty(targets, config.TargetPropertyID)
	if target == nil {
		return fieldError("config.target_property_id")
	}
	if !config.Function.fits(rollupClassOf(target.Kind)) {
		return fieldError("config.function")
	}
	if target.Kind.Type == TypeRollup {
		inner := target.Kind.Rollup
		innerRelation := findProperty(targets, inner.RelationPropertyID)
		if innerRelation == nil || innerRelation.Kind.Type != TypeRelation {
			return nil
		}
		deeper, err := propertiesInTx(ctx, tx, innerRelation.Kind.Relation.DatabaseID)
		if err != nil {
			return err
		}
		for _, property := range deeper {
			if property.ID == inner.TargetPropertyID && property.Kind.Type == TypeRollup {
				return fieldError("config.target_property_id")
			}
		}
	}
	return nil
}

type rollupItemKind uint8

const (
	rollupItemText rollupItemKind = iota
	rollupItemNumber
	rollupItemDate
	rollupItemChecked
)

// rollupItem is one value of a related page, as the functions see it. A date keeps its ISO start and end, as
// stored.
type rollupItem struct {
	kind   rollupItemKind
	text   string
	number float64
	end    *string
}

func (i rollupItem) String() string {
	switch i.kind {
	case rollupItemNumber:
		return numberText(i.number)
	case rollupItemDate:
		if i.end != nil {
			return i.text + "/" + *i.end
		}
		return i.text
	case rollupItemChecked:
		return "true"
	}
	return i.text
}

func numberText(number float64) string {
	if number == math.Trunc(number) && math.Abs(number) < 1e15 {
		// format!("{:.0}"): -0.0 is "-0".
		return strconv.FormatFloat(number, 'f', 0, 64)
	}
	return formatNumber(number)
}

// rollupTarget is the target database of a rollup: its properties and rows (with their computed values).
type rollupTarget struct {
	properties []Property
	rows       map[string]*DatabaseRow
	computed   Computed
}

// linkedLoad is how many linked target rows a rollup reads by id; above it, it reads the whole target database.
const linkedLoad = 2_000

// rollupRelation is the relation of a rollup property, or nil when it has none.
func rollupRelation(properties []Property, property Property) *Property {
	if property.Kind.Type != TypeRollup {
		return nil
	}
	relation := findProperty(properties, property.Kind.Rollup.RelationPropertyID)
	if relation == nil || relation.Kind.Type != TypeRelation {
		return nil
	}
	return relation
}

// fillRollups puts the rollup values of rows into their Values, except the served ones, which hold their stored
// value. The relation values are already there. Each target database is loaded once, with only the rows that the
// rollups' relations of the computed rows link to, and computed one level deeper.
func fillRollups(ctx context.Context, tx *sql.Tx, scope ComputeScope, properties []Property, rows []DatabaseRow,
	depth int, stored bool, served map[servedKey]bool) error {
	linked := map[id.ID]map[string]bool{}
	for _, property := range properties {
		relation := rollupRelation(properties, property)
		if relation == nil {
			continue
		}
		targetID, key := relation.Kind.Relation.DatabaseID, relation.ID.String()
		for r := range rows {
			if served[servedKey{rows[r].ID, property.ID}] {
				continue
			}
			if linked[targetID] == nil {
				linked[targetID] = map[string]bool{}
			}
			for _, pageID := range stringList(rows[r].Values[key]) {
				linked[targetID][pageID] = true
			}
		}
	}
	targets := map[id.ID]*rollupTarget{}
	var members map[string]string
	for _, property := range properties {
		relation := rollupRelation(properties, property)
		if relation == nil {
			continue
		}
		config := property.Kind.Rollup
		targetID := relation.Kind.Relation.DatabaseID
		if _, computes := linked[targetID]; !computes {
			continue
		}
		target, ok := targets[targetID]
		if !ok {
			targetProperties, err := propertiesInTx(ctx, tx, targetID)
			if err != nil {
				return err
			}
			var targetRows []DatabaseRow
			if ids := linked[targetID]; len(ids) > linkedLoad {
				targetRows, err = rowsInTx(ctx, tx, targetID, nil)
			} else {
				targetRows, err = rowsAmong(ctx, tx, targetID, slices.Sorted(maps.Keys(ids)))
			}
			if err != nil {
				return err
			}
			computed, err := fillNested(ctx, tx, scope, targetID, targetProperties, targetRows, depth, stored)
			if err != nil {
				return err
			}
			target = &rollupTarget{properties: targetProperties, rows: make(map[string]*DatabaseRow, len(targetRows)),
				computed: computed}
			for i := range targetRows {
				target.rows[targetRows[i].ID.String()] = &targetRows[i]
			}
			targets[targetID] = target
		}
		targetProperty := findProperty(target.properties, config.TargetPropertyID)
		if targetProperty == nil {
			continue
		}
		if members == nil && peopleValues(targetProperty.Kind) {
			var err error
			if members, err = memberNames(ctx, tx, scope.WorkspaceID); err != nil {
				return err
			}
		}
		relationKey := config.RelationPropertyID.String()
		key := property.ID.String()
		for r := range rows {
			row := &rows[r]
			if served[servedKey{row.ID, property.ID}] {
				continue
			}
			var pages [][]rollupItem
			for _, pageID := range stringList(row.Values[relationKey]) {
				if page, ok := target.rows[pageID]; ok {
					pages = append(pages, rollupItems(*targetProperty, page, target.computed, members))
				}
			}
			if value, ok := rollupCompute(config.Function, pages); ok {
				row.Values[key] = value
			} else {
				delete(row.Values, key)
			}
		}
	}
	return nil
}

// stringList is the strings of a JSON array value (items that are not strings are left out).
func stringList(raw any) []string {
	switch list := raw.(type) {
	case []string:
		return list
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}

func peopleValues(kind PropertyKind) bool {
	return kind.Type == TypePerson || kind.Type == TypeCreatedBy || kind.Type == TypeLastEditedBy
}

func memberNames(ctx context.Context, tx *sql.Tx, workspaceID id.ID) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT users.id AS id, users.display_name AS name FROM memberships "+
		"JOIN users ON users.id = memberships.user_id WHERE memberships.workspace_id = $1", workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var userID, name string
		if err := rows.Scan(&userID, &name); err != nil {
			return nil, err
		}
		out[userID] = name
	}
	return out, rows.Err()
}

func momentItem(time timestamp.Millis) rollupItem {
	return rollupItem{kind: rollupItemDate, text: time.String()}
}

// rollupItems is the values of property on one related page.
func rollupItems(property Property, page *DatabaseRow, computed Computed, members map[string]string) []rollupItem {
	name := func(userID id.ID) string { return members[userID.String()] }
	text := func(text string) []rollupItem {
		if text == "" {
			return nil
		}
		return []rollupItem{{kind: rollupItemText, text: text}}
	}
	raw, present := page.Values[property.ID.String()]
	kind := property.Kind
	switch kind.Type {
	case TypeTitle:
		return text(page.Title)
	case TypeCreatedTime:
		return []rollupItem{momentItem(page.CreatedAt)}
	case TypeLastEditedTime:
		return []rollupItem{momentItem(page.UpdatedAt)}
	case TypeCreatedBy:
		return text(name(page.CreatedBy))
	case TypeLastEditedBy:
		return text(name(page.UpdatedBy))
	case TypeRelation:
		var out []rollupItem
		for _, pageID := range stringList(raw) {
			if related, ok := computed.RelatedPages[pageID]; ok {
				out = append(out, text(related.Title)...)
			}
		}
		return out
	}
	if !present {
		return nil
	}
	value, err := parseValue(kind, raw)
	if err != nil {
		// Computed values (rollups, formulas) have their own shapes.
		return jsonItems(raw)
	}
	if value == nil {
		return nil
	}
	switch value.Kind {
	case CellText, CellURL:
		return text(value.Text)
	case CellNumber:
		return []rollupItem{{kind: rollupItemNumber, number: value.Number}}
	case CellChoices:
		var out []rollupItem
		for _, choice := range value.Choices {
			out = append(out, text(displayText(kind, CellValue{Kind: CellChoice, Text: choice}))...)
		}
		return out
	case CellPeople:
		var out []rollupItem
		for _, userID := range value.People {
			out = append(out, text(name(userID))...)
		}
		return out
	case CellDate:
		item := rollupItem{kind: rollupItemDate, text: value.Date.Start.Text}
		if value.Date.End != nil {
			end := value.Date.End.Text
			item.end = &end
		}
		return []rollupItem{item}
	case CellChecked:
		return []rollupItem{{kind: rollupItemChecked}}
	}
	return text(displayText(kind, *value))
}

// jsonItems is the items of a computed value: a number, a text, a boolean, a date value or a list of these.
func jsonItems(raw any) []rollupItem {
	switch value := raw.(type) {
	case string:
		if value != "" {
			return []rollupItem{{kind: rollupItemText, text: value}}
		}
	case bool:
		if value {
			return []rollupItem{{kind: rollupItemChecked}}
		}
	case []any:
		var out []rollupItem
		for _, item := range value {
			out = append(out, jsonItems(item)...)
		}
		return out
	case []string:
		var out []rollupItem
		for _, item := range value {
			out = append(out, jsonItems(item)...)
		}
		return out
	case map[string]any:
		start, ok := value["start"].(string)
		if !ok {
			return nil
		}
		item := rollupItem{kind: rollupItemDate, text: start}
		if end, ok := value["end"].(string); ok {
			item.end = &end
		}
		return []rollupItem{item}
	default:
		if number, ok := asF64(raw); ok {
			return []rollupItem{{kind: rollupItemNumber, number: number}}
		}
	}
	return nil
}

// rollupDateJSON: a range of a day and a moment is shown as days.
func rollupDateJSON(start string, end *string) map[string]any {
	day := func(text string) string {
		if len(text) > 10 {
			return text[:10]
		}
		return text
	}
	if end != nil && len(start) != len(*end) {
		start = day(start)
		short := day(*end)
		end = &short
	}
	var endValue any
	if end != nil {
		endValue = *end
	}
	return map[string]any{"start": start, "end": endValue}
}

// floatValue is a float64 as a JSON value: a non-finite number is null.
func floatValue(number float64) any {
	if math.IsInf(number, 0) || math.IsNaN(number) {
		return nil
	}
	return jsonx.Float(number)
}

// rollupCompute is the result of function over the items of each related page; ok false is empty.
func rollupCompute(function RollupFunction, pages [][]rollupItem) (any, bool) {
	var all []rollupItem
	for _, items := range pages {
		all = append(all, items...)
	}
	count := func(n int) (any, bool) { return int64(n), true }
	ratio := func(n int) (any, bool) {
		if len(pages) == 0 {
			return jsonx.Float(0), true
		}
		return floatValue(float64(n) / float64(len(pages))), true
	}
	empty, checked := 0, 0
	for _, items := range pages {
		if len(items) == 0 {
			empty++
		}
		for _, item := range items {
			if item.kind == rollupItemChecked {
				checked++
				break
			}
		}
	}
	var numbers []float64
	var starts, ends []string
	for _, item := range all {
		switch item.kind {
		case rollupItemNumber:
			if !math.IsInf(item.number, 0) && !math.IsNaN(item.number) {
				numbers = append(numbers, item.number)
			}
		case rollupItemDate:
			starts = append(starts, item.text)
			if item.end != nil {
				ends = append(ends, *item.end)
			} else {
				ends = append(ends, item.text)
			}
		}
	}
	// Total order: -0.0 sorts before 0.0.
	sort.SliceStable(numbers, func(a, b int) bool {
		x, y := numbers[a], numbers[b]
		if x == y {
			return math.Signbit(x) && !math.Signbit(y)
		}
		return x < y
	})
	minString := func(list []string) (string, bool) {
		if len(list) == 0 {
			return "", false
		}
		out := list[0]
		for _, text := range list[1:] {
			if text < out {
				out = text
			}
		}
		return out, true
	}
	maxString := func(list []string) (string, bool) {
		if len(list) == 0 {
			return "", false
		}
		out := list[0]
		for _, text := range list[1:] {
			if text > out {
				out = text
			}
		}
		return out, true
	}
	switch function {
	case "show_original", "show_unique":
		seen := map[string]bool{}
		var texts []string
		for _, item := range all {
			text := item.String()
			if function == "show_unique" {
				if seen[text] {
					continue
				}
				seen[text] = true
			}
			texts = append(texts, text)
		}
		if len(texts) == 0 {
			return nil, false
		}
		return texts, true
	case "count_all":
		return count(len(pages))
	case "count_values":
		return count(len(all))
	case "count_unique":
		unique := map[string]bool{}
		for _, item := range all {
			unique[item.String()] = true
		}
		return count(len(unique))
	case "count_empty":
		return count(empty)
	case "count_not_empty":
		return count(len(pages) - empty)
	case "percent_empty":
		return ratio(empty)
	case "percent_not_empty":
		return ratio(len(pages) - empty)
	case "sum":
		total := 0.0
		for _, number := range numbers {
			total += number
		}
		return floatValue(total), true
	case "average":
		if len(numbers) == 0 {
			return nil, false
		}
		// The sum starts at -0.0.
		total := math.Copysign(0, -1)
		for _, number := range numbers {
			total += number
		}
		return floatValue(total / float64(len(numbers))), true
	case "median":
		if len(numbers) == 0 {
			return nil, false
		}
		middle := len(numbers) / 2
		if len(numbers)%2 == 0 {
			return floatValue((numbers[middle-1] + numbers[middle]) / 2), true
		}
		return floatValue(numbers[middle]), true
	case "min":
		if len(numbers) == 0 {
			return nil, false
		}
		return floatValue(numbers[0]), true
	case "max":
		if len(numbers) == 0 {
			return nil, false
		}
		return floatValue(numbers[len(numbers)-1]), true
	case "range":
		if len(numbers) == 0 {
			return nil, false
		}
		return floatValue(numbers[len(numbers)-1] - numbers[0]), true
	case "earliest_date":
		start, ok := minString(starts)
		if !ok {
			return nil, false
		}
		return rollupDateJSON(start, nil), true
	case "latest_date":
		end, ok := maxString(ends)
		if !ok {
			return nil, false
		}
		return rollupDateJSON(end, nil), true
	case "date_range":
		start, ok := minString(starts)
		end, _ := maxString(ends)
		if !ok {
			return nil, false
		}
		if end == start {
			return rollupDateJSON(start, nil), true
		}
		return rollupDateJSON(start, &end), true
	case "checked":
		return count(checked)
	case "unchecked":
		return count(len(pages) - checked)
	case "percent_checked":
		return ratio(checked)
	case "percent_unchecked":
		return ratio(len(pages) - checked)
	}
	return nil, false
}

// rollupText is a rollup result as export text: numbers as written (percent functions as 50%), dates as ISO
// 8601 (start/end for a range), lists joined with ", ".
func rollupText(config RollupConfig, value any) string {
	if number, ok := asF64(value); ok {
		switch config.Function {
		case "percent_empty", "percent_not_empty", "percent_checked", "percent_unchecked":
			return numberText(math.Round(number*1000)/10) + "%"
		}
		return numberText(number)
	}
	items := jsonItems(value)
	texts := make([]string, len(items))
	for i, item := range items {
		texts[i] = item.String()
	}
	return strings.Join(texts, ", ")
}
