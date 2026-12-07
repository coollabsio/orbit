package databases

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// The types of the view configs (view, calendar, gallery, timeline and form), with their stored JSON
// shapes. The decoders reject unknown fields at every level. The logic (check, repair,
// remap) is in viewconfig.go and the per-type files.

type ViewType string

const (
	ViewTable    ViewType = "table"
	ViewBoard    ViewType = "board"
	ViewList     ViewType = "list"
	ViewCalendar ViewType = "calendar"
	ViewGallery  ViewType = "gallery"
	ViewTimeline ViewType = "timeline"
	ViewForm     ViewType = "form"
)

var viewTypes = []ViewType{ViewTable, ViewBoard, ViewList, ViewCalendar, ViewGallery, ViewTimeline, ViewForm}

func (t *ViewType) UnmarshalJSON(data []byte) error { return decodeEnum(data, t, viewTypes) }

// ParseViewType parses a view type name.
func ParseViewType(value string) (ViewType, bool) {
	for _, t := range viewTypes {
		if string(t) == value {
			return t, true
		}
	}
	return "", false
}

type SortDirection string

const (
	SortAsc  SortDirection = "asc"
	SortDesc SortDirection = "desc"
)

func (d *SortDirection) UnmarshalJSON(data []byte) error {
	return decodeEnum(data, d, []SortDirection{SortAsc, SortDesc})
}

type FilterOperator string

const (
	OpEquals      FilterOperator = "equals"
	OpNotEquals   FilterOperator = "not_equals"
	OpContains    FilterOperator = "contains"
	OpNotContains FilterOperator = "not_contains"
	OpStartsWith  FilterOperator = "starts_with"
	OpEndsWith    FilterOperator = "ends_with"
	OpIsEmpty     FilterOperator = "is_empty"
	OpIsNotEmpty  FilterOperator = "is_not_empty"
	OpEq          FilterOperator = "="
	OpNe          FilterOperator = "!="
	OpGt          FilterOperator = ">"
	OpLt          FilterOperator = "<"
	OpGe          FilterOperator = ">="
	OpLe          FilterOperator = "<="
	OpIs          FilterOperator = "is"
	OpIsNot       FilterOperator = "is_not"
	OpBefore      FilterOperator = "before"
	OpAfter       FilterOperator = "after"
	OpOnOrBefore  FilterOperator = "on_or_before"
	OpOnOrAfter   FilterOperator = "on_or_after"
)

var filterOperators = []FilterOperator{OpEquals, OpNotEquals, OpContains, OpNotContains, OpStartsWith, OpEndsWith,
	OpIsEmpty, OpIsNotEmpty, OpEq, OpNe, OpGt, OpLt, OpGe, OpLe, OpIs, OpIsNot, OpBefore, OpAfter, OpOnOrBefore,
	OpOnOrAfter}

func (o *FilterOperator) UnmarshalJSON(data []byte) error {
	return decodeEnum(data, o, filterOperators)
}

// Calculation is a footer calculation of a table column (spec P2 4.3).
type Calculation string

var calculations = []Calculation{"count_all", "count_values", "count_unique", "count_empty", "count_not_empty",
	"percent_empty", "percent_not_empty", "sum", "average", "median", "min", "max", "range", "earliest_date",
	"latest_date", "date_range", "checked", "unchecked", "percent_checked", "percent_unchecked"}

func (c *Calculation) UnmarshalJSON(data []byte) error { return decodeEnum(data, c, calculations) }

// GroupOp is the operator of a filter group.
type GroupOp string

const (
	GroupAnd GroupOp = "and"
	GroupOr  GroupOp = "or"
)

func (o *GroupOp) UnmarshalJSON(data []byte) error {
	return decodeEnum(data, o, []GroupOp{GroupAnd, GroupOr})
}

type ViewColumn struct {
	PropertyID id.ID `json:"property_id"`
	// 32 to 1,000 px.
	Width  uint16 `json:"width" default:""`
	Hidden bool   `json:"hidden" default:""`
}

func (c *ViewColumn) UnmarshalJSON(data []byte) error {
	type plain ViewColumn
	value := plain{Width: defaultWidth}
	if err := httpx.DecodeStrict(data, &value); err != nil {
		return err
	}
	*c = ViewColumn(value)
	return nil
}

// NewViewColumn is a view column: width kept in 32–1,000 px; without one, the default (wider for the title).
func NewViewColumn(propertyID id.ID, title bool, width *uint64, hidden bool) ViewColumn {
	column := ViewColumn{PropertyID: propertyID, Width: defaultWidth, Hidden: hidden}
	switch {
	case width != nil:
		w := *width
		if w < minWidth {
			w = minWidth
		}
		if w > maxWidth {
			w = maxWidth
		}
		column.Width = uint16(w)
	case title:
		column.Width = titleWidth
	}
	return column
}

type ViewSort struct {
	PropertyID id.ID         `json:"property_id"`
	Direction  SortDirection `json:"direction"`
}

func (s *ViewSort) UnmarshalJSON(data []byte) error {
	type plain ViewSort
	var value plain
	if err := httpx.DecodeStrict(data, &value); err != nil {
		return err
	}
	*s = ViewSort(value)
	return nil
}

type FilterRule struct {
	PropertyID id.ID          `json:"property_id"`
	Operator   FilterOperator `json:"operator"`
	// Depends on the property type and operator (spec 4.3); null matches every row. A decoded JSON value
	// (json.Number for numbers).
	Value any `json:"value"`
}

func (r *FilterRule) UnmarshalJSON(data []byte) error {
	var value struct {
		PropertyID id.ID          `json:"property_id"`
		Operator   FilterOperator `json:"operator"`
		// A pointer: null and an absent value are both accepted.
		Value *json.RawMessage `json:"value"`
	}
	if err := httpx.DecodeStrict(data, &value); err != nil {
		return err
	}
	r.PropertyID, r.Operator, r.Value = value.PropertyID, value.Operator, nil
	if value.Value != nil {
		return jsonx.Decode(*value.Value, &r.Value)
	}
	return nil
}

// FilterGroup is an AND/OR group of rules and groups (spec P2 5.2). The root group is level 1; groups nest 3
// levels, hold at most 10 children, and a filter has at most 20 rules. An empty group matches every row.
type FilterGroup struct {
	Op       GroupOp      `json:"op"`
	Children []FilterNode `json:"children"`
}

func (g FilterGroup) MarshalJSON() ([]byte, error) {
	type plain FilterGroup
	value := plain(g)
	value.Children = nonNil(value.Children)
	if value.Op == "" {
		value.Op = GroupAnd
	}
	return jsonx.Marshal(value)
}

func (g *FilterGroup) UnmarshalJSON(data []byte) error {
	type plain FilterGroup
	var value plain
	if err := httpx.DecodeStrict(data, &value); err != nil {
		return err
	}
	*g = FilterGroup(value)
	return nil
}

// FilterNode is a nested group (it has op and children) or a rule (a group is tried first).
type FilterNode struct {
	Group *FilterGroup
	Rule  *FilterRule
}

func (n FilterNode) MarshalJSON() ([]byte, error) {
	if n.Group != nil {
		return jsonx.Marshal(*n.Group)
	}
	return jsonx.Marshal(n.Rule)
}

func (n *FilterNode) UnmarshalJSON(data []byte) error {
	var group FilterGroup
	if err := json.Unmarshal(data, &group); err == nil {
		*n = FilterNode{Group: &group}
		return nil
	}
	var rule FilterRule
	if err := json.Unmarshal(data, &rule); err == nil {
		*n = FilterNode{Rule: &rule}
		return nil
	}
	return errors.New("data did not match any variant of untagged enum FilterNode")
}

// AllRules is the root group of rules, all of which must match.
func AllRules(rules []FilterRule) FilterGroup {
	group := FilterGroup{Op: GroupAnd, Children: []FilterNode{}}
	for i := range rules {
		rule := rules[i]
		group.Children = append(group.Children, FilterNode{Rule: &rule})
	}
	return group
}

type CalendarMode string

const (
	CalendarMonth CalendarMode = "month"
	CalendarWeek  CalendarMode = "week"
)

func (m *CalendarMode) UnmarshalJSON(data []byte) error {
	return decodeEnum(data, m, []CalendarMode{CalendarMonth, CalendarWeek})
}

type TimelineZoom string

const TimelineMonth TimelineZoom = "month"

func (z *TimelineZoom) UnmarshalJSON(data []byte) error {
	return decodeEnum(data, z, []TimelineZoom{"day", "week", "month", "quarter", "year"})
}

type CardSize string

const CardMedium CardSize = "medium"

func (s *CardSize) UnmarshalJSON(data []byte) error {
	return decodeEnum(data, s, []CardSize{"small", "medium", "large"})
}

// CardPreview is what a gallery card shows above its title: "none", "cover", "content" (the default), or
// {"files": "<property id>"} (an externally tagged variant).
type CardPreview struct {
	Kind  string // none, cover, content, files
	Files string // the property id of a files preview
}

func (p CardPreview) isContent() bool { return p.Kind == "" || p.Kind == "content" }

func (p CardPreview) MarshalJSON() ([]byte, error) {
	if p.Kind == "files" {
		return jsonx.Marshal(map[string]string{"files": p.Files})
	}
	if p.Kind == "" {
		return []byte(`"content"`), nil
	}
	return jsonx.Marshal(p.Kind)
}

func (p *CardPreview) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		switch text {
		case "none", "cover", "content":
			*p = CardPreview{Kind: text}
			return nil
		}
		return fmt.Errorf("unknown variant `%s`", text)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil || len(object) != 1 {
		return errors.New("invalid card preview")
	}
	raw, ok := object["files"]
	if !ok {
		return errors.New("invalid card preview")
	}
	var files string
	if err := json.Unmarshal(raw, &files); err != nil {
		return err
	}
	*p = CardPreview{Kind: "files", Files: files}
	return nil
}

// FormAccess is who may submit: members who can read the database, or nobody.
type FormAccess string

const (
	FormMembers FormAccess = "members"
	// FormClosed: the form shows that it takes no answers; a submission is refused (409).
	FormClosed FormAccess = "closed"
)

func (a *FormAccess) UnmarshalJSON(data []byte) error {
	return decodeEnum(data, a, []FormAccess{FormMembers, FormClosed})
}

type FormQuestion struct {
	// The title or a property that stores values (not a computed one).
	PropertyID id.ID `json:"property_id"`
	// Shown instead of the property name. At most 200 characters.
	Label *string `json:"label,omitempty"`
	// Help text under the question. At most 2,000 characters.
	Description *string `json:"description,omitempty"`
	Required    bool    `json:"required" default:""`
}

func (q *FormQuestion) UnmarshalJSON(data []byte) error {
	type plain FormQuestion
	var value plain
	if err := httpx.DecodeStrict(data, &value); err != nil {
		return err
	}
	*q = FormQuestion(value)
	return nil
}

// FormConfig is a form view's layout. A form view without one starts with the title as its one required
// question.
type FormConfig struct {
	// In order. Questions of deleted or computed properties, and repeats, are dropped.
	Questions []FormQuestion `json:"questions" default:""`
	// The heading; absent: the database's title. At most 200 characters.
	Title *string `json:"title,omitempty"`
	// At most 2,000 characters.
	Description *string `json:"description,omitempty"`
	// The submit button; absent: "Submit". At most 200 characters.
	SubmitLabel *string `json:"submit_label,omitempty"`
	// The thank-you text after a submission. At most 2,000 characters.
	Confirmation *string    `json:"confirmation,omitempty"`
	Access       FormAccess `json:"access" default:""`
}

func (f FormConfig) MarshalJSON() ([]byte, error) {
	type plain FormConfig
	value := plain(f)
	value.Questions = nonNil(value.Questions)
	if value.Access == "" {
		value.Access = FormMembers
	}
	return jsonx.Marshal(value)
}

func (f *FormConfig) UnmarshalJSON(data []byte) error {
	type plain FormConfig
	value := plain{Questions: []FormQuestion{}, Access: FormMembers}
	if err := httpx.DecodeStrict(data, &value); err != nil {
		return err
	}
	*f = FormConfig(value)
	return nil
}

// ViewConfig is a view's saved layout. Rules, sorts, columns and cards that name a deleted property are dropped
// when the view is read and saved. Field order and omissions are those of the stored JSON.
type ViewConfig struct {
	// The order of the properties; properties missing here show at the end.
	Columns []ViewColumn `json:"columns"`
	// At most 10.
	Sorts     []ViewSort  `json:"sorts"`
	Filter    FilterGroup `json:"filter"`
	WrapCells bool        `json:"wrap_cells"`
	// Form: the questions and texts. Only form views have one.
	Form *FormConfig `json:"form,omitempty"`
	// Board: the property whose groups are the columns.
	GroupBy *id.ID `json:"group_by,omitempty"`
	// Board: group ids in column order, null for the "No <property>" column.
	GroupOrder   []*string `json:"group_order,omitempty"`
	HiddenGroups []*string `json:"hidden_groups,omitempty"`
	// Board: the property whose groups are the lanes.
	SubGroupBy      *id.ID    `json:"sub_group_by,omitempty"`
	SubGroupOrder   []*string `json:"sub_group_order,omitempty"`
	HiddenSubGroups []*string `json:"hidden_sub_groups,omitempty"`
	HideEmptyGroups bool      `json:"hide_empty_groups,omitempty"`
	// Board: the properties shown on each card, in order.
	CardProperties []id.ID `json:"card_properties,omitempty"`
	// Table: the footer calculation of each property that has one.
	Calculations map[id.ID]Calculation `json:"calculations,omitempty"`
	// The template that "New" and "+" use in this view.
	DefaultTemplateID *id.ID `json:"default_template_id,omitempty"`
	// Calendar: the date, created_time or last_edited_time property that places the rows.
	DatePropertyID *id.ID       `json:"date_property_id,omitempty"`
	CalendarMode   CalendarMode `json:"calendar_mode,omitempty"`
	// Gallery.
	CardPreview CardPreview `json:"card_preview"`
	CardSize    CardSize    `json:"card_size,omitempty"`
	FitImage    bool        `json:"fit_image,omitempty"`
	// Timeline.
	StartPropertyID *id.ID       `json:"start_property_id,omitempty"`
	EndPropertyID   *id.ID       `json:"end_property_id,omitempty"`
	Zoom            TimelineZoom `json:"zoom,omitempty"`
	ShowTable       *bool        `json:"show_table,omitempty"`
	TableColumns    []id.ID      `json:"table_columns,omitempty"`
}

// viewConfigJSON is ViewConfig's wire form; omitempty fields are set to their zero value when they equal the
// default, so they are left out of the JSON.
type viewConfigJSON struct {
	Columns           []ViewColumn          `json:"columns"`
	Sorts             []ViewSort            `json:"sorts"`
	Filter            FilterGroup           `json:"filter"`
	WrapCells         bool                  `json:"wrap_cells"`
	Form              *FormConfig           `json:"form,omitempty"`
	GroupBy           *id.ID                `json:"group_by,omitempty"`
	GroupOrder        []*string             `json:"group_order,omitempty"`
	HiddenGroups      []*string             `json:"hidden_groups,omitempty"`
	SubGroupBy        *id.ID                `json:"sub_group_by,omitempty"`
	SubGroupOrder     []*string             `json:"sub_group_order,omitempty"`
	HiddenSubGroups   []*string             `json:"hidden_sub_groups,omitempty"`
	HideEmptyGroups   bool                  `json:"hide_empty_groups,omitempty"`
	CardProperties    []id.ID               `json:"card_properties,omitempty"`
	Calculations      map[id.ID]Calculation `json:"calculations,omitempty"`
	DefaultTemplateID *id.ID                `json:"default_template_id,omitempty"`
	DatePropertyID    *id.ID                `json:"date_property_id,omitempty"`
	CalendarMode      CalendarMode          `json:"calendar_mode,omitempty"`
	CardPreview       *CardPreview          `json:"card_preview,omitempty"`
	CardSize          CardSize              `json:"card_size,omitempty"`
	FitImage          bool                  `json:"fit_image,omitempty"`
	StartPropertyID   *id.ID                `json:"start_property_id,omitempty"`
	EndPropertyID     *id.ID                `json:"end_property_id,omitempty"`
	Zoom              TimelineZoom          `json:"zoom,omitempty"`
	ShowTable         *bool                 `json:"show_table,omitempty"`
	TableColumns      []id.ID               `json:"table_columns,omitempty"`
}

func (c ViewConfig) MarshalJSON() ([]byte, error) {
	out := viewConfigJSON{
		Columns: nonNil(c.Columns), Sorts: nonNil(c.Sorts), Filter: c.Filter, WrapCells: c.WrapCells, Form: c.Form,
		GroupBy: c.GroupBy, GroupOrder: c.GroupOrder, HiddenGroups: c.HiddenGroups, SubGroupBy: c.SubGroupBy,
		SubGroupOrder: c.SubGroupOrder, HiddenSubGroups: c.HiddenSubGroups, HideEmptyGroups: c.HideEmptyGroups,
		CardProperties: c.CardProperties, Calculations: c.Calculations, DefaultTemplateID: c.DefaultTemplateID,
		DatePropertyID: c.DatePropertyID, FitImage: c.FitImage, StartPropertyID: c.StartPropertyID,
		EndPropertyID: c.EndPropertyID, ShowTable: c.ShowTable, TableColumns: c.TableColumns,
	}
	if c.CalendarMode != CalendarMonth {
		out.CalendarMode = c.CalendarMode
	}
	if !c.CardPreview.isContent() {
		preview := c.CardPreview
		out.CardPreview = &preview
	}
	if c.CardSize != CardMedium {
		out.CardSize = c.CardSize
	}
	if c.Zoom != TimelineMonth {
		out.Zoom = c.Zoom
	}
	return jsonx.Marshal(out)
}

func (c *ViewConfig) UnmarshalJSON(data []byte) error {
	var in struct {
		Columns           []ViewColumn          `json:"columns" default:""`
		Sorts             []ViewSort            `json:"sorts" default:""`
		Filter            FilterGroup           `json:"filter" default:""`
		WrapCells         bool                  `json:"wrap_cells" default:""`
		Form              *FormConfig           `json:"form"`
		GroupBy           *id.ID                `json:"group_by"`
		GroupOrder        []*string             `json:"group_order" default:""`
		HiddenGroups      []*string             `json:"hidden_groups" default:""`
		SubGroupBy        *id.ID                `json:"sub_group_by"`
		SubGroupOrder     []*string             `json:"sub_group_order" default:""`
		HiddenSubGroups   []*string             `json:"hidden_sub_groups" default:""`
		HideEmptyGroups   bool                  `json:"hide_empty_groups" default:""`
		CardProperties    []id.ID               `json:"card_properties" default:""`
		Calculations      map[id.ID]Calculation `json:"calculations" default:""`
		DefaultTemplateID *id.ID                `json:"default_template_id"`
		DatePropertyID    *id.ID                `json:"date_property_id"`
		CalendarMode      CalendarMode          `json:"calendar_mode" default:""`
		CardPreview       CardPreview           `json:"card_preview" default:""`
		CardSize          CardSize              `json:"card_size" default:""`
		FitImage          bool                  `json:"fit_image" default:""`
		StartPropertyID   *id.ID                `json:"start_property_id"`
		EndPropertyID     *id.ID                `json:"end_property_id"`
		Zoom              TimelineZoom          `json:"zoom" default:""`
		ShowTable         *bool                 `json:"show_table"`
		TableColumns      []id.ID               `json:"table_columns" default:""`
	}
	in.Filter = FilterGroup{Op: GroupAnd, Children: []FilterNode{}}
	in.CalendarMode, in.CardPreview, in.CardSize, in.Zoom = CalendarMonth, CardPreview{Kind: "content"}, CardMedium,
		TimelineMonth
	if err := httpx.DecodeStrict(data, &in); err != nil {
		return err
	}
	*c = ViewConfig{
		Columns: in.Columns, Sorts: in.Sorts, Filter: in.Filter, WrapCells: in.WrapCells, Form: in.Form,
		GroupBy: in.GroupBy, GroupOrder: in.GroupOrder, HiddenGroups: in.HiddenGroups, SubGroupBy: in.SubGroupBy,
		SubGroupOrder: in.SubGroupOrder, HiddenSubGroups: in.HiddenSubGroups, HideEmptyGroups: in.HideEmptyGroups,
		CardProperties: in.CardProperties, Calculations: in.Calculations, DefaultTemplateID: in.DefaultTemplateID,
		DatePropertyID: in.DatePropertyID, CalendarMode: in.CalendarMode, CardPreview: in.CardPreview,
		CardSize: in.CardSize, FitImage: in.FitImage, StartPropertyID: in.StartPropertyID,
		EndPropertyID: in.EndPropertyID, Zoom: in.Zoom, ShowTable: in.ShowTable, TableColumns: in.TableColumns,
	}
	return nil
}

// DefaultViewConfig is the view config of a new view.
func DefaultViewConfig() ViewConfig {
	return ViewConfig{Columns: []ViewColumn{}, Sorts: []ViewSort{}, Filter: FilterGroup{Op: GroupAnd,
		Children: []FilterNode{}}, CalendarMode: CalendarMonth, CardPreview: CardPreview{Kind: "content"},
		CardSize: CardMedium, Zoom: TimelineMonth}
}
