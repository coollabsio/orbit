package databases

// A database's views and its first schema for API tokens and MCP tools. Filters, sorts and
// columns go by property name or id and options by name (agent.go), for a database's own views and for the views
// of a linked view block. A new database takes its properties and views in one write.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// AgentViewSpec is a view as agents write it, for a new view and for a view of a new database. Its JSON form
// takes unknown fields as an error.
type AgentViewSpec struct {
	// 1 to 200 characters.
	Name string
	// table (default), board, list, calendar, gallery, timeline or form.
	Type ViewType
	// An AND/OR group of rules, as in query_database; property_id takes a property name or id and value option
	// names. A decoded JSON value; nil: every row.
	Filter any
	// Up to 10 {property_id, direction} with names or ids. A decoded JSON value; nil: none.
	Sorts any
	// The visible properties, in order, by name or id. The other properties are hidden. The title always shows,
	// first unless listed. Nil: every property (an empty non-nil list shows the title only).
	Columns []string
	// Board only: the select, status, multi_select or person property of the columns.
	GroupBy *string
}

// AgentViewChanges is a change of a view; send at least one field. Filter, Sorts, Columns and GroupBy replace
// what the view has; fields left out (nil) stay.
type AgentViewChanges struct {
	// 1 to 200 characters.
	Name *string
	// As in a new view. An empty group ({"op": "and", "children": []}) clears the filter.
	Filter any
	// As in a new view. An empty list clears the sorts.
	Sorts any
	// As in a new view; nil: absent.
	Columns []string
	GroupBy *string
	// The new index among the views.
	Position *int64
}

// AgentViewDetail is a view as agents read it: the same names that AgentViewSpec takes.
type AgentViewDetail struct {
	ID   id.ID    `json:"id"`
	Name string   `json:"name"`
	Type ViewType `json:"type"`
	// Index among the views.
	Position int64 `json:"position"`
	// As query_database takes it; a property that two properties share is shown by id.
	Filter any `json:"filter"`
	Sorts  any `json:"sorts"`
	// The visible properties in order.
	Columns []string `json:"columns"`
	// Board only.
	GroupBy *string `json:"group_by,omitempty"`
}

// AgentPropertySpec is a property of a new database, besides its title property "Name".
type AgentPropertySpec struct {
	// 1 to 200 characters.
	Name string
	// text, number, select, multi_select, status, date, person, checkbox, url, email, phone, files,
	// created_time, created_by, last_edited_time or last_edited_by. Add relations, rollups, formulas, buttons and
	// unique IDs afterwards.
	Type string
	// The type's config. Select, multi-select and status take {"options": [...]} with option names or {name,
	// color, group} objects. A decoded JSON value; nil: none.
	Config any
}

// decodeValue is an optional JSON value field: absent and null are nil.
func decodeValue(raw *json.RawMessage) (any, error) {
	if raw == nil {
		return nil, nil
	}
	var value any
	err := jsonx.Decode(*raw, &value)
	return value, err
}

// columnKeys is an optional list of strings: absent and null are nil, a null item is an error.
func columnKeys(raw *[]*string) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	out := make([]string, len(*raw))
	for i, key := range *raw {
		if key == nil {
			return nil, errors.New("invalid type: null, expected a string")
		}
		out[i] = *key
	}
	return out, nil
}

func (s *AgentViewSpec) UnmarshalJSON(data []byte) error {
	var wire struct {
		Name    string           `json:"name"`
		Type    ViewType         `json:"type" default:""`
		Filter  *json.RawMessage `json:"filter"`
		Sorts   *json.RawMessage `json:"sorts"`
		Columns *[]*string       `json:"columns"`
		GroupBy *string          `json:"group_by"`
	}
	wire.Type = ViewTable
	if err := httpx.DecodeStrict(data, &wire); err != nil {
		return err
	}
	out := AgentViewSpec{Name: wire.Name, Type: wire.Type, GroupBy: wire.GroupBy}
	var err error
	if out.Columns, err = columnKeys(wire.Columns); err != nil {
		return err
	}
	if out.Filter, err = decodeValue(wire.Filter); err != nil {
		return err
	}
	if out.Sorts, err = decodeValue(wire.Sorts); err != nil {
		return err
	}
	*s = out
	return nil
}

func (c *AgentViewChanges) UnmarshalJSON(data []byte) error {
	var wire struct {
		Name     *string          `json:"name"`
		Filter   *json.RawMessage `json:"filter"`
		Sorts    *json.RawMessage `json:"sorts"`
		Columns  *[]*string       `json:"columns"`
		GroupBy  *string          `json:"group_by"`
		Position *int64           `json:"position"`
	}
	if err := httpx.DecodeStrict(data, &wire); err != nil {
		return err
	}
	out := AgentViewChanges{Name: wire.Name, GroupBy: wire.GroupBy, Position: wire.Position}
	var err error
	if out.Columns, err = columnKeys(wire.Columns); err != nil {
		return err
	}
	if out.Filter, err = decodeValue(wire.Filter); err != nil {
		return err
	}
	if out.Sorts, err = decodeValue(wire.Sorts); err != nil {
		return err
	}
	*c = out
	return nil
}

func (p *AgentPropertySpec) UnmarshalJSON(data []byte) error {
	var wire struct {
		Name   string           `json:"name"`
		Type   string           `json:"type"`
		Config *json.RawMessage `json:"config"`
	}
	if err := httpx.DecodeStrict(data, &wire); err != nil {
		return err
	}
	config, err := decodeValue(wire.Config)
	if err != nil {
		return err
	}
	*p = AgentPropertySpec{Name: wire.Name, Type: wire.Type, Config: config}
	return nil
}

// layout is the filter, sorts, columns and group of a view write; nil fields stay.
type layout struct {
	filter  any
	sorts   any
	columns []string
	groupBy *string
}

func (l layout) reshapes() bool {
	return l.filter != nil || l.sorts != nil || l.columns != nil || l.groupBy != nil
}

// viewType is Type, table when left empty.
func (s AgentViewSpec) viewType() ViewType {
	if s.Type == "" {
		return ViewTable
	}
	return s.Type
}

func (s AgentViewSpec) layout() layout {
	return layout{filter: s.Filter, sorts: s.Sorts, columns: s.Columns, groupBy: s.GroupBy}
}

// key is the property's name, or its id when another property has the same name.
func (n *names) key(propertyID id.ID) string {
	property := findProperty(n.properties, propertyID)
	if property == nil {
		return propertyID.String()
	}
	shared := 0
	for _, other := range n.properties {
		if other.Name == property.Name {
			shared++
		}
	}
	if shared > 1 {
		return propertyID.String()
	}
	return property.Name
}

// optionNames is value with the option ids of a select, status or multi-select property as names.
func (n *names) optionNames(propertyID id.ID, value any) any {
	property := findProperty(n.properties, propertyID)
	if property == nil {
		return value
	}
	options := kindOptions(property.Kind)
	if len(options) == 0 {
		return value
	}
	name := func(item any) any {
		text, ok := item.(string)
		if !ok {
			return item
		}
		for _, option := range options {
			if option.ID == text {
				return option.Name
			}
		}
		return item
	}
	switch v := value.(type) {
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = name(item)
		}
		return out
	case string:
		return name(v)
	}
	return value
}

func (n *names) filterJSON(group FilterGroup) map[string]any {
	children := make([]any, len(group.Children))
	for i, child := range group.Children {
		if child.Group != nil {
			children[i] = n.filterJSON(*child.Group)
			continue
		}
		rule := child.Rule
		children[i] = map[string]any{"property_id": n.key(rule.PropertyID), "operator": rule.Operator,
			"value": n.optionNames(rule.PropertyID, rule.Value)}
	}
	op := group.Op
	if op == "" {
		op = GroupAnd
	}
	return map[string]any{"op": op, "children": children}
}

// viewDetail is view with property and option names.
func (n *names) viewDetail(view DatabaseView) AgentViewDetail {
	config := view.Config
	sorts := make([]any, len(config.Sorts))
	for i, sort := range config.Sorts {
		sorts[i] = map[string]any{"property_id": n.key(sort.PropertyID), "direction": sort.Direction}
	}
	columns := []string{}
	for _, column := range config.Columns {
		if !column.Hidden {
			columns = append(columns, n.key(column.PropertyID))
		}
	}
	detail := AgentViewDetail{ID: view.ID, Name: view.Name, Type: view.Type, Position: view.Position,
		Filter: n.filterJSON(config.Filter), Sorts: sorts, Columns: columns}
	if config.GroupBy != nil {
		key := n.key(*config.GroupBy)
		detail.GroupBy = &key
	}
	return detail
}

// apply puts the layout's filter, sorts, columns and group on config.
func (n *names) apply(config *ViewConfig, l layout) error {
	if l.filter != nil {
		filter, err := n.filter(l.filter)
		if err != nil {
			return err
		}
		config.Filter = filter
	}
	if l.sorts != nil {
		sorts, err := n.sorts(l.sorts)
		if err != nil {
			return err
		}
		config.Sorts = sorts
	}
	if l.columns != nil {
		columns, err := n.columnsOf(l.columns, config.Columns)
		if err != nil {
			return err
		}
		config.Columns = columns
	}
	if l.groupBy != nil {
		property, err := n.property(*l.groupBy, "group_by")
		if err != nil {
			return err
		}
		groupBy := property.ID
		config.GroupBy = &groupBy
	}
	return nil
}

// columnsOf is the listed properties as visible columns in that order, then the others hidden; widths stay.
func (n *names) columnsOf(keys []string, current []ViewColumn) ([]ViewColumn, error) {
	if len(keys) > MaxProperties {
		return nil, fieldError("columns")
	}
	var shown []id.ID
	for index, key := range keys {
		property, err := propertyByKey(n.properties, key, "columns["+strconv.Itoa(index)+"]")
		if err != nil {
			return nil, err
		}
		if !slices.Contains(shown, property.ID) {
			shown = append(shown, property.ID)
		}
	}
	for _, property := range n.properties {
		if property.Kind.Type == TypeTitle {
			if !slices.Contains(shown, property.ID) {
				shown = slices.Insert(shown, 0, property.ID)
			}
			break
		}
	}
	column := func(property Property, hidden bool) ViewColumn {
		var width *uint64
		for _, existing := range current {
			if existing.PropertyID == property.ID {
				w := uint64(existing.Width)
				width = &w
				break
			}
		}
		return NewViewColumn(property.ID, property.Kind.Type == TypeTitle, width, hidden)
	}
	out := make([]ViewColumn, 0, len(n.properties))
	for _, propertyID := range shown {
		if property := findProperty(n.properties, propertyID); property != nil {
			out = append(out, column(*property, false))
		}
	}
	for _, property := range n.properties {
		if !slices.Contains(shown, property.ID) {
			out = append(out, column(property, true))
		}
	}
	return out, nil
}

func viewName(name string) (string, error) {
	checked, err := propertyName(name)
	if err != nil {
		return "", fieldError("name")
	}
	return checked, nil
}

// startsDatabase: types a new database takes. The others need more than a name and a config (a relation needs
// its other database), so they are added to the database afterwards.
func startsDatabase(t PropertyType) bool {
	switch t {
	case TypeTitle, TypeRelation, TypeRollup, TypeFormula, TypeButton, TypeUniqueID:
		return false
	}
	return true
}

// AgentViews is the views of a database's own set, or of the linked view block link.
func (s *Store) AgentViews(ctx context.Context, workspaceID, databaseID, actorID id.ID,
	link *id.ID) ([]AgentViewDetail, error) {
	views, err := s.storedViews(ctx, workspaceID, databaseID, actorID, link)
	if err != nil {
		return nil, err
	}
	n, err := s.names(ctx, workspaceID, databaseID, actorID)
	if err != nil {
		return nil, err
	}
	out := make([]AgentViewDetail, len(views))
	for i, view := range views {
		out[i] = n.viewDetail(view)
	}
	return out, nil
}

func (s *Store) storedViews(ctx context.Context, workspaceID, databaseID, actorID id.ID,
	link *id.ID) ([]DatabaseView, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := open(ctx, tx, workspaceID, databaseID, actorID); err != nil {
		return nil, err
	}
	set := ownViews
	if link != nil {
		if _, err := requireLink(ctx, tx, databaseID, *link); err != nil {
			return nil, err
		}
		set = linkViews(*link)
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return nil, err
	}
	views, err := viewsInTx(ctx, tx, databaseID, set, properties)
	if err != nil {
		return nil, err
	}
	return views, tx.Rollback()
}

// AgentCreateView adds a view to the database's own set, or (link) to a linked view block.
func (s *Store) AgentCreateView(ctx context.Context, workspaceID, databaseID, actorID id.ID, spec AgentViewSpec,
	link *id.ID, requestID string, now timestamp.Millis) (AgentViewDetail, error) {
	n, err := s.names(ctx, workspaceID, databaseID, actorID)
	if err != nil {
		return AgentViewDetail{}, err
	}
	config := configForProperties(n.properties)
	if err := n.apply(&config, spec.layout()); err != nil {
		return AgentViewDetail{}, err
	}
	name, err := viewName(spec.Name)
	if err != nil {
		return AgentViewDetail{}, err
	}
	view, err := s.CreateView(ctx, workspaceID, databaseID, actorID,
		NewView{Name: name, ViewType: spec.viewType(), Config: &config, Link: link}, requestID, now)
	if err != nil {
		return AgentViewDetail{}, err
	}
	return n.viewDetail(view), nil
}

// AgentUpdateView changes the view viewID of a database's own set, or of the linked view block link.
func (s *Store) AgentUpdateView(ctx context.Context, workspaceID, databaseID, actorID, viewID id.ID, link *id.ID,
	changes AgentViewChanges, requestID string, now timestamp.Millis) (AgentViewDetail, error) {
	l := layout{filter: changes.Filter, sorts: changes.Sorts, columns: changes.Columns, groupBy: changes.GroupBy}
	reshapes := l.reshapes()
	if !reshapes && changes.Name == nil && changes.Position == nil {
		return AgentViewDetail{}, fieldError("changes")
	}
	update := ViewChanges{Position: changes.Position, Link: link}
	if changes.Name != nil {
		name, err := viewName(*changes.Name)
		if err != nil {
			return AgentViewDetail{}, err
		}
		update.Name = &name
	}
	if changes.Position != nil {
		if err := checkPosition(*changes.Position); err != nil {
			return AgentViewDetail{}, err
		}
	}
	n, err := s.names(ctx, workspaceID, databaseID, actorID)
	if err != nil {
		return AgentViewDetail{}, err
	}
	if reshapes {
		views, err := s.storedViews(ctx, workspaceID, databaseID, actorID, link)
		if err != nil {
			return AgentViewDetail{}, err
		}
		index := slices.IndexFunc(views, func(view DatabaseView) bool { return view.ID == viewID })
		if index < 0 {
			return AgentViewDetail{}, ErrViewNotFound
		}
		config := views[index].Config
		if err := n.apply(&config, l); err != nil {
			return AgentViewDetail{}, err
		}
		update.Config = &config
	}
	view, err := s.UpdateView(ctx, workspaceID, databaseID, viewID, actorID, update, requestID, now)
	if err != nil {
		return AgentViewDetail{}, err
	}
	return n.viewDetail(view), nil
}

// AgentSchema is the schema of a new database: a title property "Name", properties after it (nil: a "Tags"
// multi-select) and views (nil: one "Table" view). Views name properties as views of a database do.
func (s *Store) AgentSchema(ctx context.Context, workspaceID, actorID id.ID, properties []AgentPropertySpec,
	views []AgentViewSpec) (*DatabaseSchema, error) {
	if properties == nil {
		properties = []AgentPropertySpec{{Name: "Tags", Type: "multi_select"}}
	}
	if views == nil {
		views = []AgentViewSpec{{Name: "Table", Type: ViewTable}}
	}
	if len(properties) >= MaxProperties {
		return nil, fieldError("properties")
	}
	if len(views) == 0 || len(views) > MaxViews {
		return nil, fieldError("views")
	}
	parsed := []Property{{ID: id.New(), Name: "Name", Kind: PropertyKind{Type: TypeTitle}, Position: 0}}
	for index, spec := range properties {
		prefix := "properties[" + strconv.Itoa(index) + "]."
		t, ok := ParsePropertyType(spec.Type)
		if !ok || !startsDatabase(t) {
			return nil, fieldError(prefix + "type")
		}
		var config json.RawMessage
		if spec.Config != nil {
			known, err := withKnownOptions(spec.Config, nil)
			if err != nil {
				return nil, fieldError(prefix + "config")
			}
			if config, err = rawJSON(known); err != nil {
				return nil, err
			}
		}
		name, err := propertyName(spec.Name)
		if err != nil {
			return nil, fieldError(prefix + "name")
		}
		kind, err := ParseKind(t, config)
		if err != nil {
			return nil, withPrefix(err, prefix)
		}
		parsed = append(parsed, Property{ID: id.New(), Name: name, Kind: kind, Position: int64(index) + 1})
	}
	members, err := s.members(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	n := &names{properties: parsed, members: members, actorID: actorID}
	schemaViews := make([]SchemaView, len(views))
	for index, spec := range views {
		prefix := "views[" + strconv.Itoa(index) + "]."
		config := configForProperties(n.properties)
		if err := n.apply(&config, spec.layout()); err != nil {
			return nil, withPrefix(err, prefix)
		}
		name, err := viewName(spec.Name)
		if err != nil {
			return nil, withPrefix(err, prefix)
		}
		schemaViews[index] = SchemaView{Name: name, Type: spec.viewType(), Config: config}
	}
	// The options keep the ids that the views' filters name.
	schemaProperties := make([]SchemaProperty, len(n.properties))
	for i, property := range n.properties {
		config, err := rawJSON(property.Kind.ConfigJSON())
		if err != nil {
			return nil, err
		}
		schemaProperties[i] = SchemaProperty{ID: property.ID, Name: property.Name, Type: property.Kind.Type,
			Config: config}
	}
	schema, _, err := NewDatabaseSchema(schemaProperties, schemaViews)
	return schema, err
}
