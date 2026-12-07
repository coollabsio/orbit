// Package taskfilter is the task view contract: filter trees, display options,
// validation that reports the JSON path of the first bad node, the built-in preset trees, and the SQL a tree
// compiles to on SQLite and Postgres. It also holds the pieces of the task store that the filter
// needs (TaskFieldKind, ParseTaskIdentifier, the visible-parent SQL), so internal/tasks can import it.
package taskfilter

import (
	"fmt"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// Groups may nest this many levels below the root group (the root is level 0).
const MaxNesting = 3

// Conditions across the whole tree.
const MaxConditions = 50

// Values in one condition.
const MaxValues = 100

// Characters in a `text contains` value.
const MaxTextChars = 200

// Largest `offset_days` of a relative date, in either direction.
const MaxOffsetDays = 3_650

// Custom fields a view shows on rows and cards.
const MaxDisplayFields = 50

const (
	maxStatusNameChars = 200
	maxLabelNameChars  = 100
	dayMS              = int64(86_400_000)
)

var (
	statusCategories = []string{"unstarted", "started", "completed", "cancelled", "duplicate"}
	doneCategories   = []string{"completed", "cancelled", "duplicate"}
	relativeCycles   = []string{"current", "next", "previous"}
	priorities       = []string{"none", "low", "medium", "high", "urgent"}
	displayKeys      = []string{"layout", "group_by", "sub_group_by", "order_by", "order_direction", "properties",
		"show_completed", "show_empty_groups", "sub_issues", "custom_fields", "order_field_id"}
)

// ViewState is the filter and display options shared by saved views and per-page preferences.
type ViewState struct {
	Filter  FilterGroup    `json:"filter"`
	Display DisplayOptions `json:"display"`
}

// DefaultViewState is the view state of a new view.
func DefaultViewState() ViewState {
	return ViewState{Filter: FilterGroup{Op: GroupAnd, Children: []FilterNode{}}, Display: DefaultDisplayOptions()}
}

// FilterGroup is an AND/OR group. An empty group matches every task.
type FilterGroup struct {
	Op       GroupOp      `json:"op"`
	Children []FilterNode `json:"children"`
}

// FilterNode is a nested FilterGroup or a Condition (groups carry op and children).
type FilterNode interface{ isFilterNode() }

func (FilterGroup) isFilterNode() {}
func (Condition) isFilterNode()   {}

// Condition is one leaf of a filter tree.
type Condition struct {
	Field FilterField `json:"field"`
	// FieldID is the task field of a custom_field condition; nil for other fields.
	FieldID  *id.ID         `json:"field_id,omitempty"`
	Operator FilterOperator `json:"operator"`
	// Value is a decoded JSON value: nil, bool, json.Number (the stored text form), string, []any or
	// map[string]any. nil is omitted (is_empty and is_not_empty).
	Value any `json:"value,omitempty"`
}

type GroupOp string

const (
	GroupAnd GroupOp = "and"
	GroupOr  GroupOp = "or"
)

type FilterField string

const (
	FieldStatus         FilterField = "status"
	FieldStatusCategory FilterField = "status_category"
	FieldAssignee       FilterField = "assignee"
	FieldCreator        FilterField = "creator"
	FieldLabel          FilterField = "label"
	FieldPriority       FilterField = "priority"
	FieldProject        FilterField = "project"
	FieldDueDate        FilterField = "due_date"
	FieldCreatedAt      FilterField = "created_at"
	FieldUpdatedAt      FilterField = "updated_at"
	FieldText           FilterField = "text"
	FieldParent         FilterField = "parent"
	FieldSubIssues      FilterField = "sub_issues"
	FieldMilestone      FilterField = "milestone"
	FieldCycle          FilterField = "cycle"
	FieldEstimate       FilterField = "estimate"
	FieldCustomField    FilterField = "custom_field"
)

type FilterOperator string

const (
	OpIs          FilterOperator = "is"
	OpIsNot       FilterOperator = "is_not"
	OpIsEmpty     FilterOperator = "is_empty"
	OpIsNotEmpty  FilterOperator = "is_not_empty"
	OpIncludesAny FilterOperator = "includes_any"
	OpIncludesAll FilterOperator = "includes_all"
	OpExcludes    FilterOperator = "excludes"
	OpBefore      FilterOperator = "before"
	OpAfter       FilterOperator = "after"
	OpBetween     FilterOperator = "between"
	OpContains    FilterOperator = "contains"
	OpLessThan    FilterOperator = "less_than"
	OpGreaterThan FilterOperator = "greater_than"
)

// DisplayOptions is how a view shows its tasks.
type DisplayOptions struct {
	Layout          Layout           `json:"layout"`
	GroupBy         GroupBy          `json:"group_by"`
	SubGroupBy      GroupBy          `json:"sub_group_by"`
	OrderBy         OrderBy          `json:"order_by"`
	OrderDirection  OrderDirection   `json:"order_direction"`
	Properties      []TaskProperty   `json:"properties"`
	ShowCompleted   ShowCompleted    `json:"show_completed"`
	ShowEmptyGroups bool             `json:"show_empty_groups"`
	SubIssues       SubIssuesDisplay `json:"sub_issues"`
	// CustomFields are the task fields shown on rows and cards after Properties, in order.
	CustomFields []id.ID `json:"custom_fields,omitempty"`
	// OrderFieldID is the task field of order_by custom_field; nil for every other ordering.
	OrderFieldID *id.ID `json:"order_field_id,omitempty"`
}

// DefaultDisplayOptions are the display options of a new view.
func DefaultDisplayOptions() DisplayOptions {
	return DisplayOptions{
		Layout:         LayoutList,
		GroupBy:        GroupByStatus,
		SubGroupBy:     GroupByNone,
		OrderBy:        OrderByManual,
		OrderDirection: OrderAsc,
		Properties: []TaskProperty{PropertyID, PropertyStatus, PropertyAssignee, PropertyPriority, PropertyProject,
			PropertyDueDate, PropertyLabels, PropertySubIssueProgress},
		ShowCompleted:   ShowCompletedAll,
		ShowEmptyGroups: false,
		SubIssues:       SubIssuesNested,
	}
}

type Layout string

const (
	LayoutList     Layout = "list"
	LayoutBoard    Layout = "board"
	LayoutTimeline Layout = "timeline"
)

type GroupBy string

const (
	GroupByStatus    GroupBy = "status"
	GroupByAssignee  GroupBy = "assignee"
	GroupByPriority  GroupBy = "priority"
	GroupByProject   GroupBy = "project"
	GroupByLabel     GroupBy = "label"
	GroupByMilestone GroupBy = "milestone"
	GroupByCycle     GroupBy = "cycle"
	GroupByNone      GroupBy = "none"
)

type OrderBy string

const (
	OrderByManual      OrderBy = "manual"
	OrderByPriority    OrderBy = "priority"
	OrderByCreated     OrderBy = "created"
	OrderByUpdated     OrderBy = "updated"
	OrderByTitle       OrderBy = "title"
	OrderByDueDate     OrderBy = "due_date"
	OrderByEstimate    OrderBy = "estimate"
	OrderByCustomField OrderBy = "custom_field"
)

type OrderDirection string

const (
	OrderAsc  OrderDirection = "asc"
	OrderDesc OrderDirection = "desc"
)

type TaskProperty string

const (
	PropertyID               TaskProperty = "id"
	PropertyStatus           TaskProperty = "status"
	PropertyAssignee         TaskProperty = "assignee"
	PropertyPriority         TaskProperty = "priority"
	PropertyProject          TaskProperty = "project"
	PropertyDueDate          TaskProperty = "due_date"
	PropertyLabels           TaskProperty = "labels"
	PropertyCreated          TaskProperty = "created"
	PropertyUpdated          TaskProperty = "updated"
	PropertySubIssueProgress TaskProperty = "sub_issue_progress"
	PropertyMilestone        TaskProperty = "milestone"
	PropertyCycle            TaskProperty = "cycle"
	PropertyEstimate         TaskProperty = "estimate"
)

// ShowCompleted is which tasks in a done category (completed, cancelled, duplicate) stay visible.
type ShowCompleted string

const (
	ShowCompletedAll       ShowCompleted = "all"
	ShowCompletedPastWeek  ShowCompleted = "past_week"
	ShowCompletedPastMonth ShowCompleted = "past_month"
	ShowCompletedNone      ShowCompleted = "none"
)

// SubIssuesDisplay is how a view shows sub-issues. nested and flat only change the client; hidden lists
// top-level tasks only.
type SubIssuesDisplay string

const (
	SubIssuesNested SubIssuesDisplay = "nested"
	SubIssuesFlat   SubIssuesDisplay = "flat"
	SubIssuesHidden SubIssuesDisplay = "hidden"
)

// TaskFieldKind is the kind of a task field.
type TaskFieldKind string

const (
	KindText        TaskFieldKind = "text"
	KindNumber      TaskFieldKind = "number"
	KindDate        TaskFieldKind = "date"
	KindSelect      TaskFieldKind = "select"
	KindMultiSelect TaskFieldKind = "multi_select"
	KindCheckbox    TaskFieldKind = "checkbox"
	KindURL         TaskFieldKind = "url"
	// KindTimeTracking is the time logged on the task, in minutes. It stores no values.
	KindTimeTracking TaskFieldKind = "time_tracking"
)

// HasOptions reports whether the kind has options.
func (k TaskFieldKind) HasOptions() bool { return k == KindSelect || k == KindMultiSelect }

// The variants of each enum, in declaration order. Decoding accepts only these.
var (
	groupOps       = []GroupOp{GroupAnd, GroupOr}
	filterFields   = []FilterField{FieldStatus, FieldStatusCategory, FieldAssignee, FieldCreator, FieldLabel, FieldPriority, FieldProject, FieldDueDate, FieldCreatedAt, FieldUpdatedAt, FieldText, FieldParent, FieldSubIssues, FieldMilestone, FieldCycle, FieldEstimate, FieldCustomField}
	filterOps      = []FilterOperator{OpIs, OpIsNot, OpIsEmpty, OpIsNotEmpty, OpIncludesAny, OpIncludesAll, OpExcludes, OpBefore, OpAfter, OpBetween, OpContains, OpLessThan, OpGreaterThan}
	layouts        = []Layout{LayoutList, LayoutBoard, LayoutTimeline}
	groupBys       = []GroupBy{GroupByStatus, GroupByAssignee, GroupByPriority, GroupByProject, GroupByLabel, GroupByMilestone, GroupByCycle, GroupByNone}
	orderBys       = []OrderBy{OrderByManual, OrderByPriority, OrderByCreated, OrderByUpdated, OrderByTitle, OrderByDueDate, OrderByEstimate, OrderByCustomField}
	directions     = []OrderDirection{OrderAsc, OrderDesc}
	taskProperties = []TaskProperty{PropertyID, PropertyStatus, PropertyAssignee, PropertyPriority, PropertyProject, PropertyDueDate, PropertyLabels, PropertyCreated, PropertyUpdated, PropertySubIssueProgress, PropertyMilestone, PropertyCycle, PropertyEstimate}
	showCompleteds = []ShowCompleted{ShowCompletedAll, ShowCompletedPastWeek, ShowCompletedPastMonth, ShowCompletedNone}
	subIssueModes  = []SubIssuesDisplay{SubIssuesNested, SubIssuesFlat, SubIssuesHidden}
	taskFieldKinds = []TaskFieldKind{KindText, KindNumber, KindDate, KindSelect, KindMultiSelect, KindCheckbox, KindURL, KindTimeTracking}
)

// ParseTaskFieldKind reads a stored kind (without an error type).
func ParseTaskFieldKind(value string) (TaskFieldKind, bool) { return enumOf(value, taskFieldKinds) }

// ParseShowCompleted, ParseOrderBy, ParseOrderDirection and ParseSubIssuesDisplay read a request value of these enums.
func ParseShowCompleted(value string) (ShowCompleted, bool) { return enumOf(value, showCompleteds) }
func ParseOrderBy(value string) (OrderBy, bool)             { return enumOf(value, orderBys) }
func ParseOrderDirection(value string) (OrderDirection, bool) {
	return enumOf(value, directions)
}
func ParseSubIssuesDisplay(value string) (SubIssuesDisplay, bool) {
	return enumOf(value, subIssueModes)
}

func enumOf[T ~string](value string, variants []T) (T, bool) {
	for _, variant := range variants {
		if string(variant) == value {
			return variant, true
		}
	}
	return "", false
}

func contains[T comparable](list []T, value T) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// FilterError is the first invalid node: Path is a JSON path such as `filter.children[2].value`.
type FilterError struct {
	Path    string
	Message string
}

func (e *FilterError) Error() string { return fmt.Sprintf("%s: %s", e.Path, e.Message) }

func invalid(path, message string) *FilterError { return &FilterError{Path: path, Message: message} }

// CustomFieldSpec is a task field as filters and sorting read it: its kind and its options' ids, in order.
type CustomFieldSpec struct {
	Kind      TaskFieldKind
	OptionIDs []string
}

// CustomFields are the workspace's task fields that a query names, by id. A missing id is a deleted field.
type CustomFields map[id.ID]CustomFieldSpec
