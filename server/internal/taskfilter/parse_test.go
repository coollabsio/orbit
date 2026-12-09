package taskfilter

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// A canonical lowercase UUIDv7.
const testID = "0190f5b4-7c1e-7a3b-8c4d-5e6f7a8b9c0d"

func value(t *testing.T, text string) any {
	t.Helper()
	v, err := DecodeValue([]byte(text))
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return v
}

func cond(field, operator, value string) string {
	if value == "" {
		return `{"field":"` + field + `","operator":"` + operator + `"}`
	}
	return `{"field":"` + field + `","operator":"` + operator + `","value":` + value + `}`
}

func tree(children ...string) string {
	return `{"op":"and","children":[` + strings.Join(children, ",") + `]}`
}

func repeat(item string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = item
	}
	return out
}

func filterErr(t *testing.T, err error) *FilterError {
	t.Helper()
	var fe *FilterError
	if !errors.As(err, &fe) {
		t.Fatalf("want a FilterError, got %v", err)
	}
	return fe
}

func pathOf(t *testing.T, text string) string {
	t.Helper()
	_, err := ParseFilter(value(t, text))
	return filterErr(t, err).Path
}

func marshal(t *testing.T, v any) string {
	t.Helper()
	b, err := jsonx.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSerdeTellsGroupsFromConditions(t *testing.T) {
	var group FilterGroup
	if err := json.Unmarshal([]byte(`{"op":"or","children":[{"op":"and","children":[]},
		{"field":"priority","operator":"is","value":["high"]},{"field":"assignee","operator":"is_empty"}]}`), &group); err != nil {
		t.Fatal(err)
	}
	if group.Op != GroupOr {
		t.Fatal(group.Op)
	}
	if _, ok := group.Children[0].(FilterGroup); !ok {
		t.Fatalf("%#v", group.Children[0])
	}
	want := Condition{Field: FieldPriority, Operator: OpIs, Value: []any{"high"}}
	if !reflect.DeepEqual(group.Children[1], want) {
		t.Fatalf("%#v", group.Children[1])
	}
	if !reflect.DeepEqual(group.Children[2], Condition{Field: FieldAssignee, Operator: OpIsEmpty}) {
		t.Fatalf("%#v", group.Children[2])
	}
	if got := marshal(t, group.Children[2]); got != `{"field":"assignee","operator":"is_empty"}` {
		t.Fatal(got)
	}
	for _, bad := range []string{
		`{"op":"and","children":[],"field":"priority"}`,
		`{"field":"priority","operator":"is","value":["high"],"extra":1}`,
		`{"field":"story_points","operator":"is","value":["1"]}`,
		`{"op":"and","op":"or","children":[]}`,
	} {
		if _, err := decodeNode([]byte(bad)); err == nil {
			t.Errorf("%s decoded", bad)
		}
	}
	// A struct is also read from the array of its fields.
	var seq FilterGroup
	if err := json.Unmarshal([]byte(`["and",[["priority",null,"is",["high"]]]]`), &seq); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(seq.Children[0], want) {
		t.Fatalf("%#v", seq)
	}
}

func TestParseFilterReportsThePathOfTheFirstBadNode(t *testing.T) {
	ok := cond("priority", "is", `["high"]`)
	for _, c := range []struct{ tree, path string }{
		{tree(ok, ok, cond("priority", "is", `["critical"]`)), "filter.children[2].value[0]"},
		{tree(cond("priority", "is", `"high"`)), "filter.children[0].value"},
		{tree(cond("story_points", "is", `["1"]`)), "filter.children[0].field"},
		{tree(cond("priority", "contains", `"x"`)), "filter.children[0].operator"},
		{tree(cond("priority", "sounds_like", `"x"`)), "filter.children[0].operator"},
		{`{"op":"and","children":[],"mode":"all"}`, "filter.mode"},
		{`{"op":"xor","children":[]}`, "filter.op"},
		{`{"op":"and"}`, "filter.children"},
		{`["not","a","group"]`, "filter"},
		{tree(ok, `{"op":"or","children":[`+cond("project", "is", `["nope"]`)+`]}`), "filter.children[1].children[0].value[0]"},
		{tree(`{"field":"text","operator":"contains","value":"x","negate":true}`), "filter.children[0].negate"},
		// unknown keys are found in sorted order, as in a JSON object
		{`{"zeta":1,"op":"and","children":[],"alpha":2}`, "filter.alpha"},
	} {
		if got := pathOf(t, c.tree); got != c.path {
			t.Errorf("%s: path %q, want %q", c.tree, got, c.path)
		}
	}
}

func TestLimitsAreEnforced(t *testing.T) {
	leaf := cond("priority", "is", `["high"]`)
	nest := func(levels int) string {
		node := tree(leaf)
		for i := 0; i < levels; i++ {
			node = tree(node)
		}
		return node
	}
	if _, err := ParseFilter(value(t, nest(MaxNesting))); err != nil {
		t.Fatal(err)
	}
	if got := pathOf(t, nest(MaxNesting+1)); got != "filter.children[0].children[0].children[0].children[0]" {
		t.Fatal(got)
	}
	if _, err := ParseFilter(value(t, tree(repeat(leaf, MaxConditions)...))); err != nil {
		t.Fatal(err)
	}
	_, err := ParseFilter(value(t, tree(repeat(leaf, MaxConditions+1)...)))
	if fe := filterErr(t, err); fe.Path != "filter.children[50]" || fe.Message != "a filter can have at most 50 conditions" {
		t.Fatal(fe)
	}
	// Conditions are counted across the whole tree.
	if got := pathOf(t, tree(tree(repeat(leaf, 30)...), tree(repeat(leaf, 21)...))); got != "filter.children[1].children[20]" {
		t.Fatal(got)
	}
	ids := make([]string, MaxValues)
	for i := range ids {
		ids[i] = `"` + id.New().String() + `"`
	}
	if _, err := ParseFilter(value(t, tree(cond("label", "includes_any", "["+strings.Join(ids, ",")+"]")))); err != nil {
		t.Fatal(err)
	}
	tooMany := append(ids, `"`+id.New().String()+`"`)
	_, err = ParseFilter(value(t, tree(cond("label", "includes_any", "["+strings.Join(tooMany, ",")+"]"))))
	if fe := filterErr(t, err); fe.Path != "filter.children[0].value" || fe.Message != "must contain at most 100 values" {
		t.Fatal(fe)
	}
	_, err = ParseFilter(value(t, tree(cond("label", "includes_any", `[]`))))
	if fe := filterErr(t, err); fe.Path != "filter.children[0].value" || fe.Message != "must contain at least one value" {
		t.Fatal(fe)
	}
	if _, err := ParseFilter(value(t, tree(cond("text", "contains", `"`+strings.Repeat("é", MaxTextChars)+`"`)))); err != nil {
		t.Fatal(err)
	}
	_, err = ParseFilter(value(t, tree(cond("text", "contains", `"`+strings.Repeat("a", MaxTextChars+1)+`"`))))
	if fe := filterErr(t, err); fe.Path != "filter.children[0].value" || fe.Message != "must be at most 200 characters" {
		t.Fatal(fe)
	}
	_, err = ParseFilter(value(t, tree(cond("text", "contains", `""`))))
	if fe := filterErr(t, err); fe.Message != "must not be empty" {
		t.Fatal(fe)
	}
}

func TestValuesMustFitTheFieldAndOperator(t *testing.T) {
	for _, node := range []string{
		cond("status", "is", `["started:in progress","`+testID+`"]`),
		cond("status_category", "is_not", `["completed","cancelled","duplicate"]`),
		cond("assignee", "is", `["me","`+testID+`"]`),
		cond("assignee", "is_empty", ""),
		cond("creator", "is_not", `["me"]`),
		cond("label", "includes_all", `["`+testID+`"]`),
		cond("label", "is_not_empty", ""),
		cond("priority", "is", `["none","urgent"]`),
		cond("project", "is", `["`+testID+`"]`),
		cond("due_date", "between", `[{"relative":"today"},{"relative":"today","offset_days":6}]`),
		cond("due_date", "before", `{"absolute":"2024-02-29"}`),
		cond("due_date", "after", `{"instant":1790000000000}`),
		cond("created_at", "after", `{"relative":"start_of_week","offset_days":-7}`),
		cond("updated_at", "before", `{"relative":"end_of_week"}`),
		cond("text", "contains", `"  spaced  "`),
		cond("parent", "is", `["none","`+testID+`"]`),
		cond("parent", "is_not", `["`+testID+`"]`),
		cond("sub_issues", "is", `["has","none"]`),
		cond("milestone", "is", `["`+testID+`"]`),
		cond("cycle", "is_not", `["current","next","previous","`+testID+`"]`),
		cond("estimate", "is_empty", ""),
		`{"field":"assignee","operator":"is_empty","value":null}`,
		`{"field":"priority","field_id":null,"operator":"is","value":["low"]}`,
	} {
		if _, err := ParseFilter(value(t, tree(node))); err != nil {
			t.Errorf("%s: %v", node, err)
		}
	}
	for _, c := range []struct{ node, path, message string }{
		{cond("status", "is", `["done"]`), "filter.children[0].value[0]", "is not a valid value for this field"},
		{cond("status", "is", `["archived:old"]`), "filter.children[0].value[0]", ""},
		{cond("status", "is", `["started: "]`), "filter.children[0].value[0]", ""},
		{cond("status_category", "is", `["open"]`), "filter.children[0].value[0]", ""},
		{cond("project", "is", `["me"]`), "filter.children[0].value[0]", ""},
		{cond("project", "is", `["0190F5B4-7C1E-7A3B-8C4D-5E6F7A8B9C0D"]`), "filter.children[0].value[0]", ""},
		{cond("label", "includes_any", `["  "]`), "filter.children[0].value[0]", ""},
		{cond("assignee", "is", `[42]`), "filter.children[0].value[0]", "must be a string"},
		{cond("assignee", "is_empty", `["me"]`), "filter.children[0].value", "must be omitted for this operator"},
		{cond("due_date", "before", `{"absolute":"2026-02-29"}`), "filter.children[0].value.absolute", "must be a YYYY-MM-DD date"},
		{cond("due_date", "before", `{"absolute":"2026-9-1"}`), "filter.children[0].value.absolute", ""},
		{cond("due_date", "before", `{"absolute":"0000-01-01"}`), "filter.children[0].value.absolute", ""},
		{cond("due_date", "before", `{"relative":"yesterday"}`), "filter.children[0].value.relative", "must be today, start_of_week or end_of_week"},
		{cond("due_date", "before", `{"relative":"today","offset_days":1.5}`), "filter.children[0].value.offset_days", "must be a whole number between -3650 and 3650"},
		{cond("due_date", "before", `{"relative":"today","offset_days":6.0}`), "filter.children[0].value.offset_days", ""},
		{cond("due_date", "before", `{"relative":"today","offset_days":4000}`), "filter.children[0].value.offset_days", ""},
		{cond("due_date", "before", `{"relative":"today","offset_days":-9223372036854775808}`), "filter.children[0].value.offset_days", ""},
		{cond("due_date", "before", `{"relative":"today","at":"noon"}`), "filter.children[0].value.at", "is not a date value field"},
		{cond("due_date", "before", `{"absolute":"2026-09-01","relative":"today"}`), "filter.children[0].value.relative", "cannot be combined with absolute"},
		{cond("due_date", "before", `{"instant":1.5}`), "filter.children[0].value.instant", "must be epoch milliseconds"},
		{cond("due_date", "before", `{"instant":1,"absolute":"2026-09-01"}`), "filter.children[0].value.absolute", "cannot be combined with instant"},
		{cond("due_date", "before", `{}`), "filter.children[0].value", "must have absolute or relative"},
		{cond("due_date", "before", `"2026-09-01"`), "filter.children[0].value", "must be a date value"},
		{cond("due_date", "between", `[{"relative":"today"}]`), "filter.children[0].value", "must be a pair of date values"},
		{cond("due_date", "between", `[{"relative":"today"},{"absolute":"tomorrow"}]`), "filter.children[0].value[1].absolute", ""},
		{cond("created_at", "is_empty", ""), "filter.children[0].operator", "is not supported for this field"},
		{cond("text", "contains", `["x"]`), "filter.children[0].value", "must be a string"},
		{cond("parent", "is", `["me"]`), "filter.children[0].value[0]", ""},
		{cond("parent", "is_empty", ""), "filter.children[0].operator", ""},
		{cond("sub_issues", "is_not", `["has"]`), "filter.children[0].operator", ""},
		{cond("sub_issues", "is", `["some"]`), "filter.children[0].value[0]", ""},
		{cond("estimate", "less_than", `3`), "filter.children[0].operator", ""},
		{cond("cycle", "is", `["last"]`), "filter.children[0].value[0]", ""},
		{`{"field":"estimate","field_id":"` + testID + `","operator":"is_empty"}`, "filter.children[0].field_id", "is only for custom_field conditions"},
		{`{"field":"custom_field","operator":"is_empty"}`, "filter.children[0].field_id", "is required"},
		{`{"field":"custom_field","field_id":"nope","operator":"is_empty"}`, "filter.children[0].field_id", "must be a task field id"},
		{`{"operator":"is","value":["low"]}`, "filter.children[0].field", "is required"},
		{`{"field":"priority","value":["low"]}`, "filter.children[0].operator", "is required"},
		{`42`, "filter.children[0]", "must be a condition or a filter group"},
		{`{"op":"and","children":{}}`, "filter.children[0].children", "must be an array"},
	} {
		_, err := ParseFilter(value(t, tree(c.node)))
		fe := filterErr(t, err)
		if fe.Path != c.path || (c.message != "" && fe.Message != c.message) {
			t.Errorf("%s: got %s, want %s: %s", c.node, fe, c.path, c.message)
		}
	}
}

func TestViewStateRoundTripsAndValidatesDisplayRules(t *testing.T) {
	state := DefaultViewState()
	text := marshal(t, state)
	parsed, err := ParseViewState(text)
	if err != nil || !reflect.DeepEqual(parsed, state) {
		t.Fatalf("%v %#v", err, parsed)
	}
	if got := marshal(t, state.Display); got != `{"layout":"list","group_by":"status","sub_group_by":"none","order_by":"manual",`+
		`"order_direction":"asc","properties":["id","status","assignee","priority","project","due_date","labels",`+
		`"sub_issue_progress"],"show_completed":"all","show_empty_groups":false,"sub_issues":"nested"}` {
		t.Fatal(got)
	}
	withDisplay := func(patch string) string {
		base := value(t, text).(map[string]any)
		for key, item := range value(t, patch).(map[string]any) {
			base["display"].(map[string]any)[key] = item
		}
		return marshal(t, base)
	}
	errPath := func(text string) string {
		_, err := ParseViewState(text)
		return filterErr(t, err).Path
	}
	if got := errPath(withDisplay(`{"group_by":"priority","sub_group_by":"priority"}`)); got != "display.sub_group_by" {
		t.Fatal(got)
	}
	for _, ok := range []string{`{"group_by":"none","sub_group_by":"none"}`, `{"layout":"board","group_by":"none"}`} {
		if _, err := ParseViewState(withDisplay(ok)); err != nil {
			t.Fatal(ok, err)
		}
	}
	for _, c := range []struct{ patch, path string }{
		{`{"properties":["id","status","id"]}`, "display.properties[2]"},
		{`{"layout":"gallery"}`, "display.layout"},
		{`{"density":"compact"}`, "display.density"},
		{`{"sub_issues":"tree"}`, "display.sub_issues"},
		{`{"sub_issues":null}`, "display.sub_issues"},
		{`{"show_empty_groups":"no"}`, "display.show_empty_groups"},
		{`{"properties":["id","color"]}`, "display.properties"},
		{`{"custom_fields":null}`, "display.custom_fields"},
	} {
		if got := errPath(withDisplay(c.patch)); got != c.path {
			t.Errorf("%s: %s, want %s", c.patch, got, c.path)
		}
	}
	missing := value(t, text).(map[string]any)
	delete(missing["display"].(map[string]any), "order_by")
	if got := errPath(marshal(t, missing)); got != "display.order_by" {
		t.Fatal(got)
	}
	extra := value(t, text).(map[string]any)
	extra["sort"] = "title"
	if got := errPath(marshal(t, extra)); got != "sort" {
		t.Fatal(got)
	}
	bad := `{"filter":` + tree(cond("priority", "is", `["meh"]`)) + `,"display":` + marshal(t, DefaultDisplayOptions()) + `}`
	if got := errPath(bad); got != "filter.children[0].value[0]" {
		t.Fatal(got)
	}
	_, err = ParseViewState("{not json")
	if fe := filterErr(t, err); fe.Path != "" || fe.Message != "is not valid JSON" {
		t.Fatal(fe)
	}
	_, err = ParseViewState(`[]`)
	if fe := filterErr(t, err); fe.Path != "" || fe.Message != "must be an object with filter and display" {
		t.Fatal(fe)
	}
	// stored state with a broken enum (views_api unreadable_stored_state_is_returned_with_a_state_error)
	if got := errPath(`{"filter":{"op":"xor","children":[]},"display":{}}`); !strings.HasPrefix(got, "filter") {
		t.Fatal(got)
	}

	typed := DefaultViewState()
	typed.Display.SubGroupBy = GroupByStatus
	if fe := filterErr(t, ValidateViewState(typed)); fe.Path != "display.sub_group_by" || fe.Message != "must differ from group_by" {
		t.Fatal(fe)
	}

	legacy := value(t, text).(map[string]any)
	delete(legacy["display"].(map[string]any), "sub_issues")
	parsed, err = ParseViewState(marshal(t, legacy))
	if err != nil || parsed.Display.SubIssues != SubIssuesNested {
		t.Fatal(err, parsed.Display.SubIssues)
	}

	// The typed decode (POST /views bodies) rejects what the typed parse rejects, without a path.
	var decoded ViewState
	if err := json.Unmarshal([]byte(withDisplay(`{"sub_issues":"tree"}`)), &decoded); err == nil {
		t.Fatal("sub_issues tree decoded")
	}
	if err := json.Unmarshal([]byte(text), &decoded); err != nil || !reflect.DeepEqual(decoded, state) {
		t.Fatal(err, decoded)
	}
	legacyText := marshal(t, legacy)
	if err := json.Unmarshal([]byte(legacyText), &decoded); err != nil || decoded.Display.SubIssues != SubIssuesNested {
		t.Fatal(err)
	}
}

func TestPresetsAreValidFixedTrees(t *testing.T) {
	for _, name := range []string{"mine", "overdue", "due_soon", "current_week", "my_week"} {
		preset, ok := PresetFilter(name)
		if !ok || preset.Op != GroupAnd {
			t.Fatal(name)
		}
		if err := ValidateFilter(preset); err != nil {
			t.Fatal(name, err)
		}
	}
	if _, ok := PresetFilter("someday"); ok {
		t.Fatal("someday")
	}
	notDone := `{"field":"status_category","operator":"is_not","value":["completed","cancelled","duplicate"]}`
	thisWeek := `{"field":"due_date","operator":"between","value":[{"relative":"start_of_week"},{"relative":"end_of_week"}]}`
	mine := `{"field":"assignee","operator":"is","value":["me"]}`
	for _, c := range []struct{ name, children string }{
		{"mine", mine},
		{"overdue", `{"field":"due_date","operator":"before","value":{"relative":"today"}},` + notDone},
		{"due_soon", `{"field":"due_date","operator":"between","value":[{"relative":"today"},{"offset_days":6,"relative":"today"}]},` + notDone},
		{"current_week", thisWeek + "," + notDone},
		{"my_week", thisWeek + "," + notDone + "," + mine},
	} {
		preset, _ := PresetFilter(c.name)
		if got, want := marshal(t, preset), `{"op":"and","children":[`+c.children+`]}`; got != want {
			t.Errorf("%s:\n%s\n%s", c.name, got, want)
		}
	}
}

func TestAndGroupsFlattensAndRootsAndKeepsOrGroups(t *testing.T) {
	leaf := func(priority string) FilterNode {
		return Condition{Field: FieldPriority, Operator: OpIs, Value: []any{priority}}
	}
	orGroup := FilterGroup{Op: GroupOr, Children: []FilterNode{leaf("low"), leaf("high")}}
	mine, _ := PresetFilter("mine")
	combined := AndGroups([]FilterGroup{mine, {Op: GroupAnd, Children: []FilterNode{leaf("urgent")}},
		{Op: GroupOr, Children: nil}, orGroup})
	if combined.Op != GroupAnd || len(combined.Children) != 3 ||
		!reflect.DeepEqual(combined.Children[1], leaf("urgent")) || !reflect.DeepEqual(combined.Children[2], orGroup) {
		t.Fatalf("%#v", combined)
	}
	if err := ValidateFilter(combined); err != nil {
		t.Fatal(err)
	}
	if got := marshal(t, AndGroups(nil)); got != `{"op":"and","children":[]}` {
		t.Fatal(got)
	}
}

func TestRelativeDaysResolveInUTCWithMondayWeeks(t *testing.T) {
	const day = int64(86_400_000)
	// 2026-09-24 is day 20_720 since the Unix epoch, a Thursday.
	thursdayLast := timestamp.FromMillis(20_721*day - 1)
	fridayFirst := timestamp.FromMillis(20_721 * day)
	today := DateValue{Kind: DateRelative, Anchor: Today}
	check := func(got, want int64) {
		t.Helper()
		if got != want {
			t.Fatalf("got %d, want %d", got, want)
		}
	}
	check(ResolveDay(today, thursdayLast), 20_720)
	check(ResolveDay(today, fridayFirst), 20_721)
	check(ResolveDay(DateValue{Kind: DateRelative, Anchor: Today, OffsetDays: -3}, thursdayLast), 20_717)
	start := DateValue{Kind: DateRelative, Anchor: StartOfWeek}
	end := DateValue{Kind: DateRelative, Anchor: EndOfWeek}
	sundayLast := timestamp.FromMillis(20_724*day - 1)
	mondayFirst := timestamp.FromMillis(20_724 * day)
	check(ResolveDay(start, sundayLast), 20_717)
	check(ResolveDay(end, sundayLast), 20_723)
	check(ResolveDay(start, mondayFirst), 20_724)
	check(ResolveDay(end, mondayFirst), 20_730)
	// before the epoch, days and weeks still floor
	check(ResolveDay(today, timestamp.FromMillis(-1)), -1)
	check(ResolveDay(start, timestamp.FromMillis(-1)), -3)
	check(ResolveDay(DateValue{Kind: DateInstant, Millis: -1}, mondayFirst), -1)
	for _, c := range []struct {
		text string
		day  int64
	}{{"1970-01-01", 0}, {"2024-02-29", 19_782}, {"2026-09-24", 20_720}, {"0001-01-01", -719_162}} {
		date, err := ParseDateValue(value(t, `{"absolute":"`+c.text+`"}`), "value")
		if err != nil || date != (DateValue{Kind: DateAbsolute, Day: c.day}) {
			t.Fatal(c.text, err, date)
		}
		check(ResolveDay(date, mondayFirst), c.day)
	}
}

func TestViewsRememberShownFieldsAndTheFieldSort(t *testing.T) {
	display := func(extra string) string {
		base := value(t, marshal(t, DefaultDisplayOptions())).(map[string]any)
		for key, item := range value(t, extra).(map[string]any) {
			base[key] = item
		}
		return `{"filter":{"op":"and","children":[]},"display":` + marshal(t, base) + `}`
	}
	stateText := display(`{"custom_fields":["` + testID + `"],"order_by":"custom_field","order_field_id":"` + testID + `"}`)
	parsed, err := ParseViewState(stateText)
	if err != nil || !reflect.DeepEqual(parsed.Display.CustomFields, []id.ID{id.MustParse(testID)}) {
		t.Fatal(err, parsed)
	}
	if got := marshal(t, value(t, marshal(t, parsed))); got != marshal(t, value(t, stateText)) {
		t.Fatalf("%s\n%s", got, stateText)
	}
	plain, err := ParseViewState(display(`{}`))
	if err != nil || strings.Contains(marshal(t, plain), "custom_fields") || strings.Contains(marshal(t, plain), "order_field_id") {
		t.Fatal(err, marshal(t, plain))
	}
	for _, c := range []struct{ extra, path string }{
		{`{"order_by":"custom_field"}`, "display.order_field_id"},
		{`{"order_field_id":"` + testID + `"}`, "display.order_field_id"},
		{`{"custom_fields":["` + testID + `","` + testID + `"]}`, "display.custom_fields[1]"},
		{`{"custom_fields":["x"]}`, "display.custom_fields"},
		{`{"order_by":"custom_field","order_field_id":"x"}`, "display.order_field_id"},
	} {
		_, err := ParseViewState(display(c.extra))
		if got := filterErr(t, err).Path; got != c.path {
			t.Errorf("%s: %s, want %s", c.extra, got, c.path)
		}
	}
	tooMany := make([]string, MaxDisplayFields+1)
	for i := range tooMany {
		tooMany[i] = `"` + id.New().String() + `"`
	}
	_, err = ParseViewState(display(`{"custom_fields":[` + strings.Join(tooMany, ",") + `]}`))
	if fe := filterErr(t, err); fe.Path != "display.custom_fields" || fe.Message != "must contain at most 50 fields" {
		t.Fatal(fe)
	}
}

func TestCustomConditionsNeedAShapeOfSomeKindUntilTheKindIsKnown(t *testing.T) {
	custom := func(operator, v string) string {
		return tree(`{"field":"custom_field","field_id":"` + testID + `","operator":"` + operator + `","value":` + v + `}`)
	}
	for _, ok := range []string{custom("is", "true"), custom("is", "3"), custom("is", `["`+testID+`"]`),
		custom("between", "[1,2]"), custom("between", `[{"absolute":"2026-01-01"},{"relative":"today"}]`)} {
		if _, err := ParseFilter(value(t, ok)); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, c := range []struct{ tree, path, message string }{
		// the first kind that takes the operator reports: number for is
		{custom("is", `"x"`), "filter.children[0].value", "must be a number"},
		{custom("less_than", `"3"`), "filter.children[0].value", "must be a number"},
		{custom("between", `"x"`), "filter.children[0].value", "must be a pair of numbers"},
		{custom("contains", `3`), "filter.children[0].value", "must be a string"},
		{custom("includes_any", `["x"]`), "filter.children[0].value[0]", "must be an option id"},
	} {
		_, err := ParseFilter(value(t, c.tree))
		if fe := filterErr(t, err); fe.Path != c.path || fe.Message != c.message {
			t.Errorf("%s: %s", c.tree, fe)
		}
	}
	group, err := ParseFilter(value(t, custom("is", "3")))
	if err != nil {
		t.Fatal(err)
	}
	fieldID := id.MustParse(testID)
	if got := CustomFieldIDs(group); !reflect.DeepEqual(got, []id.ID{fieldID}) {
		t.Fatal(got)
	}
	fields := CustomFields{fieldID: {Kind: KindCheckbox}}
	if fe := filterErr(t, ValidateCustomFields(group, fields)); fe.Path != "filter.children[0].value" || fe.Message != "must be true or false" {
		t.Fatal(fe)
	}
	if err := ValidateCustomFields(group, CustomFields{}); err != nil {
		t.Fatal(err)
	}
	fields = CustomFields{fieldID: {Kind: KindSelect}}
	if fe := filterErr(t, ValidateCustomFields(group, fields)); fe.Path != "filter.children[0].value" || fe.Message != "must be an array of option ids" {
		t.Fatal(fe)
	}
}

func TestDaysFormatAsISODates(t *testing.T) {
	for _, c := range []struct {
		day  int64
		text string
		ok   bool
	}{
		{0, "1970-01-01", true},
		{-1, "1969-12-31", true},
		{-719_162, "0001-01-01", true},
		{-719_163, "0000-12-31", true},
		{-719_529, "-0001-12-31", true},
		{daysFromCivil(10000, 1, 1), "+10000-01-01", true},
		{daysFromCivil(262_143, 12, 31), "+262143-12-31", true},
		{daysFromCivil(262_143, 12, 31) + 1, "", false},
		{daysFromCivil(-262_144, 1, 1), "-262144-01-01", true},
		{daysFromCivil(-262_144, 1, 1) - 1, "", false},
		{1 << 40, "", false},
	} {
		text, ok := ymd(c.day)
		if text != c.text || ok != c.ok {
			t.Errorf("ymd(%d) = %q %v, want %q", c.day, text, ok, c.text)
		}
	}
	day, ok := ParseYMD("2026-02-28")
	if text, _ := ymd(day); !ok || text != "2026-02-28" {
		t.Fatal(text)
	}
	for _, bad := range []string{"2026-02-29", "2026-13-01", "2026-00-10", "+026-01-01", "2026-01-1é", "２026-01-01", "0000-01-01"} {
		if _, ok := ParseYMD(bad); ok {
			t.Error(bad)
		}
	}
}

func compile(t *testing.T, text string, backend db.Backend, fields CustomFields) *db.SqlBuilder {
	t.Helper()
	group, err := ParseFilter(value(t, text))
	if err != nil {
		t.Fatal(err)
	}
	query := db.NewSqlBuilder("SELECT tasks.id FROM tasks WHERE 1 = 1")
	PushFilter(query, group, &FilterContext{Scope: access.ScopeAll, ActorID: id.New(), Now: 0, Backend: backend, CustomFields: fields})
	return query
}

func TestValuesAreBoundNeverInterpolated(t *testing.T) {
	sql := compile(t, tree(cond("text", "contains", `"x' OR 1=1 --"`), cond("status", "is", `["started:it's"]`)), db.Sqlite, nil).SQL()
	if strings.Contains(sql, "1=1") || strings.Contains(sql, "it's") || strings.Count(sql, "$") != 3 {
		t.Fatal(sql)
	}
}

func TestEmptyGroupsMatchEverythingAndChildrenAreParenthesised(t *testing.T) {
	if got := compile(t, `{"op":"and","children":[]}`, db.Sqlite, nil).SQL(); got != "SELECT tasks.id FROM tasks WHERE 1 = 1 AND (1 = 1)" {
		t.Fatal(got)
	}
	got := compile(t, `{"op":"or","children":[`+cond("priority", "is", `["high"]`)+`,{"op":"and","children":[]}]}`, db.Sqlite, nil).SQL()
	if got != "SELECT tasks.id FROM tasks WHERE 1 = 1 AND ((tasks.priority IN ($1)) OR (1 = 1))" {
		t.Fatal(got)
	}
}

func TestShowCompletedAllAddsNothing(t *testing.T) {
	query := db.NewSqlBuilder("SELECT 1")
	PushShowCompleted(query, ShowCompletedAll, 0)
	if query.SQL() != "SELECT 1" {
		t.Fatal(query.SQL())
	}
	PushShowCompleted(query, ShowCompletedPastWeek, 0)
	if !strings.Contains(query.SQL(), "tasks.completed_at >= $1") || query.Args()[0] != -7*dayMS {
		t.Fatal(query.SQL(), query.Args())
	}
}

func TestParentFiltersNeverCompareNull(t *testing.T) {
	sql := compile(t, tree(cond("parent", "is_not", `["`+testID+`","none"]`)), db.Sqlite, nil).SQL()
	visible := HasVisibleParentSQL(access.ScopeAll, "tasks.parent_task_id")
	if !strings.Contains(sql, "NOT (NOT "+visible+" OR ("+visible+" AND tasks.parent_task_id IN ($1)))") {
		t.Fatal(sql)
	}
}

// The bound text search pattern lower-cases with the full Unicode mapping, and an identifier or a number
// also matches the task number.
func TestTextSearchBindsRustLowercaseAndIdentifiers(t *testing.T) {
	for _, c := range []struct {
		text string
		args []any
	}{
		{"ΣΑΣ Σ", []any{"%σας σ%", "%σας σ%"}},
		{"İx", []any{"%i\u0307x%", "%i\u0307x%"}},
		{"50%_\\", []any{`%50\%\_\\%`, `%50\%\_\\%`}},
		{" eng-12 ", []any{"% eng-12 %", "% eng-12 %", int64(12), "ENG"}},
		{"#7", []any{"%#7%", "%#7%", int64(7)}},
		{"+7", []any{"%+7%", "%+7%", int64(7)}},
		{"0", []any{"%0%", "%0%"}},
		{"eng-0", []any{"%eng-0%", "%eng-0%"}},
		{"a-b-3", []any{"%a-b-3%", "%a-b-3%"}},
	} {
		query := compile(t, tree(cond("text", "contains", marshal(t, c.text))), db.Sqlite, nil)
		if !reflect.DeepEqual(query.Args(), c.args) {
			t.Errorf("%q: %#v, want %#v", c.text, query.Args(), c.args)
		}
	}
}

func TestDecodeValueKeepsSerdeNumberText(t *testing.T) {
	for in, out := range map[string]string{
		`[1, -0, 1.0, 1e2, 2.50, 18446744073709551615, 18446744073709551616, -9223372036854775809, 1E-7]`: `[1,-0.0,1.0,100.0,2.5,18446744073709551615,1.8446744073709552e+19,-9.223372036854776e+18,1e-7]`,
		`{"b":1,"a":"\u00e9<>&"}`: `{"a":"é<>&","b":1}`,
	} {
		v, err := DecodeValue([]byte(in))
		if err != nil {
			t.Fatal(err)
		}
		if got := marshal(t, v); got != out {
			t.Errorf("%s: %s, want %s", in, got, out)
		}
	}
	if _, err := DecodeValue([]byte(`1e400`)); err == nil {
		t.Fatal("1e400 decoded")
	}
	if _, err := DecodeValue([]byte(`{} {}`)); err == nil {
		t.Fatal("trailing data decoded")
	}
}
