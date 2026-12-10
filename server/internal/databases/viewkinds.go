package databases

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// The view kinds: board, calendar, gallery, timeline and the view config part of forms.

// groupable: a property whose groups can be a board's columns.
func groupable(kind PropertyKind) bool {
	switch kind.Type {
	case TypeSelect, TypeStatus, TypeMultiSelect, TypePerson:
		return true
	}
	return false
}

// laneable: a property whose groups can be a board's lanes: a column property or a checkbox.
func laneable(kind PropertyKind) bool { return groupable(kind) || kind.Type == TypeCheckbox }

// groupFits: group is a group of a property of kind: an option id or a user id, null for "no value", and
// "true" or "false" for a checkbox (which has no empty group).
func groupFits(kind PropertyKind, group *string) bool {
	if kind.Type == TypeCheckbox {
		return group != nil && (*group == "true" || *group == "false")
	}
	if group == nil {
		return true
	}
	if kind.Type == TypePerson {
		_, err := id.Parse(*group)
		return err == nil
	}
	return kind.HasOption(*group)
}

func groupKey(group *string) string {
	if group == nil {
		return "\x00null"
	}
	return "v" + *group
}

// retainGroups drops groups that are not groups of kind, and repeats.
func retainGroups(groups []*string, kind *PropertyKind) []*string {
	if groups == nil {
		return nil
	}
	seen := map[string]bool{}
	out := groups[:0:0]
	for _, group := range groups {
		if kind != nil && groupFits(*kind, group) && !seen[groupKey(group)] {
			seen[groupKey(group)] = true
			out = append(out, group)
		}
	}
	return out
}

func defaultGroupBy(properties []Property) *id.ID {
	for _, t := range []PropertyType{TypeStatus, TypeSelect} {
		for _, property := range properties {
			if property.Kind.Type == t {
				value := property.ID
				return &value
			}
		}
	}
	return nil
}

func sameID(a, b *id.ID) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

// boardRepair is the board part of repair.
func boardRepair(config *ViewConfig, viewType ViewType, properties []Property) {
	kind := func(value *id.ID) *PropertyKind {
		if value == nil {
			return nil
		}
		return kindOf(properties, *value)
	}
	groupBy := config.GroupBy
	if k := kind(groupBy); k == nil || !groupable(*k) {
		groupBy = nil
	}
	if viewType == ViewBoard && groupBy == nil {
		groupBy = defaultGroupBy(properties)
	}
	if !sameID(groupBy, config.GroupBy) {
		config.GroupOrder = nil
		config.HiddenGroups = nil
		config.GroupBy = groupBy
	}
	subGroupBy := config.SubGroupBy
	if subGroupBy != nil {
		if k := kind(subGroupBy); sameID(subGroupBy, groupBy) || k == nil || !laneable(*k) {
			subGroupBy = nil
		}
	}
	if !sameID(subGroupBy, config.SubGroupBy) {
		config.SubGroupOrder = nil
		config.HiddenSubGroups = nil
		config.SubGroupBy = subGroupBy
	}
	groupKind := kind(groupBy)
	config.GroupOrder = retainGroups(config.GroupOrder, groupKind)
	config.HiddenGroups = retainGroups(config.HiddenGroups, groupKind)
	laneKind := kind(subGroupBy)
	config.SubGroupOrder = retainGroups(config.SubGroupOrder, laneKind)
	config.HiddenSubGroups = retainGroups(config.HiddenSubGroups, laneKind)
}

// boardCheck checks the board fields a client sends.
func boardCheck(config ViewConfig, properties []Property) error {
	for _, field := range []struct {
		name   string
		groups []*string
	}{{"group_order", config.GroupOrder}, {"hidden_groups", config.HiddenGroups},
		{"sub_group_order", config.SubGroupOrder}, {"hidden_sub_groups", config.HiddenSubGroups}} {
		if len(field.groups) > MaxOptions+1 {
			return fieldError("config." + field.name)
		}
	}
	kind := func(value *id.ID) *PropertyKind {
		if value == nil {
			return nil
		}
		return kindOf(properties, *value)
	}
	if k := kind(config.GroupBy); k != nil && !groupable(*k) {
		return fieldError("config.group_by")
	}
	if config.SubGroupBy != nil {
		if k := kind(config.SubGroupBy); sameID(config.SubGroupBy, config.GroupBy) || k != nil && !laneable(*k) {
			return fieldError("config.sub_group_by")
		}
	}
	return nil
}

// dropFormerMembers drops the groups of person properties that name a user who is no longer a member of the
// database's workspace. It reads the members only when a config groups by a person.
func dropFormerMembers(ctx context.Context, tx *sql.Tx, databaseID id.ID, properties []Property,
	configs []*ViewConfig) error {
	people := map[id.ID]bool{}
	for _, property := range properties {
		if property.Kind.Type == TypePerson {
			people[property.ID] = true
		}
	}
	byPerson := func(value *id.ID) bool { return value != nil && people[*value] }
	wanted := false
	for _, config := range configs {
		wanted = wanted || byPerson(config.GroupBy) || byPerson(config.SubGroupBy)
	}
	if !wanted {
		return nil
	}
	list, err := strings1(ctx, tx, "SELECT memberships.user_id AS user_id FROM memberships "+
		"JOIN pages ON pages.workspace_id = memberships.workspace_id "+
		"WHERE pages.id = $1 AND memberships.role <> 'guest'", databaseID)
	if err != nil {
		return err
	}
	members := map[string]bool{}
	for _, member := range list {
		members[member] = true
	}
	keep := func(groups []*string) []*string {
		if groups == nil {
			return nil
		}
		out := groups[:0:0]
		for _, group := range groups {
			if group == nil || members[*group] {
				out = append(out, group)
			}
		}
		return out
	}
	for _, config := range configs {
		if byPerson(config.GroupBy) {
			config.GroupOrder = keep(config.GroupOrder)
			config.HiddenGroups = keep(config.HiddenGroups)
		}
		if byPerson(config.SubGroupBy) {
			config.SubGroupOrder = keep(config.SubGroupOrder)
			config.HiddenSubGroups = keep(config.HiddenSubGroups)
		}
	}
	return nil
}

// datable: a property whose value can place a row on a calendar.
func datable(kind PropertyKind) bool {
	return kind.Type == TypeDate || kind.Type == TypeCreatedTime || kind.Type == TypeLastEditedTime
}

func firstDate(properties []Property) *id.ID {
	for _, property := range properties {
		if property.Kind.Type == TypeDate {
			value := property.ID
			return &value
		}
	}
	return nil
}

func calendarRepair(config *ViewConfig, viewType ViewType, properties []Property) {
	kept := config.DatePropertyID
	if kept != nil {
		if k := kindOf(properties, *kept); k == nil || !datable(*k) {
			kept = nil
		}
	}
	if viewType == ViewCalendar && kept == nil {
		kept = firstDate(properties)
	}
	config.DatePropertyID = kept
}

func calendarCheck(config ViewConfig, properties []Property) error {
	if config.DatePropertyID != nil {
		if k := kindOf(properties, *config.DatePropertyID); k != nil && !datable(*k) {
			return fieldError("config.date_property_id")
		}
	}
	return nil
}

func isDateProperty(properties []Property, propertyID id.ID) bool {
	k := kindOf(properties, propertyID)
	return k != nil && k.Type == TypeDate
}

func timelineRepair(config *ViewConfig, viewType ViewType, properties []Property) {
	start := config.StartPropertyID
	if start != nil && !isDateProperty(properties, *start) {
		start = nil
	}
	if viewType == ViewTimeline && start == nil {
		start = firstDate(properties)
	}
	config.StartPropertyID = start
	if end := config.EndPropertyID; end != nil && (!isDateProperty(properties, *end) || sameID(end, start)) {
		config.EndPropertyID = nil
	}
	if config.TableColumns != nil {
		seen := map[id.ID]bool{}
		out := config.TableColumns[:0:0]
		for _, column := range config.TableColumns {
			if k := kindOf(properties, column); k != nil && k.Type != TypeTitle && !seen[column] {
				seen[column] = true
				out = append(out, column)
			}
		}
		config.TableColumns = out
	}
}

func timelineCheck(config ViewConfig, properties []Property) error {
	unfit := func(value *id.ID) bool {
		if value == nil {
			return false
		}
		k := kindOf(properties, *value)
		return k != nil && k.Type != TypeDate
	}
	if unfit(config.StartPropertyID) {
		return fieldError("config.start_property_id")
	}
	if unfit(config.EndPropertyID) {
		return fieldError("config.end_property_id")
	}
	if len(config.TableColumns) > MaxProperties {
		return fieldError("config.table_columns")
	}
	return nil
}

// RowPreview is what a gallery card shows of the row page (DatabaseRowPreview).
type RowPreview struct {
	CoverURL      *string `json:"cover_url,omitempty"`
	CoverPosition *string `json:"cover_position,omitempty"`
	// The first image of the body.
	ImageURL *string `json:"image_url,omitempty"`
	// The first 300 characters of the body text.
	Text *string `json:"text,omitempty"`
}

const previewChars = 300

func holdsFiles(property Property) bool { return property.Kind.Type == TypeFiles }

// galleryRepair: a files preview whose property is gone or holds no files shows the body instead.
func galleryRepair(config *ViewConfig, properties []Property) {
	if config.CardPreview.Kind != "files" {
		return
	}
	for _, property := range properties {
		if property.ID.String() == config.CardPreview.Files && holdsFiles(property) {
			return
		}
	}
	config.CardPreview = CardPreview{Kind: "content"}
}

func galleryCheck(config ViewConfig, properties []Property) error {
	if config.CardPreview.Kind != "files" {
		return nil
	}
	for _, property := range properties {
		if property.ID.String() == config.CardPreview.Files {
			if !holdsFiles(property) {
				return fieldError("config.card_preview")
			}
			break
		}
	}
	return nil
}

// galleryFill sets Preview on every row when one of views is a gallery that shows a cover or the body.
func galleryFill(ctx context.Context, q db.Querier, views []DatabaseView, rows []DatabaseRow) error {
	wanted := false
	for _, view := range views {
		if view.Type == ViewGallery && (view.Config.CardPreview.Kind == "cover" || view.Config.CardPreview.isContent()) {
			wanted = true
		}
	}
	if !wanted || len(rows) == 0 {
		return nil
	}
	previews := map[string]*RowPreview{}
	query := db.NewSqlBuilder("SELECT id, cover_url, cover_position, content_json, substr(content_text, 1, 300) " +
		"AS excerpt FROM pages WHERE id IN (")
	ids := query.Separated(", ")
	for _, row := range rows {
		ids.PushBind(row.ID)
	}
	query.Push(")")
	err := each(ctx, q, query.SQL(), query.Args(),
		func(r *sql.Rows) error {
			var pageID string
			var cover, position, content, excerpt sql.NullString
			if err := r.Scan(&pageID, &cover, &position, &content, &excerpt); err != nil {
				return err
			}
			preview := &RowPreview{}
			if cover.Valid {
				preview.CoverURL = &cover.String
			}
			if position.Valid {
				preview.CoverPosition = &position.String
			}
			if content.Valid {
				if blocks, err := decodeStored(content.String); err == nil {
					if url, ok := firstImage(blocks); ok {
						preview.ImageURL = &url
					}
				}
			}
			if excerpt.Valid {
				if text := strings.TrimSpace(excerpt.String); text != "" {
					preview.Text = &text
				}
			}
			previews[pageID] = preview
			return nil
		})
	if err != nil {
		return err
	}
	for i := range rows {
		rows[i].Preview = previews[rows[i].ID.String()]
	}
	return nil
}

// firstImage is the URL of the first image block, depth first, in a BlockNote document.
func firstImage(blocks any) (string, bool) {
	list, ok := blocks.([]any)
	if !ok {
		return "", false
	}
	for _, item := range list {
		block, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if block["type"] == "image" {
			if props, ok := block["props"].(map[string]any); ok {
				if url, ok := props["url"].(string); ok && url != "" {
					return url, true
				}
			}
		}
		if children, ok := block["children"]; ok {
			if url, ok := firstImage(children); ok {
				return url, true
			}
		}
	}
	return "", false
}

const maxFormTextChars = 2_000

// answerable: a property a form can ask for: the title, or one whose values members type.
func answerable(kind PropertyKind) bool {
	t := kind.Type
	return t == TypeTitle || !(t.Computed() || t == TypeUniqueID || t == TypeFiles || IsComputed(kind))
}

func tooLong(text *string, max int) bool { return text != nil && utf8.RuneCountInString(*text) > max }

// formCheck is the form part of Validate: limits, with the field path.
func formCheck(config ViewConfig) error {
	form := config.Form
	if form == nil {
		return nil
	}
	if len(form.Questions) > MaxProperties {
		return fieldError("config.form.questions")
	}
	for index, question := range form.Questions {
		if tooLong(question.Label, MaxNameChars) {
			return fieldError("config.form.questions[" + strconv.Itoa(index) + "].label")
		}
		if tooLong(question.Description, maxFormTextChars) {
			return fieldError("config.form.questions[" + strconv.Itoa(index) + "].description")
		}
	}
	for _, field := range []struct {
		name string
		text *string
		max  int
	}{{"title", form.Title, MaxNameChars}, {"description", form.Description, maxFormTextChars},
		{"submit_label", form.SubmitLabel, MaxNameChars}, {"confirmation", form.Confirmation, maxFormTextChars}} {
		if tooLong(field.text, field.max) {
			return fieldError("config.form." + field.name)
		}
	}
	return nil
}

// formRepair: only form views keep a form, and a form keeps one question for each answerable property it names.
func formRepair(config *ViewConfig, viewType ViewType, properties []Property) {
	if viewType != ViewForm {
		config.Form = nil
		return
	}
	if config.Form == nil {
		form := FormConfig{Questions: []FormQuestion{}, Access: FormMembers}
		for _, property := range properties {
			if property.Kind.Type == TypeTitle {
				form.Questions = append(form.Questions, FormQuestion{PropertyID: property.ID, Required: true})
			}
		}
		config.Form = &form
	}
	form := *config.Form
	seen := map[id.ID]bool{}
	questions := []FormQuestion{}
	for _, question := range form.Questions {
		if kind := kindOf(properties, question.PropertyID); kind != nil && answerable(*kind) && !seen[question.PropertyID] {
			seen[question.PropertyID] = true
			questions = append(questions, question)
		}
	}
	form.Questions = questions
	config.Form = &form
}

func formRemap(config *ViewConfig, properties map[id.ID]id.ID) {
	if config.Form == nil {
		return
	}
	form := *config.Form
	questions := append([]FormQuestion{}, form.Questions...)
	for i := range questions {
		if copy, ok := properties[questions[i].PropertyID]; ok {
			questions[i].PropertyID = copy
		}
	}
	form.Questions = questions
	config.Form = &form
}
