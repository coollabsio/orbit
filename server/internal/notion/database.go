package notion

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// A Notion data source as an Orbit database (pure): the schema with its views, and the
// values of each row. The import fetches the data source, its views and rows first and writes the result
// through the databases package, which checks every config and value again.
//
// Orbit ids are derived from the database page id and the Notion ids (property id, option id), so a resumed
// import finds the properties and options it created before without storing a map.

// Members are the Orbit members by lowercase email.
type Members = map[string]ResolvedMember

// maxDepth is the nesting followed in Notion filters and rollup values (untrusted input).
const maxDepth = 8

// Source is a data source as the import fetched it.
type Source struct {
	DataSource NotionDataSource
	// Views are the views of this data source, in Notion's order; nil when Notion did not return them.
	Views *[]NotionView
	// Rows are the rows in Notion order.
	Rows []NotionPage
}

// DatabasePlan is the schema of a new Orbit database, and what it could not carry over.
type DatabasePlan struct {
	Properties []databases.SchemaProperty
	Views      []databases.SchemaView
	Report     ConvertReport
}

// RowPlan is a row's title, icon and values for `POST …/rows`, and what they could not carry over.
type RowPlan struct {
	Title  string
	Icon   *string
	Values []databases.RawValue
	Report ConvertReport
}

// PaginatedProperty is a row value that the page object may cut (paginated_properties).
type PaginatedProperty struct {
	Name string
	ID   string
	Kind string
}

// RowFile is a Notion-hosted file of a files property: its signed URL and its name.
type RowFile struct {
	URL  string
	Name *string
}

// RowFileProperty is a files property of a row (by Notion property id) with its Notion-hosted files.
type RowFileProperty struct {
	NotionID string
	Files    []RowFile
}

// PropertyID is the Orbit property id for a Notion property of the database page `database`.
func PropertyID(database id.ID, notionPropertyID string) id.ID {
	digest := sha256.Sum256([]byte(database.String() + "/" + decodePropertyID(notionPropertyID)))
	digits := hex.EncodeToString(digest[:])
	base := database.String()
	// The database id's time prefix, version 7 and the RFC 4122 variant, so the id parses as a UUIDv7.
	return id.MustParse(fmt.Sprintf("%s-%s-7%s-%x%s-%s", base[0:8], base[9:13], digits[0:3], 8|(digest[2]&3),
		digits[5:8], digits[8:20]))
}

// OptionID is the Orbit option id for a Notion select, multi-select or status option.
func OptionID(property id.ID, notionOptionID string) string {
	digest := sha256.Sum256([]byte(property.String() + "/" + notionOptionID))
	return "n" + hex.EncodeToString(digest[:])[:24]
}

// decodePropertyID percent-decodes a Notion property id (`%3B%60IZ` → ";`IZ"); ids come encoded in some
// responses and raw in others.
func decodePropertyID(raw string) string {
	out := make([]byte, 0, len(raw))
	for index := 0; index < len(raw); {
		if raw[index] == '%' && index+2 < len(raw) && isHexDigit(raw[index+1]) && isHexDigit(raw[index+2]) {
			value, _ := strconv.ParseUint(raw[index+1:index+3], 16, 8)
			out = append(out, byte(value))
			index += 3
			continue
		}
		out = append(out, raw[index])
		index++
	}
	return lossyUTF8(out)
}

func isHexDigit(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F'
}

// lossyUTF8 is String::from_utf8_lossy: each maximal invalid subpart becomes one U+FFFD.
func lossyUTF8(data []byte) string {
	if utf8.Valid(data) {
		return string(data)
	}
	var out strings.Builder
	for index := 0; index < len(data); {
		r, size := utf8.DecodeRune(data[index:])
		if r != utf8.RuneError || size > 1 {
			out.Write(data[index : index+size])
			index += size
			continue
		}
		out.WriteRune(utf8.RuneError)
		index += invalidSubpart(data[index:])
	}
	return out.String()
}

// invalidSubpart is the length of the invalid sequence at the start of data (at least 1): a lead byte and the
// continuation bytes that could still have completed it.
func invalidSubpart(data []byte) int {
	lead := data[0]
	var want int
	low, high := byte(0x80), byte(0xBF)
	switch {
	case lead >= 0xC2 && lead <= 0xDF:
		want = 1
	case lead == 0xE0:
		want, low = 2, 0xA0
	case lead == 0xED:
		want, high = 2, 0x9F
	case lead >= 0xE1 && lead <= 0xEF:
		want = 2
	case lead == 0xF0:
		want, low = 3, 0x90
	case lead == 0xF4:
		want, high = 3, 0x8F
	case lead >= 0xF1 && lead <= 0xF3:
		want = 3
	default:
		return 1
	}
	length := 1
	for length <= want && length < len(data) {
		b := data[length]
		if b < low || b > high {
			break
		}
		low, high = 0x80, 0xBF
		length++
	}
	return length
}

// plannedOption is a select, multi-select or status option: its Notion id and its name.
type plannedOption struct {
	notionID string
	name     string
}

// statusGroup is a Notion status group: its name and the Notion ids of its options.
type statusGroup struct {
	name string
	ids  []string
}

// plannedProperty is one Notion property and the Orbit property it becomes.
type plannedProperty struct {
	notionID     string
	notionType   string
	name         string
	id           id.ID
	propertyType databases.PropertyType
	config       any
	options      []plannedOption
	groups       []statusGroup
}

// PlanDatabase plans the Orbit database for a data source: one property per Notion property type Orbit can
// hold (static values for computed Notion types), and one table view per Notion view.
func PlanDatabase(database id.ID, source *Source, members Members) DatabasePlan {
	report := NewConvertReport()
	rows := source.Rows
	var planned []plannedProperty
	for _, name := range SortedKeys(source.DataSource.Properties) {
		schema := source.DataSource.Properties[name]
		notionType, ok := StrAt(schema, "type")
		if !ok {
			continue
		}
		notionID, ok := StrAt(schema, "id")
		if !ok {
			notionID = name
		}
		propertyID := PropertyID(database, notionID)
		config, _ := jsonField(schema, notionType)
		values := func() []any {
			var out []any
			for i := range rows {
				value, ok := rows[i].Properties[name]
				if !ok {
					continue
				}
				if data, ok := jsonField(value, notionType); ok {
					out = append(out, data)
				}
			}
			return out
		}
		// The first value whose result (`{type, <type>: …}`) is not null: its type.
		resultType := func() string {
			for _, value := range values() {
				kind, ok := StrAt(value, "type")
				if !ok {
					continue
				}
				if result, ok := jsonField(value, kind); ok && result != nil {
					return kind
				}
			}
			return ""
		}
		var options []plannedOption
		var groups []statusGroup
		var propertyType databases.PropertyType
		var orbitConfig any = map[string]any{}
		switch notionType {
		case "title":
			propertyType = databases.TypeTitle
		case "rich_text":
			propertyType = databases.TypeText
		case "email":
			propertyType = databases.TypeEmail
		case "phone_number":
			propertyType = databases.TypePhone
		case "unique_id":
			propertyType, orbitConfig = databases.TypeUniqueID, uniqueIDConfig(config)
		case "number":
			format, ok := StrAt(config, "format")
			propertyType = databases.TypeNumber
			orbitConfig = numberConfig(format, ok, &report)
		case "select", "multi_select", "status":
			status := notionType == "status"
			if status {
				groups = statusGroups(config)
			}
			var list []any
			options, list = planOptions(propertyID, config, groups, status, &report)
			switch notionType {
			case "select":
				propertyType = databases.TypeSelect
			case "multi_select":
				propertyType = databases.TypeMultiSelect
			default:
				propertyType = databases.TypeStatus
			}
			orbitConfig = map[string]any{"options": list}
		case "date", "created_time", "last_edited_time":
			propertyType = databases.TypeDate
		case "people":
			propertyType = databases.TypePerson
		case "checkbox":
			propertyType = databases.TypeCheckbox
		case "url":
			propertyType = databases.TypeURL
		case "files":
			// Uploaded files are downloaded with the row's body (import).
			propertyType = databases.TypeFiles
		case "relation":
			countLossy(&report, "relation_titles")
			propertyType = databases.TypeText
		case "created_by", "last_edited_by":
			allMembers := true
			for _, user := range values() {
				if _, ok := memberID(user, members); user != nil && !ok {
					allMembers = false
					break
				}
			}
			if allMembers {
				propertyType = databases.TypePerson
			} else {
				countLossy(&report, "people_as_text")
				propertyType = databases.TypeText
			}
		case "formula":
			countLossy(&report, "formula_values")
			switch resultType() {
			case "number":
				propertyType, orbitConfig = databases.TypeNumber, map[string]any{"format": "number"}
			case "boolean":
				propertyType = databases.TypeCheckbox
			case "date":
				propertyType = databases.TypeDate
			default:
				propertyType = databases.TypeText
			}
		case "rollup":
			countLossy(&report, "rollup_values")
			switch resultType() {
			case "number":
				propertyType, orbitConfig = databases.TypeNumber, map[string]any{"format": "number"}
			case "date":
				propertyType = databases.TypeDate
			default:
				propertyType = databases.TypeText
			}
		default:
			report.Skipped["property:"+notionType]++
			continue
		}
		planned = append(planned, plannedProperty{
			notionID:     notionID,
			notionType:   notionType,
			name:         cleanName(name, "Untitled"),
			id:           propertyID,
			propertyType: propertyType,
			config:       orbitConfig,
			options:      options,
			groups:       groups,
		})
	}

	sourceID, sourceOK := NormalizeID(source.DataSource.ID)
	var views []*NotionView
	if source.Views != nil {
		for i := range *source.Views {
			view := &(*source.Views)[i]
			viewID, viewOK := "", false
			if view.DataSourceID != nil {
				viewID, viewOK = NormalizeID(*view.DataSourceID)
			}
			if viewOK == sourceOK && viewID == sourceID {
				views = append(views, view)
			}
		}
	}
	// The first view's column order is the property order; the title leads otherwise.
	order := map[id.ID]int{}
	if len(views) > 0 {
		if columns, ok := viewColumns(views[0]); ok {
			index := 0
			for _, column := range columns {
				if property := lookupPlanned(planned, column.key); property != nil {
					order[property.id] = index
					index++
				}
			}
		}
	}
	rank := func(property *plannedProperty) (int, bool) {
		position, ok := order[property.id]
		if !ok {
			position = math.MaxInt
		}
		return position, property.propertyType != databases.TypeTitle
	}
	sort.SliceStable(planned, func(a, b int) bool {
		positionA, notTitleA := rank(&planned[a])
		positionB, notTitleB := rank(&planned[b])
		if positionA != positionB {
			return positionA < positionB
		}
		if notTitleA != notTitleB {
			return !notTitleA
		}
		return strings.ToLower(planned[a].name) < strings.ToLower(planned[b].name)
	})
	if len(planned) > databases.MaxProperties {
		for title := range planned {
			if planned[title].propertyType == databases.TypeTitle {
				if title >= databases.MaxProperties {
					last := databases.MaxProperties - 1
					planned[title], planned[last] = planned[last], planned[title]
				}
				break
			}
		}
		report.Lossy["properties_truncated"] += uint32(len(planned) - databases.MaxProperties)
		planned = planned[:databases.MaxProperties]
	}

	users := notionUsers(rows, members)
	schemaViews := []databases.SchemaView{}
	for i, view := range views {
		if i >= databases.MaxViews {
			break
		}
		schemaViews = append(schemaViews, planView(view, planned, users, &report))
	}
	if source.Views == nil {
		countLossy(&report, "views_unavailable")
	}
	if len(schemaViews) == 0 {
		schemaViews = append(schemaViews, databases.SchemaView{Name: "Table", Type: databases.ViewTable,
			Config: databases.DefaultViewConfig()})
	}
	properties := make([]databases.SchemaProperty, len(planned))
	for i, property := range planned {
		properties[i] = databases.SchemaProperty{ID: property.id, Name: property.name, Type: property.propertyType,
			Config: rawJSON(property.config)}
	}
	plan := DatabasePlan{Properties: properties, Views: schemaViews, Report: report}
	KeepLive(database, source, &plan)
	return plan
}

// rawJSON is a config value as the JSON text SchemaProperty carries.
func rawJSON(value any) []byte {
	text, err := jsonx.Marshal(value)
	if err != nil {
		return []byte("null")
	}
	return text
}

// uniqueIDConfig is a Notion unique ID's prefix, when Orbit can hold it (1 to 10 letters, digits or `_`).
func uniqueIDConfig(config any) any {
	var prefix any
	if text, ok := StrAt(config, "prefix"); ok {
		count := utf8.RuneCountInString(text)
		valid := count >= 1 && count <= 10
		for _, c := range text {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
				valid = false
			}
		}
		if valid {
			prefix = text
		}
	}
	return map[string]any{"prefix": prefix}
}

// RowFiles lists the Notion-hosted files of each `files` property of a row. External links are not files Orbit
// holds; they are counted as dropped.
func RowFiles(row *NotionPage, report *ConvertReport) []RowFileProperty {
	var properties []RowFileProperty
	for _, name := range SortedKeys(row.Properties) {
		value := row.Properties[name]
		if kind, ok := StrAt(value, "type"); !ok || kind != "files" {
			continue
		}
		notionID, ok := StrAt(value, "id")
		if !ok {
			notionID = name
		}
		files := []RowFile{}
		list, _ := jsonArray(value, "files")
		for _, file := range list {
			var fileName *string
			if text, ok := StrAt(file, "name"); ok {
				fileName = &text
			}
			url, ok := StrAt(file, "file", "url")
			if ok && len(files) < databases.MaxFiles {
				files = append(files, RowFile{URL: url, Name: fileName})
			} else {
				countLossy(report, "files_dropped")
			}
		}
		properties = append(properties, RowFileProperty{NotionID: notionID, Files: files})
	}
	return properties
}

func countLossy(report *ConvertReport, kind string) {
	report.ensure()
	report.Lossy[kind]++
}

// cleanName is a name trimmed to Orbit's 200 characters; fallback when empty.
func cleanName(name, fallback string) string {
	name = strings.TrimSpace(takeRunes(strings.TrimSpace(name), databases.MaxNameChars))
	if name == "" {
		return fallback
	}
	return name
}

// takeRunes is the first n characters of text.
func takeRunes(text string, n int) string {
	count := 0
	for index := range text {
		if count == n {
			return text[:index]
		}
		count++
	}
	return text
}

// currencies are the Notion number formats with an ISO 4217 code.
var currencies = map[string]string{
	"dollar": "USD", "australian_dollar": "AUD", "canadian_dollar": "CAD", "singapore_dollar": "SGD",
	"euro": "EUR", "pound": "GBP", "yen": "JPY", "ruble": "RUB", "rupee": "INR", "won": "KRW", "yuan": "CNY",
	"real": "BRL", "lira": "TRY", "rupiah": "IDR", "franc": "CHF", "hong_kong_dollar": "HKD",
	"new_zealand_dollar": "NZD", "krona": "SEK", "norwegian_krone": "NOK", "mexican_peso": "MXN", "rand": "ZAR",
	"new_taiwan_dollar": "TWD", "danish_krone": "DKK", "zloty": "PLN", "baht": "THB", "forint": "HUF",
	"koruna": "CZK", "shekel": "ILS", "chilean_peso": "CLP", "philippine_peso": "PHP", "dirham": "AED",
	"colombian_peso": "COP", "riyal": "SAR", "ringgit": "MYR", "leu": "RON", "argentine_peso": "ARS",
	"uruguayan_peso": "UYU", "peruvian_sol": "PEN", "vietnamese_dong": "VND", "pakistani_rupee": "PKR",
	"nigerian_naira": "NGN",
}

// numberConfig maps Notion number formats: currencies become `currency` with their ISO 4217 code; a format Orbit
// has no equivalent for (Bitcoin) shows plain numbers.
func numberConfig(format string, present bool, report *ConvertReport) any {
	if !present {
		format = "number"
	}
	switch format {
	case "number", "number_with_commas", "percent":
		return map[string]any{"format": format}
	}
	currency, ok := currencies[format]
	if !ok {
		countLossy(report, "number_format")
		return map[string]any{"format": "number"}
	}
	return map[string]any{"format": "currency", "currency": currency}
}

// statusGroups are the status groups in order.
func statusGroups(config any) []statusGroup {
	list, _ := jsonArray(config, "groups")
	groups := make([]statusGroup, 0, len(list))
	for _, group := range list {
		name, _ := StrAt(group, "name")
		ids := []string{}
		optionIDs, _ := jsonArray(group, "option_ids")
		for _, optionID := range optionIDs {
			if text, ok := optionID.(string); ok {
				ids = append(ids, text)
			}
		}
		groups = append(groups, statusGroup{name: name, ids: ids})
	}
	return groups
}

// orbitGroup places an option by Notion's three status groups by name (To-do, In progress, Complete), else by
// position.
func orbitGroup(groups []statusGroup, option string) string {
	index := -1
	for i, group := range groups {
		for _, optionID := range group.ids {
			if optionID == option {
				index = i
				break
			}
		}
		if index >= 0 {
			break
		}
	}
	if index < 0 {
		return "todo"
	}
	switch strings.ToLower(groups[index].name) {
	case "to-do", "to do", "todo":
		return "todo"
	case "in progress":
		return "in_progress"
	case "complete", "completed", "done":
		return "done"
	}
	switch index {
	case 0:
		return "todo"
	case 1:
		return "in_progress"
	}
	return "done"
}

var optionColors = map[string]bool{"gray": true, "brown": true, "orange": true, "yellow": true, "green": true,
	"blue": true, "purple": true, "pink": true, "red": true}

// planOptions lists options with derived ids, names and colors (Notion's ten colors are Orbit's); at most 200.
func planOptions(property id.ID, config any, groups []statusGroup, status bool,
	report *ConvertReport) ([]plannedOption, []any) {
	options, _ := jsonArray(config, "options")
	if len(options) > databases.MaxOptions {
		countLossy(report, "options_truncated")
		options = options[:databases.MaxOptions]
	}
	seen := map[string]bool{}
	var list []plannedOption
	out := []any{}
	for _, option := range options {
		notionID, ok := StrAt(option, "id")
		if !ok || seen[notionID] {
			continue
		}
		seen[notionID] = true
		rawName, _ := StrAt(option, "name")
		name := cleanName(rawName, "Untitled")
		color, ok := StrAt(option, "color")
		if !ok || !optionColors[color] {
			color = "default"
		}
		entry := map[string]any{"id": OptionID(property, notionID), "name": name, "color": color}
		if status {
			entry["group"] = orbitGroup(groups, notionID)
		}
		list = append(list, plannedOption{notionID: notionID, name: name})
		out = append(out, entry)
	}
	// Orbit needs a `todo` option (the value of a row without one).
	if status && len(out) > 0 {
		hasTodo := false
		for _, option := range out {
			if option.(map[string]any)["group"] == "todo" {
				hasTodo = true
			}
		}
		if !hasTodo {
			out[0].(map[string]any)["group"] = "todo"
		}
	}
	if status && len(out) == 0 {
		out = append(out, map[string]any{"id": OptionID(property, "orbit-default"), "name": "Not started",
			"color": "default", "group": "todo"})
	}
	return list, out
}

// memberID is the Orbit member of a Notion user object, matched by email (case-insensitive).
func memberID(user any, members Members) (string, bool) {
	email, ok := StrAt(user, "person", "email")
	if !ok {
		return "", false
	}
	member, ok := members[strings.ToLower(strings.TrimSpace(email))]
	return member.UserID, ok
}

// notionUsers maps Notion user id → Orbit member id, for every person seen in the rows.
func notionUsers(rows []NotionPage, members Members) map[string]string {
	users := map[string]string{}
	for i := range rows {
		for _, name := range SortedKeys(rows[i].Properties) {
			value := rows[i].Properties[name]
			kind, _ := StrAt(value, "type")
			var list []any
			switch kind {
			case "people":
				list, _ = jsonArray(value, "people")
			case "created_by", "last_edited_by":
				if user, ok := jsonField(value, kind); ok {
					list = []any{user}
				}
			default:
				continue
			}
			for _, user := range list {
				userID, ok := StrAt(user, "id")
				if !ok {
					continue
				}
				if member, ok := memberID(user, members); ok {
					users[userID] = member
				}
			}
		}
	}
	return users
}

// lookupPlanned finds a property by Notion id (encoded or not) or name.
func lookupPlanned(planned []plannedProperty, key string) *plannedProperty {
	decoded := decodePropertyID(key)
	for i := range planned {
		if decodePropertyID(planned[i].notionID) == decoded {
			return &planned[i]
		}
	}
	trimmed := strings.TrimSpace(key)
	for i := range planned {
		if planned[i].name == trimmed {
			return &planned[i]
		}
	}
	return nil
}

// viewColumn is an entry of a view's column list: the property id or name and its settings.
type viewColumn struct {
	key   string
	entry any
}

// viewColumns is a view's column list, when Notion has one.
func viewColumns(view *NotionView) ([]viewColumn, bool) {
	list, ok := jsonArray(view.Configuration, "properties")
	if !ok {
		return nil, false
	}
	columns := []viewColumn{}
	for _, entry := range list {
		if key, ok := StrAt(entry, "property_id"); ok {
			columns = append(columns, viewColumn{key: key, entry: entry})
		}
	}
	return columns, true
}

// boolField is value.get(key).and_then(Value::as_bool).
func boolField(value any, key string) (bool, bool) {
	field, _ := jsonField(value, key)
	flag, ok := field.(bool)
	return flag, ok
}

// isFalse is value.get(key).and_then(Value::as_bool) == Some(false).
func isFalse(value any, key string) bool {
	flag, ok := boolField(value, key)
	return ok && !flag
}

// planView maps one Notion view to an Orbit table, board, list or calendar view: name, columns, sorts and the
// flat AND part of the filter; a board also keeps its group and lane properties (when they became a type that
// can group) and "hide empty groups"; a board and a calendar keep their visible card properties, and a calendar
// its date property (when it became a date) and range. A gallery keeps its card preview and size, a timeline its
// date properties, zoom and table pane. Other layouts (chart, form, …) become tables.
func planView(view *NotionView, planned []plannedProperty, users map[string]string,
	report *ConvertReport) databases.SchemaView {
	kind := "table"
	if view.Kind != nil {
		kind = *view.Kind
	}
	var viewType databases.ViewType
	switch kind {
	case "board":
		viewType = databases.ViewBoard
	case "table":
		viewType = databases.ViewTable
	case "list":
		viewType = databases.ViewList
	case "calendar":
		viewType = databases.ViewCalendar
	case "gallery":
		viewType = databases.ViewGallery
	case "timeline":
		viewType = databases.ViewTimeline
	default:
		countLossy(report, "view_type:"+kind)
		viewType = databases.ViewTable
	}
	columns := []databases.ViewColumn{}
	var cardProperties []id.ID
	if list, ok := viewColumns(view); ok {
		seen := map[id.ID]bool{}
		for _, column := range list {
			property := lookupPlanned(planned, column.key)
			if property == nil || seen[property.id] {
				continue
			}
			seen[property.id] = true
			title := property.propertyType == databases.TypeTitle
			hidden := isFalse(column.entry, "visible")
			if (viewType == databases.ViewBoard || viewType == databases.ViewCalendar ||
				viewType == databases.ViewGallery) && !title && !hidden {
				cardProperties = append(cardProperties, property.id)
			}
			var width *uint64
			if raw, ok := jsonField(column.entry, "width"); ok {
				if value, ok := jsonU64(raw); ok {
					width = &value
				}
			}
			columns = append(columns, databases.NewViewColumn(property.id, title, width, hidden))
		}
		for i := range planned {
			if !seen[planned[i].id] {
				columns = append(columns, databases.NewViewColumn(planned[i].id,
					planned[i].propertyType == databases.TypeTitle, nil, false))
			}
		}
	}

	sorts := []databases.ViewSort{}
	sortsLost := false
	for _, sort := range view.Sorts {
		var property *plannedProperty
		if key, ok := StrAt(sort, "property"); ok {
			property = lookupPlanned(planned, key)
		}
		switch {
		case property == nil:
			sortsLost = true
		case property.propertyType == databases.TypeButton || property.propertyType == databases.TypeRelation:
			sortsLost = true
		case !hasSort(sorts, property.id):
			direction := databases.SortAsc
			if text, ok := StrAt(sort, "direction"); ok && text == "descending" {
				direction = databases.SortDesc
			}
			sorts = append(sorts, databases.ViewSort{PropertyID: property.id, Direction: direction})
		}
	}
	if len(sorts) > databases.MaxSorts {
		sorts = sorts[:databases.MaxSorts]
		sortsLost = true
	}
	if sortsLost {
		countLossy(report, "view_sort")
	}

	filters := filterMapping{planned: planned, users: users, complete: true}
	root := databases.FilterGroup{Op: databases.GroupAnd, Children: []databases.FilterNode{}}
	if view.Filter != nil {
		node, err := filters.node(view.Filter, 1)
		switch {
		case err != nil:
			filters.complete = false
		case node == nil:
		case node.Group != nil:
			root = *node.Group
		default:
			root.Children = append(root.Children, *node)
		}
	}
	var quick []databases.FilterNode
	for _, key := range SortedKeys(view.QuickFilters) {
		condition, ok := view.QuickFilters[key].(map[string]any)
		if !ok || len(condition) == 0 {
			continue
		}
		leaf := make(map[string]any, len(condition)+1)
		for name, value := range condition {
			leaf[name] = value
		}
		leaf["property"] = key
		if node := filters.leaf(leaf); node != nil {
			quick = append(quick, *node)
		}
	}
	if len(quick) > 0 {
		// Quick filters must all match: an `or` root goes one level down under a new `and` root.
		if root.Op == databases.GroupOr && len(root.Children) > 0 {
			if filterLevels(&root) < databases.MaxFilterLevels {
				inner := root
				root = databases.FilterGroup{Op: databases.GroupAnd,
					Children: []databases.FilterNode{{Group: &inner}}}
			} else {
				filters.complete = false
			}
		}
		if root.Op == databases.GroupAnd || len(root.Children) == 0 {
			root.Op = databases.GroupAnd
			root.Children = append(root.Children, quick...)
		}
	}
	if len(root.Children) > databases.MaxGroupChildren {
		root.Children = root.Children[:databases.MaxGroupChildren]
		filters.complete = false
	}
	if !filters.complete {
		countLossy(report, "view_filter")
	}

	// A board's group_by or sub_group_by setting, when it is set.
	grouping := func(field string) any {
		if viewType != databases.ViewBoard {
			return nil
		}
		value, _ := jsonField(view.Configuration, field)
		return value
	}
	groupProperty := func(group any, lanes bool) *id.ID {
		key, ok := jsonField(group, "property_id")
		if !ok {
			key = group
		}
		text, ok := key.(string)
		if !ok {
			return nil
		}
		property := lookupPlanned(planned, text)
		if property == nil {
			return nil
		}
		switch property.propertyType {
		case databases.TypeSelect, databases.TypeStatus, databases.TypeMultiSelect, databases.TypePerson:
		case databases.TypeCheckbox:
			if !lanes {
				return nil
			}
		default:
			return nil
		}
		return &property.id
	}
	var groupBy, subGroupBy *id.ID
	if group := grouping("group_by"); group != nil {
		groupBy = groupProperty(group, false)
	}
	if group := grouping("sub_group_by"); group != nil {
		subGroupBy = groupProperty(group, true)
		if subGroupBy != nil && groupBy != nil && *subGroupBy == *groupBy {
			subGroupBy = nil
		}
	}
	hideEmptyGroups, _ := boolField(grouping("group_by"), "hide_empty_groups")
	var datePropertyID *id.ID
	calendarMode := databases.CalendarMonth
	if viewType == databases.ViewCalendar {
		if key, ok := StrAt(view.Configuration, "date_property_id"); ok {
			if property := lookupPlanned(planned, key); property != nil {
				switch property.propertyType {
				case databases.TypeDate, databases.TypeCreatedTime, databases.TypeLastEditedTime:
					datePropertyID = &property.id
				}
			}
		}
		if mode, ok := StrAt(view.Configuration, "view_range"); ok && mode == "week" {
			calendarMode = databases.CalendarWeek
		}
	}
	config := layoutConfig(view, viewType, planned)
	config.GroupBy = groupBy
	config.SubGroupBy = subGroupBy
	config.HideEmptyGroups = hideEmptyGroups
	config.CardProperties = cardProperties
	config.DatePropertyID = datePropertyID
	config.CalendarMode = calendarMode
	config.Columns = columns
	config.Sorts = sorts
	config.Filter = root
	config.WrapCells, _ = boolField(view.Configuration, "wrap_cells")
	name := ""
	if view.Name != nil {
		name = *view.Name
	}
	return databases.SchemaView{Name: cleanName(name, "Table"), Type: viewType, Config: config}
}

func hasSort(sorts []databases.ViewSort, propertyID id.ID) bool {
	for _, sort := range sorts {
		if sort.PropertyID == propertyID {
			return true
		}
	}
	return false
}

// layoutConfig is the default config with the gallery and timeline fields of an imported view.
func layoutConfig(view *NotionView, viewType databases.ViewType, planned []plannedProperty) databases.ViewConfig {
	config := databases.DefaultViewConfig()
	field := func(name string) (any, bool) { return jsonField(view.Configuration, name) }
	property := func(key any) *plannedProperty {
		text, ok := key.(string)
		if !ok {
			return nil
		}
		return lookupPlanned(planned, text)
	}
	date := func(key any) *id.ID {
		if found := property(key); found != nil && found.propertyType == databases.TypeDate {
			return &found.id
		}
		return nil
	}
	text := func(name string) string {
		value, _ := field(name)
		out, _ := value.(string)
		return out
	}
	switch viewType {
	case databases.ViewGallery:
		cover, present := field("cover")
		switch {
		case !present:
		case cover == nil:
			config.CardPreview = databases.CardPreview{Kind: "none"}
		default:
			switch kind, _ := StrAt(cover, "type"); kind {
			case "page_cover":
				config.CardPreview = databases.CardPreview{Kind: "cover"}
			case "property":
				key, _ := jsonField(cover, "property_id")
				if found := property(key); found != nil && found.propertyType == databases.TypeFiles {
					config.CardPreview = databases.CardPreview{Kind: "files", Files: found.id.String()}
				}
			}
		}
		switch text("cover_size") {
		case "small":
			config.CardSize = "small"
		case "large":
			config.CardSize = "large"
		}
		config.FitImage = text("cover_aspect") == "contain"
	case databases.ViewTimeline:
		start, _ := field("date_property_id")
		end, _ := field("end_date_property_id")
		config.StartPropertyID = date(start)
		config.EndPropertyID = date(end)
		preference, _ := field("preference")
		zoom, _ := StrAt(preference, "zoom_level")
		switch zoom {
		case "hours", "day":
			config.Zoom = "day"
		case "week", "bi_week":
			config.Zoom = "week"
		case "quarter":
			config.Zoom = "quarter"
		case "year", "5_years":
			config.Zoom = "year"
		}
		if isFalse(view.Configuration, "show_table") {
			hidden := false
			config.ShowTable = &hidden
		}
		entries, _ := jsonArray(view.Configuration, "table_properties")
		for _, entry := range entries {
			if isFalse(entry, "visible") {
				continue
			}
			key, _ := jsonField(entry, "property_id")
			if found := property(key); found != nil && found.propertyType != databases.TypeTitle {
				config.TableColumns = append(config.TableColumns, found.id)
			}
		}
	}
	return config
}

// errTooDeep: a Notion filter nests deeper than Orbit's 3 group levels.
var errTooDeep = errors.New("filter nests too deep")

// filterMapping maps Notion filters to Orbit filter groups and notes whether a part was dropped.
type filterMapping struct {
	planned []plannedProperty
	users   map[string]string
	// rules kept so far; past MaxRules the rest go.
	rules    int
	complete bool
}

// node maps a Notion compound filter to a group at level (the root is 1), or a condition to a rule. A condition
// without an Orbit operator goes, a group left empty too, and a group of more than 10 keeps its first 10; a
// group deeper than 3 levels drops the whole filter.
func (m *filterMapping) node(filter any, level int) (*databases.FilterNode, error) {
	var op databases.GroupOp
	var items []any
	found := false
	for _, compound := range []struct {
		key string
		op  databases.GroupOp
	}{{"and", databases.GroupAnd}, {"or", databases.GroupOr}} {
		if list, ok := jsonArray(filter, compound.key); ok {
			op, items, found = compound.op, list, true
			break
		}
	}
	if !found {
		return m.leaf(filter), nil
	}
	if level > databases.MaxFilterLevels {
		return nil, errTooDeep
	}
	children := []databases.FilterNode{}
	for _, item := range items {
		child, err := m.node(item, level+1)
		if err != nil {
			return nil, err
		}
		if child != nil {
			children = append(children, *child)
		}
	}
	if len(children) > databases.MaxGroupChildren {
		children = children[:databases.MaxGroupChildren]
		m.complete = false
	}
	if len(children) == 0 {
		return nil, nil
	}
	return &databases.FilterNode{Group: &databases.FilterGroup{Op: op, Children: children}}, nil
}

func (m *filterMapping) leaf(leaf any) *databases.FilterNode {
	var rule *databases.FilterRule
	if m.rules < databases.MaxRules {
		rule = filterRule(leaf, m.planned, m.users)
	}
	if rule == nil {
		m.complete = false
		return nil
	}
	m.rules++
	return &databases.FilterNode{Rule: rule}
}

// filterLevels is the group levels of a filter, the root included.
func filterLevels(group *databases.FilterGroup) int {
	deepest := 0
	for _, child := range group.Children {
		if child.Group != nil {
			deepest = max(deepest, filterLevels(child.Group))
		}
	}
	return 1 + deepest
}

// firstEntry is the first entry of a JSON object in sorted key order.
func firstEntry(value any) (string, any, bool) {
	object, ok := value.(map[string]any)
	if !ok || len(object) == 0 {
		return "", nil, false
	}
	key := SortedKeys(object)[0]
	return key, object[key], true
}

var relativeDates = map[string]bool{"today": true, "tomorrow": true, "yesterday": true, "one_week_ago": true,
	"one_week_from_now": true, "one_month_ago": true, "one_month_from_now": true}

// filterRule maps a Notion property filter condition to an Orbit rule, when Orbit has the operator.
func filterRule(leaf any, planned []plannedProperty, users map[string]string) *databases.FilterRule {
	propertyKey, ok := StrAt(leaf, "property")
	if !ok {
		return nil
	}
	property := lookupPlanned(planned, propertyKey)
	if property == nil {
		return nil
	}
	object, ok := leaf.(map[string]any)
	if !ok {
		return nil
	}
	var key string
	var condition any
	found := false
	for _, name := range SortedKeys(object) {
		if name != "property" && name != "type" {
			key, condition, found = name, object[name], true
			break
		}
	}
	if !found {
		return nil
	}
	if key == "formula" || key == "rollup" {
		key, condition, ok = firstEntry(condition)
		if !ok || key == "any" || key == "every" || key == "none" {
			return nil
		}
	}
	operator, value, ok := firstEntry(condition)
	if !ok {
		return nil
	}
	rule := func(op databases.FilterOperator, value any) *databases.FilterRule {
		return &databases.FilterRule{PropertyID: property.id, Operator: op, Value: value}
	}
	switch operator {
	case "is_empty":
		return rule(databases.OpIsEmpty, nil)
	case "is_not_empty":
		return rule(databases.OpIsNotEmpty, nil)
	}
	textSource := false
	switch property.notionType {
	case "title", "rich_text", "email", "phone_number", "url", "formula":
		textSource = true
	}
	switch property.propertyType {
	case databases.TypeTitle, databases.TypeText, databases.TypeURL, databases.TypeEmail, databases.TypePhone:
		if !textSource {
			return nil
		}
		ops := map[string]databases.FilterOperator{"equals": databases.OpEquals,
			"does_not_equal": databases.OpNotEquals, "contains": databases.OpContains,
			"does_not_contain": databases.OpNotContains, "starts_with": databases.OpStartsWith,
			"ends_with": databases.OpEndsWith}
		op, ok := ops[operator]
		text, isText := value.(string)
		if !ok || !isText {
			return nil
		}
		return rule(op, text)
	case databases.TypeNumber, databases.TypeUniqueID:
		ops := map[string]databases.FilterOperator{"equals": databases.OpEq, "does_not_equal": databases.OpNe,
			"greater_than": databases.OpGt, "less_than": databases.OpLt,
			"greater_than_or_equal_to": databases.OpGe, "less_than_or_equal_to": databases.OpLe}
		op, ok := ops[operator]
		number, isNumber := asFloat(value)
		if !ok || !isNumber {
			return nil
		}
		return rule(op, doc.Float(number))
	case databases.TypeSelect, databases.TypeStatus:
		var op databases.FilterOperator
		var groups bool
		switch operator {
		case "equals":
			op = databases.OpIs
		case "does_not_equal":
			op = databases.OpIsNot
		case "group_equals":
			op, groups = databases.OpIs, true
		case "group_does_not_equal":
			op, groups = databases.OpIsNot, true
		default:
			return nil
		}
		ids, ok := optionIDs(property, value, groups)
		if !ok {
			return nil
		}
		return rule(op, ids)
	case databases.TypeMultiSelect:
		op, ok := containsOperator(operator)
		if !ok {
			return nil
		}
		ids, ok := optionIDs(property, value, false)
		if !ok {
			return nil
		}
		return rule(op, ids)
	case databases.TypePerson:
		if property.notionType != "people" {
			return nil
		}
		op, ok := containsOperator(operator)
		if !ok {
			return nil
		}
		text, ok := value.(string)
		if !ok {
			return nil
		}
		user := "me"
		if text != "me" {
			if user, ok = users[text]; !ok {
				return nil
			}
		}
		return rule(op, []any{user})
	case databases.TypeCheckbox:
		checked, ok := value.(bool)
		if !ok {
			return nil
		}
		switch operator {
		case "equals":
			return rule(databases.OpIs, checked)
		case "does_not_equal":
			return rule(databases.OpIs, !checked)
		}
		return nil
	case databases.TypeDate:
		ops := map[string]databases.FilterOperator{"equals": databases.OpIs, "before": databases.OpBefore,
			"after": databases.OpAfter, "on_or_before": databases.OpOnOrBefore, "on_or_after": databases.OpOnOrAfter}
		op, ok := ops[operator]
		raw, isText := value.(string)
		if !ok || !isText {
			return nil
		}
		date := raw
		if !relativeDates[raw] {
			if date, ok = datePoint(raw); !ok {
				return nil
			}
		}
		return rule(op, date)
	}
	return nil
}

func containsOperator(operator string) (databases.FilterOperator, bool) {
	switch operator {
	case "contains":
		return databases.OpContains, true
	case "does_not_contain":
		return databases.OpNotContains, true
	}
	return "", false
}

// asFloat is Value::as_f64: any JSON number.
func asFloat(value any) (float64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := strconv.ParseFloat(string(number), 64)
	return parsed, err == nil
}

// asInt is Value::as_i64: an integer literal in the i64 range.
func asInt(value any) (int64, bool) {
	number, ok := value.(json.Number)
	if !ok || strings.ContainsAny(string(number), ".eE") {
		return 0, false
	}
	parsed, err := strconv.ParseInt(string(number), 10, 64)
	return parsed, err == nil
}

// optionIDs maps option names (one or a list) to Orbit option ids; a status group name stands for its options.
// False when a name matches nothing.
func optionIDs(property *plannedProperty, value any, groups bool) (any, bool) {
	var names []string
	switch value := value.(type) {
	case string:
		names = []string{value}
	case []any:
		for _, item := range value {
			if name, ok := item.(string); ok {
				names = append(names, name)
			}
		}
	default:
		return nil, false
	}
	ids := []any{}
	for _, name := range names {
		var options []string
		if !groups {
			trimmed := strings.TrimSpace(name)
			for _, option := range property.options {
				if option.name == trimmed {
					options = append(options, option.notionID)
				}
			}
		}
		if len(options) == 0 {
			for _, group := range property.groups {
				if group.name == name {
					options = append(options, group.ids...)
				}
			}
		}
		if len(options) == 0 {
			return nil, false
		}
		for _, option := range options {
			ids = append(ids, OptionID(property.id, option))
		}
	}
	return ids, true
}

// PlanRow lists the values of one row for the database's properties (as stored): every Notion value whose
// property was imported, converted to the property's Orbit type. Values the property does not accept are left
// out and counted.
func PlanRow(database id.ID, row *NotionPage, properties []databases.Property, members Members,
	titles map[string]string) RowPlan {
	report := NewConvertReport()
	byID := make(map[id.ID]*databases.Property, len(properties))
	for i := range properties {
		byID[properties[i].ID] = &properties[i]
	}
	values := []databases.RawValue{}
	for _, name := range SortedKeys(row.Properties) {
		value := row.Properties[name]
		notionID, ok := StrAt(value, "id")
		if !ok {
			notionID = name
		}
		property, ok := byID[PropertyID(database, notionID)]
		if !ok {
			continue
		}
		cell, ok := cellValue(value, property, members, titles, &report)
		if !ok {
			continue
		}
		if databases.AcceptsValue(property.Kind, cell) {
			values = append(values, databases.RawValue{PropertyID: property.ID, Value: cell})
		} else {
			countLossy(&report, "invalid_values")
		}
	}
	plan := RowPlan{Title: PageTitle(row), Values: values, Report: report}
	if icon, ok := PageIcon(row); ok {
		plan.Icon = &icon
	}
	return plan
}

// cellValue converts a Notion property value to an Orbit value of property's type; false when empty or of
// another type (a formula whose result type changed between rows).
func cellValue(value any, property *databases.Property, members Members, titles map[string]string,
	report *ConvertReport) (any, bool) {
	kind, ok := StrAt(value, "type")
	if !ok {
		return nil, false
	}
	data, ok := jsonField(value, kind)
	if !ok {
		return nil, false
	}
	// A formula or rollup result: `{type, <type>: …}`.
	var computedType string
	var computed any
	if kind == "formula" || kind == "rollup" {
		if resultType, ok := StrAt(data, "type"); ok {
			if result, ok := jsonField(data, resultType); ok {
				computedType, computed = resultType, result
			}
		}
	}
	floatValue := func(raw any) (any, bool) {
		number, ok := asFloat(raw)
		if !ok {
			return nil, false
		}
		return doc.Float(number), true
	}
	boolValue := func(raw any) (any, bool) {
		checked, ok := raw.(bool)
		return checked, ok
	}
	switch property.Kind.PropertyType() {
	case databases.TypeText:
		text, ok := notionText(value, titles, 0)
		if !ok {
			return nil, false
		}
		if utf8.RuneCountInString(text) > databases.MaxTextChars {
			countLossy(report, "values_truncated")
			return takeRunes(text, databases.MaxTextChars), true
		}
		return text, true
	case databases.TypeNumber:
		switch {
		case kind == "number":
			return floatValue(data)
		case computedType == "number":
			return floatValue(computed)
		}
		return nil, false
	case databases.TypeSelect, databases.TypeStatus:
		optionID, ok := StrAt(data, "id")
		if !ok {
			return nil, false
		}
		return OptionID(property.ID, optionID), true
	case databases.TypeMultiSelect:
		list, ok := data.([]any)
		if !ok {
			return nil, false
		}
		var ids []string
		for _, option := range list {
			if optionID, ok := StrAt(option, "id"); ok {
				ids = append(ids, OptionID(property.ID, optionID))
			}
		}
		return limitIDs(ids, report), true
	case databases.TypeDate:
		switch {
		case kind == "date":
			return dateValue(data)
		case kind == "created_time" || kind == "last_edited_time":
			text, ok := data.(string)
			if !ok {
				return nil, false
			}
			start, ok := datePoint(text)
			if !ok {
				return nil, false
			}
			return map[string]any{"start": start, "end": nil}, true
		case computedType == "date":
			return dateValue(computed)
		}
		return nil, false
	case databases.TypePerson:
		var users []any
		switch kind {
		case "people":
			list, ok := data.([]any)
			if !ok {
				return nil, false
			}
			users = list
		case "created_by", "last_edited_by":
			users = []any{data}
		default:
			return nil, false
		}
		var ids []string
		for _, user := range users {
			member, ok := memberID(user, members)
			switch {
			case !ok:
				countLossy(report, "unmatched_people")
			case !containsString(ids, member):
				ids = append(ids, member)
			}
		}
		return limitIDs(ids, report), true
	case databases.TypeCheckbox:
		switch {
		case kind == "checkbox":
			return boolValue(data)
		case computedType == "boolean":
			return boolValue(computed)
		}
		return nil, false
	case databases.TypeURL, databases.TypeEmail, databases.TypePhone:
		text, ok := data.(string)
		if !ok {
			return nil, false
		}
		return strings.TrimSpace(text), true
	case databases.TypeUniqueID:
		raw, ok := jsonField(data, "number")
		if !ok {
			return nil, false
		}
		number, ok := asInt(raw)
		if !ok {
			return nil, false
		}
		return doc.Int(number), true
	}
	return nil, false
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// limitIDs keeps at most MaxCellItems ids, as a JSON array.
func limitIDs(ids []string, report *ConvertReport) []any {
	if len(ids) > databases.MaxCellItems {
		ids = ids[:databases.MaxCellItems]
		countLossy(report, "values_truncated")
	}
	out := make([]any, len(ids))
	for i, item := range ids {
		out[i] = item
	}
	return out
}

// dateValue converts a Notion date (`{start, end, time_zone}`) to an Orbit date value.
func dateValue(data any) (any, bool) {
	raw, ok := StrAt(data, "start")
	if !ok {
		return nil, false
	}
	start, ok := datePoint(raw)
	if !ok {
		return nil, false
	}
	var end any
	if raw, ok := StrAt(data, "end"); ok {
		if point, ok := datePoint(raw); ok {
			end = point
		}
	}
	return map[string]any{"start": start, "end": end}, true
}

// datePoint keeps `2026-11-09`; a time with an offset (`2026-11-09T14:00:00.000+01:00`) becomes UTC
// (`2026-11-09T13:00:00Z`). A time without an offset counts as UTC.
func datePoint(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	day, clockText, found := strings.Cut(raw, "T")
	if !found {
		return raw, len(raw) == 10
	}
	clock, offsetMinutes := clockText, int64(0)
	if strings.HasSuffix(clockText, "Z") {
		clock = strings.TrimSuffix(clockText, "Z")
	} else if at := strings.LastIndexAny(clockText, "+-"); at >= 0 {
		offset := clockText[at:]
		clock = clockText[:at]
		sign := int64(1)
		if strings.HasPrefix(offset, "-") {
			sign = -1
		}
		hoursText, minutesText, ok := strings.Cut(offset[1:], ":")
		if !ok {
			minutesText = "0"
		}
		hours, err := strconv.ParseInt(hoursText, 10, 64)
		if err != nil {
			return "", false
		}
		minutes, err := strconv.ParseInt(minutesText, 10, 64)
		if err != nil {
			return "", false
		}
		offsetMinutes = sign * (hours*60 + minutes)
	}
	clock, _, _ = strings.Cut(clock, ".")
	parts := strings.Split(clock, ":")
	numbers := func(parts []string, n int, defaults bool) ([]int64, bool) {
		out := make([]int64, n)
		for i := 0; i < n; i++ {
			if i >= len(parts) {
				if !defaults || i < n-1 {
					return nil, false
				}
				continue
			}
			value, err := strconv.ParseInt(parts[i], 10, 64)
			if err != nil {
				return nil, false
			}
			out[i] = value
		}
		return out, true
	}
	// Hour and minute are required; a missing second is 0.
	time, ok := numbers(parts, 3, true)
	if !ok {
		return "", false
	}
	civil, ok := numbers(strings.Split(day, "-"), 3, false)
	if !ok {
		return "", false
	}
	seconds := daysFromCivil(civil[0], civil[1], civil[2])*86_400 + time[0]*3_600 + time[1]*60 + time[2] -
		offsetMinutes*60
	days, rest := floorDiv(seconds, 86_400), floorMod(seconds, 86_400)
	year, month, date := civilFromDays(days)
	return fmt.Sprintf("%04d-%02d-%02dT%02d:%02d:%02dZ", year, month, date, rest/3_600, rest%3_600/60,
		rest%60), true
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b < 0 {
		q--
	}
	return q
}

func floorMod(a, b int64) int64 {
	r := a % b
	if r < 0 {
		r += b
	}
	return r
}

// daysFromCivil is the days since 1970-01-01 (H. Hinnant's algorithm).
func daysFromCivil(year, month, day int64) int64 {
	if month <= 2 {
		year--
	}
	era := floorDiv(year, 400)
	yearOfEra := year - era*400
	shifted := month + 9
	if month > 2 {
		shifted = month - 3
	}
	dayOfYear := (153*shifted+2)/5 + day - 1
	dayOfEra := yearOfEra*365 + yearOfEra/4 - yearOfEra/100 + dayOfYear
	return era*146_097 + dayOfEra - 719_468
}

func civilFromDays(days int64) (int64, int64, int64) {
	days += 719_468
	era := floorDiv(days, 146_097)
	dayOfEra := days - era*146_097
	yearOfEra := (dayOfEra - dayOfEra/1_460 + dayOfEra/36_524 - dayOfEra/146_096) / 365
	dayOfYear := dayOfEra - (365*yearOfEra + yearOfEra/4 - yearOfEra/100)
	monthIndex := (5*dayOfYear + 2) / 153
	day := dayOfYear - (153*monthIndex+2)/5 + 1
	month := monthIndex - 9
	if monthIndex < 10 {
		month = monthIndex + 3
	}
	year := yearOfEra + era*400
	if month <= 2 {
		year++
	}
	return year, month, day
}

// notionText is a Notion property value as display text: names for options and people, `PREFIX-N` for ids,
// related page titles, formula and rollup results. False when empty.
func notionText(value any, titles map[string]string, depth int) (string, bool) {
	if depth > maxDepth {
		return "", false
	}
	kind, ok := StrAt(value, "type")
	if !ok {
		return "", false
	}
	data, ok := jsonField(value, kind)
	if !ok {
		return "", false
	}
	userName := func(user any) string {
		name, _ := StrAt(user, "name")
		return name
	}
	yesNo := func() (string, bool) {
		flag, ok := data.(bool)
		if !ok {
			return "", false
		}
		if flag {
			return "Yes", true
		}
		return "No", true
	}
	list, isList := data.([]any)
	var text string
	switch kind {
	case "title", "rich_text":
		if !isList {
			return "", false
		}
		text = PlainText(list)
	case "number":
		if text, ok = numberText(data); !ok {
			return "", false
		}
	case "select", "status":
		if text, ok = StrAt(data, "name"); !ok {
			return "", false
		}
	case "multi_select":
		if !isList {
			return "", false
		}
		var names []string
		for _, option := range list {
			if name, ok := StrAt(option, "name"); ok {
				names = append(names, name)
			}
		}
		text = joinNonBlank(names)
	case "date":
		if text, ok = dateText(data); !ok {
			return "", false
		}
	case "people":
		if !isList {
			return "", false
		}
		names := make([]string, len(list))
		for i, user := range list {
			names[i] = userName(user)
		}
		text = joinNonBlank(names)
	case "created_by", "last_edited_by":
		text = userName(data)
	case "checkbox", "boolean":
		if text, ok = yesNo(); !ok {
			return "", false
		}
	case "url", "email", "phone_number", "created_time", "last_edited_time", "string":
		if text, ok = data.(string); !ok {
			return "", false
		}
	case "files":
		if !isList {
			return "", false
		}
		var names []string
		for _, file := range list {
			if name, ok := StrAt(file, "name"); ok {
				names = append(names, name)
			} else if url, ok := StrAt(file, "external", "url"); ok {
				names = append(names, url)
			}
		}
		text = joinNonBlank(names)
	case "unique_id":
		raw, ok := jsonField(data, "number")
		if !ok {
			return "", false
		}
		number, ok := numberText(raw)
		if !ok {
			return "", false
		}
		text = number
		if prefix, ok := StrAt(data, "prefix"); ok && prefix != "" {
			text = prefix + "-" + number
		}
	case "relation":
		if !isList {
			return "", false
		}
		var names []string
		for _, related := range list {
			raw, ok := StrAt(related, "id")
			if !ok {
				continue
			}
			notionID, ok := NormalizeID(raw)
			if !ok {
				continue
			}
			title, ok := titles[notionID]
			if !ok {
				title = "Untitled"
			}
			names = append(names, title)
		}
		text = joinNonBlank(names)
	case "formula", "rollup":
		result, ok := StrAt(data, "type")
		if !ok {
			return "", false
		}
		if result == "array" {
			raw, _ := jsonField(data, "array")
			items, ok := raw.([]any)
			if !ok {
				return "", false
			}
			var parts []string
			for _, item := range items {
				if part, ok := notionText(item, titles, depth+1); ok {
					parts = append(parts, part)
				}
			}
			text = joinNonBlank(parts)
		} else if text, ok = notionText(data, titles, depth+1); !ok {
			return "", false
		}
	default:
		return "", false
	}
	if strings.TrimSpace(text) == "" {
		return "", false
	}
	return text, true
}

// numberText: an i64 as it is; a float without a fraction below 1e15 as an integer; any other number in
// their shortest digits, never an exponent.
func numberText(number any) (string, bool) {
	if value, ok := asInt(number); ok {
		return strconv.FormatInt(value, 10), true
	}
	value, ok := asFloat(number)
	if !ok {
		return "", false
	}
	if value == math.Trunc(value) && math.Abs(value) < 1e15 {
		return strconv.FormatInt(int64(value), 10), true
	}
	return strconv.FormatFloat(value, 'f', -1, 64), true
}

func dateText(date any) (string, bool) {
	start, ok := StrAt(date, "start")
	if !ok {
		return "", false
	}
	if end, ok := StrAt(date, "end"); ok {
		return start + " → " + end, true
	}
	return start, true
}

// PaginatedProperties lists the row's values that the page object may cut: relations with `has_more` and people
// lists of 25 or more (the page object holds at most 25). Read them in full from the property-item endpoint and
// SetPaginated.
func PaginatedProperties(row *NotionPage) []PaginatedProperty {
	var out []PaginatedProperty
	for _, name := range SortedKeys(row.Properties) {
		value := row.Properties[name]
		kind, ok := StrAt(value, "type")
		if !ok {
			continue
		}
		more := false
		switch kind {
		case "relation":
			more = jsonTrue(value, "has_more")
		case "people":
			people, ok := jsonArray(value, "people")
			if !ok {
				continue
			}
			more = len(people) >= 25
		}
		propertyID, ok := StrAt(value, "id")
		if !ok || !more {
			continue
		}
		out = append(out, PaginatedProperty{Name: name, ID: propertyID, Kind: kind})
	}
	return out
}

// SetPaginated replaces a paginated property's value with the full list from the property-item endpoint.
func SetPaginated(row *NotionPage, name, kind string, items []any) {
	list := []any{}
	for _, item := range items {
		if value, ok := jsonField(item, kind); ok {
			list = append(list, value)
		}
	}
	if value, ok := row.Properties[name].(map[string]any); ok {
		value[kind] = list
		value["has_more"] = false
	}
}
