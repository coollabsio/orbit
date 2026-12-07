package taskfilter

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// errOf turns a *FilterError into an error without the typed-nil trap.
func errOf(e *FilterError) error {
	if e == nil {
		return nil
	}
	return e
}

// ParseFilter parses and validates a filter received as JSON (a decoded JSON value, see DecodeValue). Paths
// start with `filter`. The error is a *FilterError.
func ParseFilter(value any) (FilterGroup, error) {
	value, err := canonicalValue(value)
	if err != nil {
		return FilterGroup{}, invalid("filter", "must be a filter group")
	}
	group, fe := parseGroup(value, "filter", 0)
	if fe != nil {
		return FilterGroup{}, fe
	}
	if err := ValidateFilter(group); err != nil {
		return FilterGroup{}, err
	}
	return group, nil
}

// ParseViewState parses and validates stored or received view state JSON.
func ParseViewState(text string) (ViewState, error) {
	value, err := DecodeValue([]byte(text))
	if err != nil {
		return ViewState{}, invalid("", "is not valid JSON")
	}
	return ParseViewStateValue(value)
}

// ParseViewStateValue is ParseViewState for an already parsed JSON value.
func ParseViewStateValue(value any) (ViewState, error) {
	value, err := canonicalValue(value)
	if err != nil {
		return ViewState{}, invalid("", "must be an object with filter and display")
	}
	object, ok := asObject(value)
	if !ok {
		return ViewState{}, invalid("", "must be an object with filter and display")
	}
	if key, found := firstKeyNotIn(object, "filter", "display"); found {
		return ViewState{}, invalid(key, "is not a view state field")
	}
	filter, ok := object["filter"]
	if !ok {
		return ViewState{}, invalid("filter", "is required")
	}
	display, ok := object["display"]
	if !ok {
		return ViewState{}, invalid("display", "is required")
	}
	group, fe := parseGroup(filter, "filter", 0)
	if fe != nil {
		return ViewState{}, fe
	}
	options, fe := parseDisplay(display)
	if fe != nil {
		return ViewState{}, fe
	}
	state := ViewState{Filter: group, Display: options}
	if err := ValidateViewState(state); err != nil {
		return ViewState{}, err
	}
	return state, nil
}

func parseGroup(value any, path string, nesting int) (FilterGroup, *FilterError) {
	if nesting > MaxNesting {
		return FilterGroup{}, invalid(path, "filter groups are nested too deeply")
	}
	object, ok := asObject(value)
	if !ok {
		return FilterGroup{}, invalid(path, "must be a filter group")
	}
	if key, found := firstKeyNotIn(object, "op", "children"); found {
		return FilterGroup{}, invalid(path+"."+key, "is not a filter group field")
	}
	op, fe := required(object, path, "op", "must be and or or", enumDecoder(groupOps))
	if fe != nil {
		return FilterGroup{}, fe
	}
	children, ok := asArray(object["children"])
	if !ok {
		return FilterGroup{}, invalid(path+".children", "must be an array")
	}
	nodes := make([]FilterNode, 0, min(len(children), MaxConditions+1))
	for index, child := range children {
		childPath := fmt.Sprintf("%s.children[%d]", path, index)
		node, isObject := asObject(child)
		_, hasOp := node["op"]
		_, hasChildren := node["children"]
		if isObject && (hasOp || hasChildren) {
			group, fe := parseGroup(child, childPath, nesting+1)
			if fe != nil {
				return FilterGroup{}, fe
			}
			nodes = append(nodes, group)
		} else {
			condition, fe := parseCondition(child, childPath)
			if fe != nil {
				return FilterGroup{}, fe
			}
			nodes = append(nodes, condition)
		}
	}
	return FilterGroup{Op: op, Children: nodes}, nil
}

func parseCondition(value any, path string) (Condition, *FilterError) {
	object, ok := asObject(value)
	if !ok {
		return Condition{}, invalid(path, "must be a condition or a filter group")
	}
	if key, found := firstKeyNotIn(object, "field", "field_id", "operator", "value"); found {
		return Condition{}, invalid(path+"."+key, "is not a condition field")
	}
	var fieldID *id.ID
	if raw, present := object["field_id"]; present && raw != nil {
		parsed, ok := idFromValue(raw)
		if !ok {
			return Condition{}, invalid(path+".field_id", "must be a task field id")
		}
		fieldID = &parsed
	}
	field, fe := required(object, path, "field", "is not a known filter field", enumDecoder(filterFields))
	if fe != nil {
		return Condition{}, fe
	}
	operator, fe := required(object, path, "operator", "is not a known filter operator", enumDecoder(filterOps))
	if fe != nil {
		return Condition{}, fe
	}
	return Condition{Field: field, FieldID: fieldID, Operator: operator, Value: object["value"]}, nil
}

func parseDisplay(value any) (DisplayOptions, *FilterError) {
	object, ok := asObject(value)
	if !ok {
		return DisplayOptions{}, invalid("display", "must be an object")
	}
	if key, found := firstKeyNotIn(object, displayKeys...); found {
		return DisplayOptions{}, invalid("display."+key, "is not a display option")
	}
	var d DisplayOptions
	var fe *FilterError
	if d.Layout, fe = required(object, "display", "layout", "is not a supported layout", enumDecoder(layouts)); fe != nil {
		return d, fe
	}
	if d.GroupBy, fe = required(object, "display", "group_by", "is not a supported grouping", enumDecoder(groupBys)); fe != nil {
		return d, fe
	}
	if d.SubGroupBy, fe = required(object, "display", "sub_group_by", "is not a supported grouping", enumDecoder(groupBys)); fe != nil {
		return d, fe
	}
	if d.OrderBy, fe = required(object, "display", "order_by", "is not a supported ordering", enumDecoder(orderBys)); fe != nil {
		return d, fe
	}
	if d.OrderDirection, fe = required(object, "display", "order_direction", "must be asc or desc", enumDecoder(directions)); fe != nil {
		return d, fe
	}
	if d.Properties, fe = required(object, "display", "properties", "must be a list of task properties", listDecoder(enumDecoder(taskProperties))); fe != nil {
		return d, fe
	}
	if d.ShowCompleted, fe = required(object, "display", "show_completed", "must be all, past_week, past_month or none", enumDecoder(showCompleteds)); fe != nil {
		return d, fe
	}
	if d.ShowEmptyGroups, fe = required(object, "display", "show_empty_groups", "must be a boolean", asBool); fe != nil {
		return d, fe
	}
	if d.SubIssues, fe = optional(object, "display", "sub_issues", "must be nested, flat or hidden", SubIssuesNested, enumDecoder(subIssueModes)); fe != nil {
		return d, fe
	}
	if d.CustomFields, fe = optional(object, "display", "custom_fields", "must be a list of task field ids", nil, listDecoder(idFromValue)); fe != nil {
		return d, fe
	}
	if d.OrderFieldID, fe = optional(object, "display", "order_field_id", "must be a task field id", nil, optionalIDFromValue); fe != nil {
		return d, fe
	}
	return d, nil
}

// required reads key as T: a missing key is `is required`, a value T does not accept is message.
func required[T any](object map[string]any, path, key, message string, decode func(any) (T, bool)) (T, *FilterError) {
	var zero T
	value, ok := object[key]
	if !ok {
		return zero, invalid(path+"."+key, "is required")
	}
	parsed, ok := decode(value)
	if !ok {
		return zero, invalid(path+"."+key, message)
	}
	return parsed, nil
}

// optional is required where a missing key takes fallback (keys added after v1). A present null still goes
// through decode, as a plain decode does.
func optional[T any](object map[string]any, path, key, message string, fallback T, decode func(any) (T, bool)) (T, *FilterError) {
	value, ok := object[key]
	if !ok {
		return fallback, nil
	}
	parsed, ok := decode(value)
	if !ok {
		return fallback, invalid(path+"."+key, message)
	}
	return parsed, nil
}

// The decoders of the field types, from a decoded JSON value.
func enumDecoder[T ~string](variants []T) func(any) (T, bool) {
	return func(value any) (T, bool) {
		text, ok := asStr(value)
		if !ok {
			return "", false
		}
		return enumOf(text, variants)
	}
}

func listDecoder[T any](item func(any) (T, bool)) func(any) ([]T, bool) {
	return func(value any) ([]T, bool) {
		items, ok := asArray(value)
		if !ok {
			return nil, false
		}
		out := make([]T, 0, len(items))
		for _, raw := range items {
			parsed, ok := item(raw)
			if !ok {
				return nil, false
			}
			out = append(out, parsed)
		}
		return out, true
	}
}

func idFromValue(value any) (id.ID, bool) {
	text, ok := asStr(value)
	if !ok {
		return id.ID{}, false
	}
	parsed, err := id.Parse(text)
	return parsed, err == nil
}

func optionalIDFromValue(value any) (*id.ID, bool) {
	if value == nil {
		return nil, true
	}
	parsed, ok := idFromValue(value)
	if !ok {
		return nil, false
	}
	return &parsed, true
}

// ValidateFilter checks limits and field/operator/value compatibility. Paths start with `filter`.
func ValidateFilter(group FilterGroup) error {
	conditions := 0
	return errOf(validateGroup(group, "filter", 0, &conditions))
}

// ValidateViewState validates the filter, then the display rules. Paths start with `filter` or `display`.
func ValidateViewState(state ViewState) error {
	if err := ValidateFilter(state.Filter); err != nil {
		return err
	}
	return errOf(validateDisplay(state.Display))
}

func validateGroup(group FilterGroup, path string, nesting int, conditions *int) *FilterError {
	if nesting > MaxNesting {
		return invalid(path, "filter groups are nested too deeply")
	}
	for index, child := range group.Children {
		childPath := fmt.Sprintf("%s.children[%d]", path, index)
		switch node := child.(type) {
		case FilterGroup:
			if fe := validateGroup(node, childPath, nesting+1, conditions); fe != nil {
				return fe
			}
		case Condition:
			*conditions++
			if *conditions > MaxConditions {
				return invalid(childPath, "a filter can have at most 50 conditions")
			}
			if fe := validateCondition(node, childPath); fe != nil {
				return fe
			}
		}
	}
	return nil
}

func allowedOperators(field FilterField) []FilterOperator {
	switch field {
	case FieldStatus, FieldStatusCategory, FieldCreator, FieldPriority, FieldProject, FieldParent:
		return []FilterOperator{OpIs, OpIsNot}
	case FieldAssignee, FieldMilestone, FieldCycle:
		return []FilterOperator{OpIs, OpIsNot, OpIsEmpty, OpIsNotEmpty}
	case FieldEstimate:
		return []FilterOperator{OpIsEmpty, OpIsNotEmpty}
	case FieldLabel:
		return []FilterOperator{OpIncludesAny, OpIncludesAll, OpExcludes, OpIsEmpty, OpIsNotEmpty}
	case FieldDueDate:
		return []FilterOperator{OpBefore, OpAfter, OpBetween, OpIsEmpty, OpIsNotEmpty}
	case FieldCreatedAt, FieldUpdatedAt:
		return []FilterOperator{OpBefore, OpAfter}
	case FieldText:
		return []FilterOperator{OpContains}
	case FieldSubIssues:
		return []FilterOperator{OpIs}
	case FieldCustomField:
		return filterOps
	}
	return nil
}

func validateCondition(condition Condition, path string) *FilterError {
	if condition.Field == FieldCustomField {
		if condition.FieldID == nil {
			return invalid(path+".field_id", "is required")
		}
		return validateCustomAnyKind(condition, path)
	}
	if condition.FieldID != nil {
		return invalid(path+".field_id", "is only for custom_field conditions")
	}
	if !contains(allowedOperators(condition.Field), condition.Operator) {
		return invalid(path+".operator", "is not supported for this field")
	}
	valuePath := path + ".value"
	value := condition.Value
	switch condition.Operator {
	case OpIsEmpty, OpIsNotEmpty:
		if value == nil {
			return nil
		}
		return invalid(valuePath, "must be omitted for this operator")
	case OpBefore, OpAfter:
		_, fe := parseDateValue(value, valuePath)
		return fe
	case OpBetween:
		_, _, fe := parseDateRange(value, valuePath)
		return fe
	case OpContains:
		return validateText(value, valuePath)
	case OpIs, OpIsNot, OpIncludesAny, OpIncludesAll, OpExcludes:
		return validateValues(condition.Field, value, valuePath)
	}
	return invalid(path+".operator", "is not supported for this field")
}

// customKinds are the kinds a custom_field condition can name (time tracking stores no value).
var customKinds = []TaskFieldKind{KindText, KindNumber, KindDate, KindSelect, KindMultiSelect, KindCheckbox, KindURL}

// CustomOperators are the operators of a custom_field condition on a field of kind.
func CustomOperators(kind TaskFieldKind) []FilterOperator {
	switch kind {
	case KindText, KindURL:
		return []FilterOperator{OpContains, OpIsEmpty, OpIsNotEmpty}
	case KindNumber:
		return []FilterOperator{OpIs, OpLessThan, OpGreaterThan, OpBetween, OpIsEmpty, OpIsNotEmpty}
	case KindDate:
		return []FilterOperator{OpBefore, OpAfter, OpBetween, OpIsEmpty, OpIsNotEmpty}
	case KindSelect:
		return []FilterOperator{OpIs, OpIsNot, OpIsEmpty, OpIsNotEmpty}
	case KindMultiSelect:
		return []FilterOperator{OpIncludesAny, OpIncludesAll, OpExcludes, OpIsEmpty, OpIsNotEmpty}
	case KindCheckbox:
		return []FilterOperator{OpIs}
	}
	return nil
}

// validateCustomAnyKind checks a condition without the field's kind (a view is saved without reading its
// fields): it must fit at least one kind. ValidateCustomFields checks the real kind at query time.
func validateCustomAnyKind(condition Condition, path string) *FilterError {
	var first *FilterError
	for _, kind := range customKinds {
		if !contains(CustomOperators(kind), condition.Operator) {
			continue
		}
		fe := validateCustomCondition(kind, condition, path)
		if fe == nil {
			return nil
		}
		if first == nil {
			first = fe
		}
	}
	if first != nil {
		return first
	}
	return invalid(path+".operator", "is not supported for this field")
}

func validateCustomCondition(kind TaskFieldKind, condition Condition, path string) *FilterError {
	if !contains(CustomOperators(kind), condition.Operator) {
		return invalid(path+".operator", "is not supported for this field")
	}
	valuePath := path + ".value"
	value := condition.Value
	if condition.Operator == OpIsEmpty || condition.Operator == OpIsNotEmpty {
		if value == nil {
			return nil
		}
		return invalid(valuePath, "must be omitted for this operator")
	}
	switch kind {
	case KindText, KindURL:
		return validateText(value, valuePath)
	case KindNumber:
		if condition.Operator == OpBetween {
			pair, ok := asArray(value)
			if ok && len(pair) == 2 && isNumber(pair[0]) && isNumber(pair[1]) {
				return nil
			}
			return invalid(valuePath, "must be a pair of numbers")
		}
		if isNumber(value) {
			return nil
		}
		return invalid(valuePath, "must be a number")
	case KindDate:
		if condition.Operator == OpBetween {
			_, _, fe := parseDateRange(value, valuePath)
			return fe
		}
		_, fe := parseDateValue(value, valuePath)
		return fe
	case KindSelect, KindMultiSelect:
		return validateOptionIDs(value, valuePath)
	case KindCheckbox:
		if _, ok := asBool(value); ok {
			return nil
		}
		return invalid(valuePath, "must be true or false")
	}
	return invalid(path+".operator", "is not supported for this field")
}

func validateOptionIDs(value any, path string) *FilterError {
	items, ok := asArray(value)
	if !ok {
		return invalid(path, "must be an array of option ids")
	}
	if len(items) == 0 {
		return invalid(path, "must contain at least one value")
	}
	if len(items) > MaxValues {
		return invalid(path, "must contain at most 100 values")
	}
	for index, item := range items {
		text, ok := asStr(item)
		if !ok || !isID(text) {
			return invalid(fmt.Sprintf("%s[%d]", path, index), "must be an option id")
		}
	}
	return nil
}

// CustomFieldIDs are the task fields that custom_field conditions of the tree name, in id order (a BTreeSet).
func CustomFieldIDs(group FilterGroup) []id.ID {
	seen := map[id.ID]bool{}
	var ids []id.ID
	var walk func(FilterGroup)
	walk = func(group FilterGroup) {
		for _, child := range group.Children {
			switch node := child.(type) {
			case FilterGroup:
				walk(node)
			case Condition:
				if node.FieldID != nil && !seen[*node.FieldID] {
					seen[*node.FieldID] = true
					ids = append(ids, *node.FieldID)
				}
			}
		}
	}
	walk(group)
	slices.SortFunc(ids, func(a, b id.ID) int { return strings.Compare(a.String(), b.String()) })
	return ids
}

// ValidateCustomFields checks each custom_field condition against its field's real kind. Conditions on deleted
// fields pass (they match as if no task had a value).
func ValidateCustomFields(group FilterGroup, fields CustomFields) error {
	var walk func(FilterGroup, string) *FilterError
	walk = func(group FilterGroup, path string) *FilterError {
		for index, child := range group.Children {
			childPath := fmt.Sprintf("%s.children[%d]", path, index)
			switch node := child.(type) {
			case FilterGroup:
				if fe := walk(node, childPath); fe != nil {
					return fe
				}
			case Condition:
				if node.FieldID == nil {
					continue
				}
				if spec, ok := fields[*node.FieldID]; ok {
					if fe := validateCustomCondition(spec.Kind, node, childPath); fe != nil {
						return fe
					}
				}
			}
		}
		return nil
	}
	return errOf(walk(group, "filter"))
}

func validateText(value any, path string) *FilterError {
	text, ok := asStr(value)
	if !ok {
		return invalid(path, "must be a string")
	}
	if text == "" {
		return invalid(path, "must not be empty")
	}
	if utf8.RuneCountInString(text) > MaxTextChars {
		return invalid(path, "must be at most 200 characters")
	}
	return nil
}

func validateValues(field FilterField, value any, path string) *FilterError {
	items, ok := asArray(value)
	if !ok {
		return invalid(path, "must be an array of strings")
	}
	if len(items) == 0 {
		return invalid(path, "must contain at least one value")
	}
	if len(items) > MaxValues {
		return invalid(path, "must contain at most 100 values")
	}
	for index, item := range items {
		itemPath := fmt.Sprintf("%s[%d]", path, index)
		text, ok := asStr(item)
		if !ok {
			return invalid(itemPath, "must be a string")
		}
		var valid bool
		switch field {
		case FieldStatus:
			valid = validStatusValue(text)
		case FieldStatusCategory:
			valid = contains(statusCategories, text)
		case FieldPriority:
			valid = contains(priorities, text)
		case FieldAssignee, FieldCreator:
			valid = text == "me" || isID(text)
		case FieldLabel:
			valid = validLabelValue(text)
		case FieldProject, FieldMilestone:
			valid = isID(text)
		case FieldCycle:
			valid = contains(relativeCycles, text) || isID(text)
		case FieldParent:
			valid = text == "none" || isID(text)
		case FieldSubIssues:
			valid = text == "has" || text == "none"
		}
		if !valid {
			return invalid(itemPath, "is not a valid value for this field")
		}
	}
	return nil
}

func isID(value string) bool {
	_, err := id.Parse(value)
	return err == nil
}

// validLabelValue: a label key (its name) or a label id (views saved before labels were per project).
func validLabelValue(value string) bool {
	return strings.TrimSpace(value) != "" && utf8.RuneCountInString(value) <= maxLabelNameChars
}

// validStatusValue: a `category:name` status key, or a bare status id (legacy `GET /tasks?status_id=`).
func validStatusValue(value string) bool {
	category, name, found := strings.Cut(value, ":")
	if !found {
		return isID(value)
	}
	return contains(statusCategories, category) && strings.TrimSpace(name) != "" &&
		utf8.RuneCountInString(name) <= maxStatusNameChars
}

func validateDisplay(display DisplayOptions) *FilterError {
	if display.SubGroupBy != GroupByNone && display.SubGroupBy == display.GroupBy {
		return invalid("display.sub_group_by", "must differ from group_by")
	}
	for index, property := range display.Properties {
		if contains(display.Properties[:index], property) {
			return invalid(fmt.Sprintf("display.properties[%d]", index), "is listed more than once")
		}
	}
	if len(display.CustomFields) > MaxDisplayFields {
		return invalid("display.custom_fields", "must contain at most 50 fields")
	}
	for index, field := range display.CustomFields {
		if contains(display.CustomFields[:index], field) {
			return invalid(fmt.Sprintf("display.custom_fields[%d]", index), "is listed more than once")
		}
	}
	switch {
	case display.OrderBy == OrderByCustomField && display.OrderFieldID == nil:
		return invalid("display.order_field_id", "is required when order_by is custom_field")
	case display.OrderBy != OrderByCustomField && display.OrderFieldID != nil:
		return invalid("display.order_field_id", "must be omitted unless order_by is custom_field")
	}
	return nil
}

// DateKind tells the variants of a DateValue apart.
type DateKind int

const (
	DateAbsolute DateKind = iota
	// DateInstant is an exact moment in epoch milliseconds; the public API sends it for a time (not a day).
	DateInstant
	DateRelative
)

// RelativeDay is the anchor of a relative date.
type RelativeDay int

const (
	Today RelativeDay = iota
	StartOfWeek
	EndOfWeek
)

// DateValue is a parsed date operand. Days count from 1970-01-01 in UTC. Kind says which fields are set: Day
// (absolute), Millis (instant), or Anchor and OffsetDays (relative).
type DateValue struct {
	Kind       DateKind
	Day        int64
	Millis     int64
	Anchor     RelativeDay
	OffsetDays int64
}

// ParseDateValue parses `{ "absolute": "YYYY-MM-DD" }`, `{ "instant": epoch_ms }` or
// `{ "relative": …, "offset_days"?: n }`.
func ParseDateValue(value any, path string) (DateValue, error) {
	date, fe := parseDateValue(value, path)
	return date, errOf(fe)
}

func parseDateValue(value any, path string) (DateValue, *FilterError) {
	object, ok := asObject(value)
	if !ok {
		return DateValue{}, invalid(path, "must be a date value")
	}
	if instant, ok := object["instant"]; ok {
		if key, found := firstKeyNotIn(object, "instant"); found {
			return DateValue{}, invalid(path+"."+key, "cannot be combined with instant")
		}
		millis, ok := asI64(instant)
		if !ok {
			return DateValue{}, invalid(path+".instant", "must be epoch milliseconds")
		}
		return DateValue{Kind: DateInstant, Millis: millis}, nil
	}
	if absolute, ok := object["absolute"]; ok {
		if key, found := firstKeyNotIn(object, "absolute"); found {
			return DateValue{}, invalid(path+"."+key, "cannot be combined with absolute")
		}
		text, _ := asStr(absolute)
		day, ok := ParseYMD(text)
		if !ok {
			return DateValue{}, invalid(path+".absolute", "must be a YYYY-MM-DD date")
		}
		return DateValue{Kind: DateAbsolute, Day: day}, nil
	}
	relative, ok := object["relative"]
	if !ok {
		return DateValue{}, invalid(path, "must have absolute or relative")
	}
	if key, found := firstKeyNotIn(object, "relative", "offset_days"); found {
		return DateValue{}, invalid(path+"."+key, "is not a date value field")
	}
	var anchor RelativeDay
	switch text, _ := asStr(relative); text {
	case "today":
		anchor = Today
	case "start_of_week":
		anchor = StartOfWeek
	case "end_of_week":
		anchor = EndOfWeek
	default:
		return DateValue{}, invalid(path+".relative", "must be today, start_of_week or end_of_week")
	}
	var offset int64
	if raw, present := object["offset_days"]; present && raw != nil {
		days, ok := asI64(raw)
		if !ok || days < -MaxOffsetDays || days > MaxOffsetDays {
			return DateValue{}, invalid(path+".offset_days", "must be a whole number between -3650 and 3650")
		}
		offset = days
	}
	return DateValue{Kind: DateRelative, Anchor: anchor, OffsetDays: offset}, nil
}

func parseDateRange(value any, path string) (DateValue, DateValue, *FilterError) {
	pair, ok := asArray(value)
	if !ok || len(pair) != 2 {
		return DateValue{}, DateValue{}, invalid(path, "must be a pair of date values")
	}
	start, fe := parseDateValue(pair[0], path+"[0]")
	if fe != nil {
		return DateValue{}, DateValue{}, fe
	}
	end, fe := parseDateValue(pair[1], path+"[1]")
	if fe != nil {
		return DateValue{}, DateValue{}, fe
	}
	return start, end, nil
}

// ResolveDay is the UTC day (days since 1970-01-01) a date value names at now. Weeks start on Monday.
func ResolveDay(date DateValue, now timestamp.Millis) int64 {
	switch date.Kind {
	case DateAbsolute:
		return date.Day
	case DateInstant:
		return floorDiv(date.Millis, dayMS)
	}
	today := floorDiv(now.Int64(), dayMS)
	// 1970-01-01 was a Thursday, so (day + 3) mod 7 is 0 on Mondays.
	monday := today - floorMod(today+3, 7)
	base := today
	switch date.Anchor {
	case StartOfWeek:
		base = monday
	case EndOfWeek:
		base = monday + 6
	}
	return base + date.OffsetDays
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

func floorMod(a, b int64) int64 {
	m := a % b
	if m < 0 {
		m += b
	}
	return m
}

// ParseYMD is the day of a `YYYY-MM-DD` date (year 1 or later), counted from 1970-01-01.
func ParseYMD(text string) (int64, bool) {
	if len(text) != 10 || text[4] != '-' || text[7] != '-' {
		return 0, false
	}
	for i := 0; i < len(text); i++ {
		if text[i] >= 0x80 {
			return 0, false
		}
	}
	number := func(part string) (int64, bool) {
		var n int64
		for i := 0; i < len(part); i++ {
			if part[i] < '0' || part[i] > '9' {
				return 0, false
			}
			n = n*10 + int64(part[i]-'0')
		}
		return n, true
	}
	year, ok1 := number(text[0:4])
	month, ok2 := number(text[5:7])
	day, ok3 := number(text[8:10])
	if !ok1 || !ok2 || !ok3 {
		return 0, false
	}
	if year < 1 || month < 1 || month > 12 || day < 1 || day > daysInMonth(year, month) {
		return 0, false
	}
	return daysFromCivil(year, month, day), true
}

func daysInMonth(year, month int64) int64 {
	leap := (year%4 == 0 && year%100 != 0) || year%400 == 0
	switch month {
	case 2:
		if leap {
			return 29
		}
		return 28
	case 4, 6, 9, 11:
		return 30
	}
	return 31
}

// daysFromCivil is the days since 1970-01-01 of a proleptic Gregorian date (Howard Hinnant's algorithm).
func daysFromCivil(year, month, day int64) int64 {
	if month <= 2 {
		year--
	}
	era := floorDiv(year, 400)
	yearOfEra := year - era*400
	monthFromMarch := (month + 9) % 12
	dayOfYear := (153*monthFromMarch+2)/5 + day - 1
	dayOfEra := yearOfEra*365 + yearOfEra/4 - yearOfEra/100 + dayOfYear
	return era*146_097 + dayOfEra - 719_468
}

// PresetFilter is the fixed filter of a built-in task page (`/tasks?view=…`); false for unknown names.
func PresetFilter(view string) (FilterGroup, bool) {
	thisWeek := func() FilterNode {
		return condition(FieldDueDate, OpBetween, []any{
			map[string]any{"relative": "start_of_week"}, map[string]any{"relative": "end_of_week"}})
	}
	notDone := func() FilterNode {
		return condition(FieldStatusCategory, OpIsNot, []any{"completed", "cancelled", "duplicate"})
	}
	mine := func() FilterNode { return condition(FieldAssignee, OpIs, []any{"me"}) }
	var children []FilterNode
	switch view {
	case "mine":
		children = []FilterNode{mine()}
	case "overdue":
		children = []FilterNode{condition(FieldDueDate, OpBefore, map[string]any{"relative": "today"}), notDone()}
	case "due_soon":
		children = []FilterNode{condition(FieldDueDate, OpBetween, []any{
			map[string]any{"relative": "today"},
			map[string]any{"relative": "today", "offset_days": json.Number("6")}}), notDone()}
	case "current_week":
		children = []FilterNode{thisWeek(), notDone()}
	case "my_week":
		children = []FilterNode{thisWeek(), notDone(), mine()}
	default:
		return FilterGroup{}, false
	}
	return FilterGroup{Op: GroupAnd, Children: children}, true
}

// AndGroups ANDs groups into one root: AND groups are spliced in, non-empty OR groups become children, and
// empty OR groups (which match everything) are dropped.
func AndGroups(groups []FilterGroup) FilterGroup {
	children := []FilterNode{}
	for _, group := range groups {
		switch {
		case group.Op == GroupAnd:
			children = append(children, group.Children...)
		case len(group.Children) == 0:
		default:
			children = append(children, group)
		}
	}
	return FilterGroup{Op: GroupAnd, Children: children}
}

func condition(field FilterField, operator FilterOperator, value any) FilterNode {
	return Condition{Field: field, Operator: operator, Value: value}
}
