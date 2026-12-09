package databases

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// View configs checked against the properties and repaired when they change.

// ruleValue is what a filter rule's value holds, for a property type and operator.
type ruleValue int

const (
	ruleNothing ruleValue = iota
	ruleText
	ruleNumber
	ruleIDs
	// rulePeople: user ids, where "me" stands for the viewer.
	rulePeople
	ruleBool
	ruleDate
)

// sortable: as sortable in @orbit/database meta.ts, a button has no value, and relations do not sort.
func sortable(kind PropertyKind) bool { return kind.Type != TypeButton && kind.Type != TypeRelation }

// ruleValueFor is rule_value: the value a rule takes, or ok false when the operator does not apply to the type.
func ruleValueFor(t PropertyType, op FilterOperator) (ruleValue, bool) {
	empty := op == OpIsEmpty || op == OpIsNotEmpty
	in := func(ops ...FilterOperator) bool {
		for _, candidate := range ops {
			if op == candidate {
				return true
			}
		}
		return false
	}
	orEmpty := func() (ruleValue, bool) { return ruleNothing, empty }
	switch t {
	case TypeTitle, TypeText, TypeURL, TypeEmail, TypePhone:
		if in(OpEquals, OpNotEquals, OpContains, OpNotContains, OpStartsWith, OpEndsWith) {
			return ruleText, true
		}
		return orEmpty()
	case TypeNumber, TypeUniqueID:
		if in(OpEq, OpNe, OpGt, OpLt, OpGe, OpLe) {
			return ruleNumber, true
		}
		return orEmpty()
	case TypeSelect, TypeStatus:
		if in(OpIs, OpIsNot) {
			return ruleIDs, true
		}
		return orEmpty()
	case TypeMultiSelect, TypePerson:
		if in(OpContains, OpNotContains) {
			if t == TypePerson {
				return rulePeople, true
			}
			return ruleIDs, true
		}
		return orEmpty()
	case TypeRelation:
		if in(OpContains, OpNotContains) {
			return ruleText, true
		}
		return orEmpty()
	case TypeRollup:
		switch {
		case in(OpContains, OpNotContains):
			return ruleText, true
		case in(OpEq, OpNe, OpGt, OpLt, OpGe, OpLe):
			return ruleNumber, true
		case in(OpIs, OpBefore, OpAfter, OpOnOrBefore, OpOnOrAfter):
			return ruleDate, true
		}
		return orEmpty()
	case TypeCheckbox:
		return ruleBool, op == OpIs
	case TypeFiles:
		return orEmpty()
	case TypeDate, TypeCreatedTime, TypeLastEditedTime:
		if in(OpIs, OpBefore, OpAfter, OpOnOrBefore, OpOnOrAfter) {
			return ruleDate, true
		}
		return orEmpty()
	case TypeCreatedBy, TypeLastEditedBy:
		return rulePeople, in(OpIs, OpIsNot)
	case TypeFormula:
		return orEmpty()
	}
	return ruleNothing, false
}

// ruleValueFits: a rule's value fits its kind; null always does (a half-made rule matches every row).
func ruleValueFits(kind ruleValue, value any) bool {
	if value == nil {
		return true
	}
	ids := func(value any, me bool) bool {
		items, ok := value.([]any)
		if !ok || len(items) > MaxCellItems {
			return false
		}
		for _, item := range items {
			text, ok := item.(string)
			if !ok {
				return false
			}
			if !(me && text == "me") && (text == "" || utf8.RuneCountInString(text) > maxOptionIDChars) {
				return false
			}
		}
		return true
	}
	switch kind {
	case ruleText:
		text, ok := value.(string)
		return ok && utf8.RuneCountInString(text) <= MaxTextChars
	case ruleNumber:
		_, ok := asF64(value)
		return ok
	case ruleIDs:
		return ids(value, false)
	case rulePeople:
		if text, ok := value.(string); ok && text == "me" {
			return true
		}
		return ids(value, true)
	case ruleBool:
		_, ok := value.(bool)
		return ok
	case ruleDate:
		text, ok := value.(string)
		if !ok {
			return false
		}
		if containsString(relativeDates, text) {
			return true
		}
		_, ok = ParseDatePoint(text)
		return ok
	}
	return false
}

// fits reports whether the function applies to a property of t.
func (c Calculation) fits(t PropertyType) bool {
	switch c {
	case "count_all":
		return true
	case "count_values", "count_unique", "count_empty", "count_not_empty", "percent_empty", "percent_not_empty":
		return t != TypeCheckbox
	case "sum", "average", "median", "min", "max", "range":
		return t == TypeNumber || t == TypeRollup
	case "earliest_date", "latest_date", "date_range":
		return t == TypeDate || t == TypeCreatedTime || t == TypeLastEditedTime || t == TypeRollup
	case "checked", "unchecked", "percent_checked", "percent_unchecked":
		return t == TypeCheckbox
	}
	return false
}

// retainRules keeps the rules keep accepts; a group left empty goes (a group with one child stays). It returns
// how many rules went.
func (g *FilterGroup) retainRules(keep func(FilterRule) bool) int {
	dropped := 0
	kept := g.Children[:0:0]
	for _, child := range g.Children {
		if child.Rule != nil {
			if keep(*child.Rule) {
				kept = append(kept, child)
			} else {
				dropped++
			}
			continue
		}
		group := *child.Group
		dropped += group.retainRules(keep)
		if len(group.Children) > 0 {
			kept = append(kept, FilterNode{Group: &group})
		}
	}
	g.Children = kept
	return dropped
}

// nestOverflow: an old flat filter holds up to MaxRules children, more than a group may; the overflow moves into
// a nested group with the same operator, which matches the same rows.
func (g *FilterGroup) nestOverflow() {
	n := len(g.Children)
	if n < MaxGroupChildren+1 || n > MaxRules {
		return
	}
	overflow := FilterGroup{Op: g.Op, Children: append([]FilterNode{}, g.Children[MaxGroupChildren-1:]...)}
	g.Children = append([]FilterNode{}, g.Children[:MaxGroupChildren-1]...)
	overflow.nestOverflow()
	g.Children = append(g.Children, FilterNode{Group: &overflow})
}

func (g *FilterGroup) rulesMut(change func(*FilterRule)) {
	for i := range g.Children {
		child := &g.Children[i]
		if child.Rule != nil {
			rule := *child.Rule
			change(&rule)
			child.Rule = &rule
		} else {
			group := *child.Group
			group.rulesMut(change)
			child.Group = &group
		}
	}
}

// check checks the limits and each rule against its property's type. path names this group, level is its
// depth (the root is 1) and rules counts the rules seen so far.
func (g FilterGroup) check(path string, level int, types map[id.ID]PropertyType, rules *int) error {
	if level > MaxFilterLevels {
		return fieldError(path)
	}
	if len(g.Children) > MaxGroupChildren {
		return fieldError(path + ".children")
	}
	for index, child := range g.Children {
		childPath := fmt.Sprintf("%s.children[%d]", path, index)
		if child.Group != nil {
			if err := child.Group.check(childPath, level+1, types, rules); err != nil {
				return err
			}
			continue
		}
		*rules++
		if *rules > MaxRules {
			return fieldError("config.filter")
		}
		t, ok := types[child.Rule.PropertyID]
		if !ok {
			continue
		}
		kind, ok := ruleValueFor(t, child.Rule.Operator)
		if !ok {
			return fieldError(childPath + ".operator")
		}
		if !ruleValueFits(kind, child.Rule.Value) {
			return fieldError(childPath + ".value")
		}
	}
	return nil
}

// configForProperties is every property as a visible column, in property order.
func configForProperties(properties []Property) ViewConfig {
	config := DefaultViewConfig()
	for _, property := range properties {
		config.Columns = append(config.Columns, property.column())
	}
	return config
}

func kindOf(properties []Property, propertyID id.ID) *PropertyKind {
	if property := findProperty(properties, propertyID); property != nil {
		return &property.Kind
	}
	return nil
}

// repair drops what names a property not in properties, repeats, sorts by a type that does not sort, and the
// board groups that do not fit their property.
func (c *ViewConfig) repair(viewType ViewType, properties []Property) {
	c.retainKnown(properties)
	boardRepair(c, viewType, properties)
	formRepair(c, viewType, properties)
	calendarRepair(c, viewType, properties)
	galleryRepair(c, properties)
	timelineRepair(c, viewType, properties)
	sorts := c.Sorts[:0:0]
	for _, sort := range c.Sorts {
		if kind := kindOf(properties, sort.PropertyID); kind != nil && sortable(*kind) {
			sorts = append(sorts, sort)
		}
	}
	c.Sorts = sorts
	seen := map[id.ID]bool{}
	var cards []id.ID
	for _, cardID := range c.CardProperties {
		if kind := kindOf(properties, cardID); kind != nil && kind.Type != TypeTitle && !seen[cardID] {
			seen[cardID] = true
			cards = append(cards, cardID)
		}
	}
	c.CardProperties = cards
	for propertyID, calculation := range c.Calculations {
		if kind := kindOf(properties, propertyID); kind == nil || !calculation.fits(filterType(*kind)) {
			delete(c.Calculations, propertyID)
		}
	}
}

// retainKnown drops what names a property not in properties and repeated columns and sorts.
func (c *ViewConfig) retainKnown(properties []Property) {
	known := map[id.ID]bool{}
	for _, property := range properties {
		known[property.ID] = true
	}
	seen := map[id.ID]bool{}
	columns := c.Columns[:0:0]
	for _, column := range c.Columns {
		if known[column.PropertyID] && !seen[column.PropertyID] {
			seen[column.PropertyID] = true
			columns = append(columns, column)
		}
	}
	c.Columns = columns
	seen = map[id.ID]bool{}
	sorts := c.Sorts[:0:0]
	for _, sort := range c.Sorts {
		if known[sort.PropertyID] && !seen[sort.PropertyID] {
			seen[sort.PropertyID] = true
			sorts = append(sorts, sort)
		}
	}
	c.Sorts = sorts
	c.Filter.retainRules(func(rule FilterRule) bool { return known[rule.PropertyID] })
	c.Filter.nestOverflow()
}

// Validate checks limits, widths and each rule against its property's type, then drops what names unknown
// properties. Errors name the field path.
func (c *ViewConfig) Validate(viewType ViewType, properties []Property) error {
	if len(c.Sorts) > MaxSorts {
		return fieldError("config.sorts")
	}
	for index, sort := range c.Sorts {
		if kind := kindOf(properties, sort.PropertyID); kind != nil && !sortable(*kind) {
			return fieldError(fmt.Sprintf("config.sorts[%d].property_id", index))
		}
	}
	if len(c.Columns) > MaxProperties*2 {
		return fieldError("config.columns")
	}
	for index, column := range c.Columns {
		if column.Width < minWidth || column.Width > maxWidth {
			return fieldError(fmt.Sprintf("config.columns[%d].width", index))
		}
	}
	if len(c.CardProperties) > MaxProperties {
		return fieldError("config.card_properties")
	}
	for _, check := range []func() error{
		func() error { return boardCheck(*c, properties) },
		func() error { return formCheck(*c) },
		func() error { return calendarCheck(*c, properties) },
		func() error { return galleryCheck(*c, properties) },
		func() error { return timelineCheck(*c, properties) },
	} {
		if err := check(); err != nil {
			return err
		}
	}
	types := map[id.ID]PropertyType{}
	for _, property := range properties {
		types[property.ID] = filterType(property.Kind)
	}
	if len(c.Calculations) > MaxProperties {
		return fieldError("config.calculations")
	}
	for _, propertyID := range sortedIDs(c.Calculations) {
		if t, ok := types[propertyID]; ok && !c.Calculations[propertyID].fits(t) {
			return fieldError("config.calculations." + propertyID.String())
		}
	}
	c.Filter.nestOverflow()
	rules := 0
	if err := c.Filter.check("config.filter", 1, types, &rules); err != nil {
		return err
	}
	c.repair(viewType, properties)
	return nil
}

// sortedIDs is the keys of m in sorted order.
func sortedIDs[V any](m map[id.ID]V) []id.ID {
	keys := make([]id.ID, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && strings.Compare(keys[j].String(), keys[j-1].String()) < 0; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// dropUnfitRules drops filter rules whose operator or value does not fit their property; it returns how many.
func (c *ViewConfig) dropUnfitRules(properties []Property) int {
	types := map[id.ID]PropertyType{}
	for _, property := range properties {
		types[property.ID] = filterType(property.Kind)
	}
	return c.Filter.retainRules(func(rule FilterRule) bool {
		t, ok := types[rule.PropertyID]
		if !ok {
			return true
		}
		kind, ok := ruleValueFor(t, rule.Operator)
		return ok && ruleValueFits(kind, rule.Value)
	})
}

// remap points the config at copied properties (old id → copy id).
func (c *ViewConfig) remap(properties map[id.ID]id.ID) {
	formRemap(c, properties)
	mapID := func(value *id.ID) {
		if copy, ok := properties[*value]; ok {
			*value = copy
		}
	}
	for i := range c.Columns {
		mapID(&c.Columns[i].PropertyID)
	}
	for i := range c.Sorts {
		mapID(&c.Sorts[i].PropertyID)
	}
	c.Filter.rulesMut(func(rule *FilterRule) { mapID(&rule.PropertyID) })
	for _, field := range []**id.ID{&c.GroupBy, &c.DatePropertyID, &c.SubGroupBy, &c.StartPropertyID,
		&c.EndPropertyID} {
		if *field != nil {
			value := **field
			mapID(&value)
			*field = &value
		}
	}
	if c.CardPreview.Kind == "files" {
		if parsed, err := id.Parse(c.CardPreview.Files); err == nil {
			mapID(&parsed)
			c.CardPreview.Files = parsed.String()
		}
	}
	for i := range c.TableColumns {
		mapID(&c.TableColumns[i])
	}
	for i := range c.CardProperties {
		mapID(&c.CardProperties[i])
	}
	if len(c.Calculations) > 0 {
		next := map[id.ID]Calculation{}
		for _, propertyID := range sortedIDs(c.Calculations) {
			calculation := c.Calculations[propertyID]
			mapID(&propertyID)
			next[propertyID] = calculation
		}
		c.Calculations = next
	}
}

// filterType is the type that decides a property's filter operators and
// calculations; a formula's follows its result type.
func filterType(kind PropertyKind) PropertyType {
	if kind.Type == TypeFormula {
		return kind.Formula.ResultType.filterType()
	}
	return kind.Type
}
