package databases

// Databases for API tokens and MCP tools (spec P3 14.3). Keys are property names or ids, options go by
// name, people by user id or email, and queries filter and sort on the server (query.go). Results name options
// and show people as {id, name}.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	maxQueryRows     = 100 // rows per query page
	defaultQueryRows = 50
	maxAgentValues   = 50  // values per row write
	maxAgentTrash    = 100 // rows per trash request
)

type AgentPerson struct {
	ID id.ID `json:"id"`
	// Empty for someone who left the workspace.
	Name string `json:"name"`
}

// agentPage is a related page the reader can read.
type agentPage struct {
	ID    id.ID  `json:"id"`
	Title string `json:"title"`
}

type AgentOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Status options: todo, in_progress or done. Nil: absent.
	Group any `json:"group,omitempty"`
}

type AgentProperty struct {
	ID   id.ID        `json:"id"`
	Name string       `json:"name"`
	Type PropertyType `json:"type"`
	// The options of a select, multi_select or status property, in order. Nil: absent; empty: [].
	Options []AgentOption `json:"options,omitzero"`
	// The rest of the config, such as a number's format (a percent stores 0.5 for 50%). Nil: absent.
	Config any `json:"config,omitempty"`
}

type AgentView struct {
	ID   id.ID    `json:"id"`
	Name string   `json:"name"`
	Type ViewType `json:"type"`
}

type AgentTemplate struct {
	ID   id.ID  `json:"id"`
	Name string `json:"name"`
}

// AgentDatabase is a database's schema: what a query and a row write can name.
type AgentDatabase struct {
	ID    id.ID   `json:"id"`
	Title string  `json:"title"`
	Icon  *string `json:"icon"`
	URL   string  `json:"url"`
	// Properties and views are read-only; rows and values stay writable.
	Locked     bool            `json:"locked"`
	RowCount   uint64          `json:"row_count"`
	Properties []AgentProperty `json:"properties"`
	Views      []AgentView     `json:"views"`
	Templates  []AgentTemplate `json:"templates"`
}

type AgentRow struct {
	ID        id.ID            `json:"id"`
	Title     string           `json:"title"`
	Icon      *string          `json:"icon"`
	URL       string           `json:"url"`
	CreatedAt timestamp.Millis `json:"created_at"`
	CreatedBy AgentPerson      `json:"created_by"`
	UpdatedAt timestamp.Millis `json:"updated_at"`
	UpdatedBy AgentPerson      `json:"updated_by"`
	// Every property but the title and the created and edited ones, by property name (by id when two
	// properties share the name); null is empty. Options show by name, people (also of a formula) as {id, name},
	// related pages as {id, title}, dates as {start, end}, unique IDs as "PREFIX-12".
	Values map[string]any `json:"values"`
	// Per relation key of Values: links to pages the reader cannot read, which Values leaves out. Absent: none.
	HiddenLinks map[string]uint64 `json:"hidden_links,omitempty"`
}

type AgentRowPage struct {
	Items []AgentRow `json:"items"`
	// Send it as cursor with the same query for the next page; null on the last page.
	NextCursor *string `json:"next_cursor"`
	// Rows that match the filter.
	Total uint64 `json:"total"`
}

// AgentQuery is a query as agents send it. Filter and Sorts are decoded JSON values (jsonx.Decode); nil is
// absent (null counts as absent too).
type AgentQuery struct {
	// The view filter shape; property_id takes a property name or id, value option names.
	Filter any
	// [{property_id, direction}], with names or ids.
	Sorts any
	// Starts from this view's filter and sorts: Filter must match too, Sorts replace its.
	ViewID *id.ID
	Limit  *int
	Cursor *string
	// IANA zone for relative dates and computed values; default UTC.
	TZ *string
}

type member struct {
	id    id.ID
	name  string
	email string
}

// names is the schema and the members that turn names into ids, and ids into names.
type names struct {
	properties []Property
	members    []member
	actorID    id.ID
}

// propertyByKey is the property key names: its id, else its exact name, else its name in any letter case. A
// name that two properties share is an error.
func propertyByKey(properties []Property, key, path string) (*Property, error) {
	if parsed, err := id.Parse(key); err == nil {
		if property := findProperty(properties, parsed); property != nil {
			return property, nil
		}
	}
	var exact []*Property
	for i := range properties {
		if properties[i].Name == key {
			exact = append(exact, &properties[i])
		}
	}
	switch len(exact) {
	case 1:
		return exact[0], nil
	case 0:
		lower := rustLower(key)
		var loose []*Property
		for i := range properties {
			if rustLower(properties[i].Name) == lower {
				loose = append(loose, &properties[i])
			}
		}
		if len(loose) == 1 {
			return loose[0], nil
		}
	}
	return nil, fieldError(path)
}

func (n *names) property(key, path string) (*Property, error) {
	return propertyByKey(n.properties, key, path)
}

// kindOptions is the (id, name) options of a select, multi_select or status.
func kindOptions(kind PropertyKind) []StatusOption {
	if !kind.HasOptions() {
		return nil
	}
	return kind.Options
}

// optionID is the option text names: by id, else exact name, else name in any letter case.
func optionID(kind PropertyKind, text string) (string, bool) {
	options := kindOptions(kind)
	for _, option := range options {
		if option.ID == text {
			return option.ID, true
		}
	}
	for _, option := range options {
		if option.Name == text {
			return option.ID, true
		}
	}
	lower := rustLower(text)
	for _, option := range options {
		if rustLower(option.Name) == lower {
			return option.ID, true
		}
	}
	return "", false
}

// personID is a user id, an email of a member, or "me" (kept as "me" when keepMe).
func (n *names) personID(text string, keepMe bool) (string, bool) {
	if text == "me" {
		if keepMe {
			return "me", true
		}
		return n.actorID.String(), true
	}
	if parsed, err := id.Parse(text); err == nil {
		return parsed.String(), true
	}
	lower := rustLower(text)
	for _, m := range n.members {
		if rustLower(m.email) == lower {
			return m.id.String(), true
		}
	}
	return "", false
}

func isPeople(t PropertyType) bool {
	return t == TypePerson || t == TypeCreatedBy || t == TypeLastEditedBy
}

// ids is option or people references (one or a list) as a list of ids; false when one is unknown. A value that
// is neither a string nor a list stays as it is.
func (n *names) ids(kind PropertyKind, value any, keepMe bool) (any, bool) {
	var items []any
	switch v := value.(type) {
	case []any:
		items = v
	case string:
		items = []any{v}
	default:
		return value, true
	}
	out := make([]any, 0, len(items))
	for _, item := range items {
		text, ok := item.(string)
		if !ok {
			return nil, false
		}
		var resolved string
		if isPeople(kind.Type) {
			resolved, ok = n.personID(text, keepMe)
		} else {
			resolved, ok = optionID(kind, text)
		}
		if !ok {
			return nil, false
		}
		out = append(out, resolved)
	}
	return out, true
}

// sortedKeys is the keys of a JSON object in sorted order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// inputValues is values as agents send them, as the internal row API takes them.
func (n *names) inputValues(raw map[string]any) ([]RawValue, error) {
	if len(raw) > maxAgentValues {
		return nil, fieldError("values")
	}
	out := make([]RawValue, 0, len(raw))
	for _, key := range sortedKeys(raw) {
		value := raw[key]
		path := "values." + key
		property, err := n.property(key, path)
		if err != nil {
			return nil, err
		}
		invalid := fieldError(path)
		if pageField(property.Kind) {
			return nil, invalid
		}
		text, isText := value.(string)
		switch t := property.Kind.Type; {
		case (t == TypeSelect || t == TypeStatus) && isText:
			option, ok := optionID(property.Kind, text)
			if !ok {
				return nil, invalid
			}
			value = option
		case t == TypeMultiSelect || t == TypePerson:
			converted, ok := n.ids(property.Kind, value, false)
			if !ok {
				return nil, invalid
			}
			value = converted
		case t == TypeDate && isText:
			date, ok := dateValueFromText(text)
			if !ok {
				return nil, invalid
			}
			value = CellValue{Kind: CellDate, Date: date}.ToJSON()
		}
		out = append(out, RawValue{PropertyID: property.ID, Value: value})
	}
	return out, nil
}

// filter is a filter as agents send it, checked as a view's filter.
func (n *names) filter(raw any) (FilterGroup, error) {
	node, err := n.filterNode(raw, "filter")
	if err != nil {
		return FilterGroup{}, err
	}
	group := FilterGroup{Op: GroupAnd, Children: []FilterNode{node}}
	if node.Group != nil {
		group = *node.Group
	}
	types := make(map[id.ID]PropertyType, len(n.properties))
	for _, property := range n.properties {
		types[property.ID] = filterType(property.Kind)
	}
	rules := 0
	if err := group.check("filter", 1, types, &rules); err != nil {
		return FilterGroup{}, err
	}
	return group, nil
}

func (n *names) filterNode(raw any, path string) (FilterNode, error) {
	invalid := func(field string) error { return fieldError(path + field) }
	object, ok := raw.(map[string]any)
	if !ok {
		return FilterNode{}, invalid("")
	}
	if children, ok := object["children"]; ok {
		op := GroupAnd
		if text, ok := object["op"].(string); ok {
			switch text {
			case "and":
			case "or":
				op = GroupOr
			default:
				return FilterNode{}, invalid(".op")
			}
		}
		items, ok := children.([]any)
		if !ok {
			return FilterNode{}, invalid(".children")
		}
		nodes := make([]FilterNode, 0, len(items))
		for index, child := range items {
			node, err := n.filterNode(child, path+".children["+strconv.Itoa(index)+"]")
			if err != nil {
				return FilterNode{}, err
			}
			nodes = append(nodes, node)
		}
		return FilterNode{Group: &FilterGroup{Op: op, Children: nodes}}, nil
	}
	key, ok := object["property_id"].(string)
	if !ok {
		return FilterNode{}, invalid(".property_id")
	}
	property, err := n.property(key, path+".property_id")
	if err != nil {
		return FilterNode{}, err
	}
	operatorText, ok := object["operator"].(string)
	operator := FilterOperator(operatorText)
	if !ok || !slices.Contains(filterOperators, operator) {
		return FilterNode{}, invalid(".operator")
	}
	value := object["value"]
	switch t := property.Kind.Type; {
	case (property.Kind.HasOptions() || isPeople(t)) && value != "":
		converted, ok := n.ids(property.Kind, value, true)
		if !ok {
			return FilterNode{}, invalid(".value")
		}
		value = converted
	case t == TypeUniqueID:
		if text, ok := value.(string); ok {
			number, ok := uniqueIDNumber(property.Kind, text)
			if !ok {
				return FilterNode{}, invalid(".value")
			}
			value = json.Number(strconv.FormatInt(number, 10))
		}
	}
	return FilterNode{Rule: &FilterRule{PropertyID: property.ID, Operator: operator, Value: value}}, nil
}

// sorts is sorts as agents send them.
func (n *names) sorts(raw any) ([]ViewSort, error) {
	items, ok := raw.([]any)
	if !ok || len(items) > MaxSorts {
		return nil, fieldError("sorts")
	}
	out := make([]ViewSort, 0, len(items))
	for index, item := range items {
		path := "sorts[" + strconv.Itoa(index) + "]"
		object, _ := item.(map[string]any)
		key, ok := object["property_id"].(string)
		if !ok {
			return nil, fieldError(path + ".property_id")
		}
		property, err := n.property(key, path+".property_id")
		if err != nil {
			return nil, err
		}
		direction := SortAsc
		if text, ok := object["direction"].(string); ok {
			switch text {
			case "asc":
			case "desc":
				direction = SortDesc
			default:
				return nil, fieldError(path + ".direction")
			}
		}
		out = append(out, ViewSort{PropertyID: property.ID, Direction: direction})
	}
	return out, nil
}

func (n *names) person(personID id.ID) AgentPerson {
	for _, m := range n.members {
		if m.id == personID {
			return AgentPerson{ID: personID, Name: m.name}
		}
	}
	return AgentPerson{ID: personID}
}

func (n *names) row(row DatabaseRow, related map[string]RelatedPage, origin string, workspaceID id.ID) AgentRow {
	counts := map[string]int{}
	for _, property := range n.properties {
		counts[property.Name]++
	}
	values := map[string]any{}
	hidden := map[string]uint64{}
	for i := range n.properties {
		property := &n.properties[i]
		if pageField(property.Kind) {
			continue
		}
		propertyID := property.ID.String()
		key := property.Name
		if counts[property.Name] > 1 {
			key = propertyID
		}
		if count, ok := row.HiddenLinks[propertyID]; ok {
			hidden[key] = count
		}
		raw, present := row.Values[propertyID]
		values[key] = n.outputValue(property, raw, present, related)
	}
	return AgentRow{ID: row.ID, URL: rowURL(origin, row.ID, workspaceID), Title: row.Title, Icon: row.Icon,
		CreatedAt: row.CreatedAt, CreatedBy: n.person(row.CreatedBy), UpdatedAt: row.UpdatedAt,
		UpdatedBy: n.person(row.UpdatedBy), Values: values, HiddenLinks: hidden}
}

func (n *names) outputValue(property *Property, raw any, present bool, related map[string]RelatedPage) any {
	kind := property.Kind
	parsed := func() *CellValue {
		if !present {
			return nil
		}
		value, err := parseValue(kind, raw)
		if err != nil {
			return nil
		}
		return value
	}
	switch kind.Type {
	case TypeStatus:
		if value := parsed(); value != nil && value.Kind == CellChoice {
			return kind.OptionName(value.Text)
		}
		for _, option := range kind.Options {
			if option.Group == GroupTodo {
				return option.Name
			}
		}
		return nil
	case TypeSelect:
		if value := parsed(); value != nil && value.Kind == CellChoice {
			return kind.OptionName(value.Text)
		}
		return nil
	case TypeMultiSelect:
		if value := parsed(); value != nil && value.Kind == CellChoices {
			out := make([]string, len(value.Choices))
			for i, choice := range value.Choices {
				out[i] = kind.OptionName(choice)
			}
			return out
		}
		return nil
	case TypePerson:
		if value := parsed(); value != nil && value.Kind == CellPeople {
			out := make([]AgentPerson, len(value.People))
			for i, personID := range value.People {
				out[i] = n.person(personID)
			}
			return out
		}
		return nil
	case TypeCheckbox:
		return parsed() != nil
	case TypeText, TypeNumber, TypeDate, TypeURL:
		if value := parsed(); value != nil {
			return value.ToJSON()
		}
		return nil
	case TypeUniqueID:
		if value := parsed(); value != nil && value.Kind == CellUniqueID {
			return uniqueIDText(kind, value.UniqueID)
		}
		return nil
	case TypeRelation:
		if items, ok := raw.([]any); present && ok && len(items) > 0 {
			out := make([]any, len(items))
			for i, item := range items {
				out[i] = n.formulaValue(formulaScalar(FormulaPage), item, related)
			}
			return out
		}
		return nil
	case TypeFormula:
		if !present {
			return nil
		}
		return n.formulaValue(kind.Formula.ResultType, raw, related)
	}
	// Rollups and the other later types: as the read path returned them.
	return raw
}

// formulaValue is a computed value of resultType with its people as {id, name} and its pages as {id, title}; an
// error ({"error": …}) and the other types stay as they are.
func (n *names) formulaValue(resultType FormulaType, raw any, related map[string]RelatedPage) any {
	if resultType.isList() {
		if items, ok := raw.([]any); ok {
			out := make([]any, len(items))
			for i, item := range items {
				out[i] = n.formulaValue(resultType.item(), item, related)
			}
			return out
		}
		return raw
	}
	text, ok := raw.(string)
	if !ok {
		return raw
	}
	switch resultType.Base {
	case FormulaPerson:
		if parsed, err := id.Parse(text); err == nil {
			return n.person(parsed)
		}
	case FormulaPage:
		if parsed, err := id.Parse(text); err == nil {
			return agentPage{ID: parsed, Title: related[text].Title}
		}
	}
	return raw
}

// InvalidDetail is what an InvalidError field of an agent request means, for its error message.
func InvalidDetail(field string) string {
	switch field {
	case "limit":
		return "Send a limit from 1 to 100."
	case "cursor":
		return "The cursor is not a next_cursor of this query. Send the previous page's next_cursor with the same filter, sorts, view_id and tz."
	case "tz":
		return "Send an IANA time zone name, such as Europe/Budapest."
	case "row_ids":
		return "Send 1 to 100 row ids."
	case "values":
		return "Send at most 50 values."
	case "sorts":
		return "Send a list of at most 10 sorts."
	case "title":
		return "Send a title of at most 500 characters."
	case "template_id":
		return "No template of this database has this id. Send the id of one of the database's templates (its templates list), or leave template_id out."
	case "property":
		return "No property has this name or id, or two properties share the name: use the property id from get_database."
	case "name":
		return "Send a name of 1 to 200 characters."
	case "type":
		return "Send one of these types: text, number, select, multi_select, status, date, person, checkbox, url, email, phone, files, unique_id, relation, rollup, created_time, created_by, last_edited_time, last_edited_by, button, formula. The title property cannot be added and cannot change its type."
	case "position":
		return "Send a position of 0 or more."
	case "changes":
		return "Send at least one field to change: name or position, and for a property type, config or add_options, for a view filter, sorts, columns or group_by."
	case "add_options":
		return "add_options takes option names or {name, color, group} objects, only for a select, multi-select or status property, and not together with config."
	}
	switch {
	case strings.HasPrefix(field, "config"):
		return "The config does not fit the property's type. Select, multi-select and status take {\"options\": [...]}: names or {id, name, color, group} objects, at most 200, with names of 1 to 200 characters; group (todo, in_progress, done) only for a status. Colors: default, gray, brown, orange, yellow, green, blue, purple, pink, red. For other types, send the shape that get_database shows in the property's config."
	case strings.HasSuffix(field, ".property_id"):
		return "No property has this name or id, or two properties share the name: use the property id."
	case strings.HasSuffix(field, ".operator"):
		return "The operator does not fit the property's type."
	}
	switch field {
	case "group_by":
		return "group_by takes the name or id of a select, status, multi-select or person property."
	case "link_id":
		return "No linked view of this database has this id."
	case "host_page_id":
		return "host_page_id takes the id of a doc that you can edit; a database page cannot show a linked view."
	case "from_view_id":
		return "from_view_id takes the id of one of the database's own views."
	}
	switch {
	case strings.HasPrefix(field, "columns"):
		return "columns takes property names or ids. No property has the name, or two properties share it: use the property id."
	case strings.HasPrefix(field, "properties"):
		return "A new database takes at most 99 properties besides its title, each with a name and a type that a new database allows: text, number, select, multi_select, status, date, person, checkbox, url, email, phone, files, created_time, created_by, last_edited_time or last_edited_by. Add other types after the database exists."
	case strings.HasPrefix(field, "views"):
		return "A new database takes 1 to 50 views, each with a name, a type and a filter, sorts, columns and group_by that name the database's properties and options."
	}
	return "The value is invalid for this database: an unknown or shared property name, an unknown option or member, or a value of the wrong type."
}

// pageField: properties that read the row's page (its title, and who made and edited it when). Rows show them as
// their own fields, and only the title changes, through title.
func pageField(kind PropertyKind) bool {
	switch kind.Type {
	case TypeTitle, TypeCreatedTime, TypeCreatedBy, TypeLastEditedTime, TypeLastEditedBy:
		return true
	}
	return false
}

// uniqueIDNumber is the number of a unique ID as text: "PREFIX-12" (the prefix in any ASCII letter case) or
// "12".
func uniqueIDNumber(kind PropertyKind, text string) (int64, bool) {
	number := text
	if kind.Type == TypeUniqueID && kind.UniqueID.Prefix != nil {
		prefix := *kind.UniqueID.Prefix
		// A prefix cut inside a character is not a match; bytes that match a whole prefix end on one anyway.
		if len(text) >= len(prefix) && asciiFold(text[:len(prefix)]) == asciiFold(prefix) {
			if rest, ok := strings.CutPrefix(text[len(prefix):], "-"); ok {
				number = rest
			}
		}
	}
	value, err := strconv.ParseInt(number, 10, 64)
	return value, err == nil
}

// asciiFold lowercases ASCII letters only (eq_ignore_ascii_case compares the rest byte for byte).
func asciiFold(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, text)
}

func rowURL(origin string, rowID, workspaceID id.ID) string {
	return origin + "/docs/" + rowID.String() + "?workspace=" + workspaceID.String()
}

// queryHash is the hash part of a query's opaque cursor: of what the query matches (sha256 of the JSON text of
// {filter, sorts, tz, view_id} with sorted keys, first 8 bytes as hex).
func queryHash(filter FilterGroup, sorts []ViewSort, viewID *id.ID, tz string) string {
	var view any
	if viewID != nil {
		view = viewID.String()
	}
	text, _ := jsonx.Marshal(toValue(map[string]any{"filter": filter, "sorts": nonNil(sorts), "view_id": view,
		"tz": tz}))
	digest := sha256.Sum256(text)
	return hex.EncodeToString(digest[:8])
}

func cursorOffset(cursor *string, hash string) (uint64, error) {
	if cursor == nil {
		return 0, nil
	}
	offset, rest, ok := strings.Cut(*cursor, ".")
	if !ok || rest != hash {
		return 0, fieldError("cursor")
	}
	// An optional +, then digits.
	digits := strings.TrimPrefix(offset, "+")
	if digits == "" || strings.ContainsAny(digits[:1], "+-") {
		return 0, fieldError("cursor")
	}
	value, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0, fieldError("cursor")
	}
	return value, nil
}

// queryZone is the time zone of a ComputeScope's zone name.
func queryZone(name string) (*time.Location, bool) {
	if name == "" || name == "Local" {
		return nil, false
	}
	zone, err := time.LoadLocation(name)
	return zone, err == nil
}

func (s *Store) names(ctx context.Context, workspaceID, databaseID, actorID id.ID) (*names, error) {
	properties, err := s.Properties(ctx, workspaceID, databaseID, actorID)
	if err != nil {
		return nil, err
	}
	members, err := s.members(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	return &names{properties: properties, members: members, actorID: actorID}, nil
}

// members is the members of the workspace, for names, emails and "me" in filters and values.
func (s *Store) members(ctx context.Context, workspaceID id.ID) ([]member, error) {
	var out []member
	err := each(ctx, s.db.Pool(), "SELECT users.id, users.display_name, users.email FROM memberships "+
		"JOIN users ON users.id = memberships.user_id WHERE memberships.workspace_id = $1",
		[]any{workspaceID.String()}, func(rows *sql.Rows) error {
			var userID string
			var name, email sql.NullString
			if err := rows.Scan(&userID, &name, &email); err != nil {
				return err
			}
			parsed, err := id.Parse(userID)
			if err != nil {
				return nil
			}
			out = append(out, member{id: parsed, name: name.String, email: email.String})
			return nil
		})
	return out, err
}

// AgentDatabase is the schema of a database the actor can read.
func (s *Store) AgentDatabase(ctx context.Context, workspaceID, databaseID, actorID id.ID,
	origin string) (AgentDatabase, error) {
	detail, err := s.Get(ctx, workspaceID, databaseID, actorID, nil)
	if err != nil {
		return AgentDatabase{}, err
	}
	properties := make([]AgentProperty, len(detail.Properties))
	for i, property := range detail.Properties {
		out := AgentProperty{ID: property.ID, Name: property.Name, Type: property.Type}
		if config, ok := property.Config.(map[string]any); ok {
			rest := make(map[string]any, len(config))
			for key, value := range config {
				rest[key] = value
			}
			if raw, had := rest["options"]; had {
				delete(rest, "options")
				if list, ok := raw.([]any); ok {
					out.Options = make([]AgentOption, len(list))
					for j, item := range list {
						option, _ := item.(map[string]any)
						optionID, _ := option["id"].(string)
						name, _ := option["name"].(string)
						out.Options[j] = AgentOption{ID: optionID, Name: name, Group: option["group"]}
					}
				}
			}
			if len(rest) > 0 {
				out.Config = rest
			}
		}
		properties[i] = out
	}
	views := make([]AgentView, len(detail.Views))
	for i, view := range detail.Views {
		views[i] = AgentView{ID: view.ID, Name: view.Name, Type: view.Type}
	}
	templates := make([]AgentTemplate, len(detail.Templates))
	for i, template := range detail.Templates {
		templates[i] = AgentTemplate{ID: template.ID, Name: template.Name}
	}
	return AgentDatabase{ID: detail.Database.ID, URL: rowURL(origin, detail.Database.ID, workspaceID),
		Title: detail.Database.Title, Icon: detail.Database.Icon, Locked: detail.Database.Locked,
		RowCount: detail.Database.RowCount, Properties: properties, Views: views, Templates: templates}, nil
}

// AgentQuery is one page of the rows that match a query, filtered and sorted in memory.
func (s *Store) AgentQuery(ctx context.Context, workspaceID, databaseID, actorID id.ID, input AgentQuery,
	origin string) (AgentRowPage, error) {
	limit := defaultQueryRows
	if input.Limit != nil {
		limit = *input.Limit
	}
	if limit < 1 || limit > maxQueryRows {
		return AgentRowPage{}, fieldError("limit")
	}
	scope, ok := ScopeWithTZ(workspaceID, actorID, input.TZ)
	if !ok {
		return AgentRowPage{}, fieldError("tz")
	}
	location, ok := queryZone(scope.TZ)
	if !ok {
		return AgentRowPage{}, fieldError("tz")
	}
	n, err := s.names(ctx, workspaceID, databaseID, actorID)
	if err != nil {
		return AgentRowPage{}, err
	}
	filter := FilterGroup{Op: GroupAnd, Children: []FilterNode{}}
	if input.Filter != nil {
		if filter, err = n.filter(input.Filter); err != nil {
			return AgentRowPage{}, err
		}
	}
	sorts := []ViewSort{}
	if input.Sorts != nil {
		if sorts, err = n.sorts(input.Sorts); err != nil {
			return AgentRowPage{}, err
		}
	}
	detail, err := s.GetWith(ctx, scope, databaseID, nil)
	if err != nil {
		return AgentRowPage{}, err
	}
	if input.ViewID != nil {
		index := slices.IndexFunc(detail.Views, func(view DatabaseView) bool { return view.ID == *input.ViewID })
		if index < 0 {
			return AgentRowPage{}, ErrViewNotFound
		}
		view := detail.Views[index]
		if len(filter.Children) == 0 {
			filter = view.Config.Filter
		} else {
			own := view.Config.Filter
			sent := filter
			filter = FilterGroup{Op: GroupAnd, Children: []FilterNode{{Group: &own}, {Group: &sent}}}
		}
		if input.Sorts == nil {
			sorts = slices.Clone(view.Config.Sorts)
		}
	}
	hash := queryHash(filter, sorts, input.ViewID, scope.TZ)
	offset, err := cursorOffset(input.Cursor, hash)
	if err != nil {
		return AgentRowPage{}, err
	}
	query := QueryContext{UserID: actorID, Now: time.Now(), Location: location, Members: map[id.ID]string{},
		Related: map[string]string{}}
	for _, m := range n.members {
		query.Members[m.id] = m.name
	}
	for pageID, page := range detail.RelatedPages {
		query.Related[pageID] = page.Title
	}
	matched := filterRows(detail.Rows, n.properties, filter, &query)
	rows := sortPage(matched, n.properties, sorts, &query, nil, len(matched)).rows
	total := uint64(len(rows))
	end := total
	if offset < total && offset+uint64(limit) < total {
		end = offset + uint64(limit)
	}
	items := []AgentRow{}
	for i := offset; i < end; i++ {
		items = append(items, n.row(rows[i], detail.RelatedPages, origin, workspaceID))
	}
	page := AgentRowPage{Items: items, Total: total}
	if end < total {
		next := strconv.FormatUint(end, 10) + "." + hash
		page.NextCursor = &next
	}
	return page, nil
}

// AgentRow is a live row of the database, with its computed values.
func (s *Store) AgentRow(ctx context.Context, workspaceID, databaseID, rowID, actorID id.ID,
	origin string) (AgentRow, error) {
	n, err := s.names(ctx, workspaceID, databaseID, actorID)
	if err != nil {
		return AgentRow{}, err
	}
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return AgentRow{}, err
	}
	defer tx.Rollback()
	if _, err := open(ctx, tx, workspaceID, databaseID, actorID); err != nil {
		return AgentRow{}, err
	}
	rows, err := rowsInTx(ctx, tx, databaseID, &rowID)
	if err != nil {
		return AgentRow{}, err
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return AgentRow{}, err
	}
	computed, err := computedFill(ctx, tx, UTCScope(workspaceID, actorID), databaseID, properties, rows)
	if err != nil {
		return AgentRow{}, err
	}
	if err := tx.Rollback(); err != nil {
		return AgentRow{}, err
	}
	if len(rows) == 0 {
		return AgentRow{}, ErrNotFound
	}
	return n.row(rows[len(rows)-1], computed.RelatedPages, origin, workspaceID), nil
}

// AgentValues is values as agents send them (names or ids as keys, option names, emails), as UpdateValues and
// CreateRow take them. values is a decoded JSON object (jsonx.Decode); the result follows its sorted keys.
func (s *Store) AgentValues(ctx context.Context, workspaceID, databaseID, actorID id.ID,
	values map[string]any) ([]RawValue, error) {
	if len(values) == 0 {
		return []RawValue{}, nil
	}
	n, err := s.names(ctx, workspaceID, databaseID, actorID)
	if err != nil {
		return nil, err
	}
	return n.inputValues(values)
}

// AgentValueError is err with a values.<property id> field named by the key the agent sent for that property,
// as the errors of AgentValues are. ids are the property ids of AgentValues' result, in order.
func AgentValueError(err error, raw map[string]any, ids []id.ID) error {
	var invalid *InvalidError
	if !errors.As(err, &invalid) {
		return err
	}
	keys := sortedKeys(raw)
	for i := 0; i < len(keys) && i < len(ids); i++ {
		if invalid.Field == "values."+ids[i].String() {
			return fieldError("values." + keys[i])
		}
	}
	return err
}

// AgentTrashRows trashes the live rows among rowIDs (see TrashRows) and returns how many.
func (s *Store) AgentTrashRows(ctx context.Context, workspaceID, databaseID, actorID id.ID, rowIDsIn []id.ID,
	requestID string, now timestamp.Millis) (uint64, error) {
	if len(rowIDsIn) == 0 || len(rowIDsIn) > maxAgentTrash {
		return 0, fieldError("row_ids")
	}
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	page, err := open(ctx, tx, workspaceID, databaseID, actorID)
	if err != nil {
		return 0, err
	}
	live, err := rowIDs(ctx, tx, workspaceID, page.space(actorID), databaseID, databaseID)
	if err != nil {
		return 0, err
	}
	if err := tx.Rollback(); err != nil {
		return 0, err
	}
	trashed := map[id.ID]bool{}
	for _, rowID := range rowIDsIn {
		if slices.Contains(live, rowID) {
			trashed[rowID] = true
		}
	}
	if err := s.TrashRows(ctx, workspaceID, databaseID, actorID, rowIDsIn, requestID, now); err != nil {
		return 0, err
	}
	return uint64(len(trashed)), nil
}
