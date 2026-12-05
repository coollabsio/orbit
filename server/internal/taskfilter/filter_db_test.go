package taskfilter

import (
	"context"
	"testing"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// filterData is five tasks in one project, created by the owner.
//
// | title   | status      | priority | assignees     | labels  | due (UTC)                   | created   |
// |---------|-------------|----------|---------------|---------|-----------------------------|-----------|
// | Alpha   | Backlog     | urgent   | owner         | bug     | Wed 2026-09-23 10:00        | now − 10d |
// | Bravo   | In Progress | high     | member        | bug, ui | Thu 2026-09-24 02:00 (today)| now − 3d  |
// | Charlie | Done        | none     | —             | —       | —                           | now − 1d  |
// | Delta   | Todo        | low      | member        | ui      | Mon 2026-09-28 01:00        | now       |
// | Echo    | Cancelled   | medium   | owner, member | —       | Sun 2026-09-27 23:59:59.999 | now − 2d  |
//
// Delta's description is "Ship 100% of the done_ish work".
type filterData struct {
	*world
	project       project
	member        id.ID
	bug, ui, done id.ID
}

func newFilterData(t *testing.T, database *db.Database) filterData {
	w := newWorld(t, database)
	p := w.project("ENG", false)
	member := w.member("filters@example.com", "member")
	bug, ui := w.label(p, "bug"), w.label(p, "ui")
	for _, spec := range []taskSpec{
		{title: "Alpha", status: "Backlog", priority: "urgent", assignees: []id.ID{w.owner}, labels: []id.ID{bug},
			due: ptr(20_719*filterDay + 10*filterHour), created: filterNow - 10*filterDay},
		{title: "Bravo", status: "In Progress", priority: "high", assignees: []id.ID{member}, labels: []id.ID{bug, ui},
			due: ptr(20_720*filterDay + 2*filterHour), created: filterNow - 3*filterDay},
		{title: "Charlie", status: "Done", created: filterNow - filterDay},
		{title: "Delta", status: "Todo", priority: "low", description: "Ship 100% of the done_ish work",
			assignees: []id.ID{member}, labels: []id.ID{ui}, due: ptr(20_724*filterDay + filterHour), created: filterNow},
		{title: "Echo", status: "Cancelled", priority: "medium", assignees: []id.ID{w.owner, member},
			due: ptr(20_724*filterDay - 1), created: filterNow - 2*filterDay},
	} {
		w.task(p, spec)
	}
	return filterData{world: w, project: p, member: member, bug: bug, ui: ui, done: p.statuses["Done"]}
}

func TestFilterTreesMatchEveryFieldAndOperator(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		data := newFilterData(t, database)
		member, bug, ui, done := data.member.String(), data.bug.String(), data.ui.String(), data.done.String()
		projectID, unknown := data.project.id.String(), id.New().String()
		all := []string{"Alpha", "Bravo", "Charlie", "Delta", "Echo"}
		urgent := cond("priority", "is", `["urgent"]`)
		notDone := cond("status_category", "is_not", `["completed","cancelled","duplicate"]`)
		owner := listing{scope: access.ScopeAll}
		for _, c := range []struct {
			tree string
			want []string
		}{
			// status
			{only("status", "is", `["started:in progress"]`), []string{"Bravo"}},
			{only("status", "is", `["started:In Progress"]`), []string{"Bravo"}},
			{only("status", "is", `["started:  IN PROGRESS "]`), []string{"Bravo"}},
			{only("status", "is", `["unstarted:in progress"]`), nil},
			{only("status", "is_not", `["unstarted:backlog","unstarted:todo"]`), []string{"Bravo", "Charlie", "Echo"}},
			{only("status", "is", quoted(done)), []string{"Charlie"}},
			{only("status", "is", quoted(unknown)), nil},
			{only("status", "is", quoted(done, "unstarted:todo")), []string{"Charlie", "Delta"}},
			{only("status", "is_not", quoted(done, "unstarted:todo")), []string{"Alpha", "Bravo", "Echo"}},
			// status_category
			{only("status_category", "is", `["completed","cancelled"]`), []string{"Charlie", "Echo"}},
			{only("status_category", "is_not", `["completed","cancelled","duplicate"]`), []string{"Alpha", "Bravo", "Delta"}},
			// assignee (active members only; "me" is the caller)
			{only("assignee", "is", `["me"]`), []string{"Alpha", "Echo"}},
			{only("assignee", "is", quoted(member)), []string{"Bravo", "Delta", "Echo"}},
			{only("assignee", "is_not", `["me"]`), []string{"Bravo", "Charlie", "Delta"}},
			{only("assignee", "is_empty", ""), []string{"Charlie"}},
			{only("assignee", "is_not_empty", ""), []string{"Alpha", "Bravo", "Delta", "Echo"}},
			{only("assignee", "is", quoted(unknown)), nil},
			// creator
			{only("creator", "is", `["me"]`), all},
			{only("creator", "is", quoted(member)), nil},
			{only("creator", "is_not", `["me"]`), nil},
			// label
			{only("label", "includes_any", quoted(bug)), []string{"Alpha", "Bravo"}},
			{only("label", "includes_all", quoted(bug, ui)), []string{"Bravo"}},
			{only("label", "includes_all", quoted(bug, unknown)), nil},
			{only("label", "excludes", quoted(bug)), []string{"Charlie", "Delta", "Echo"}},
			{only("label", "is_empty", ""), []string{"Charlie", "Echo"}},
			{only("label", "is_not_empty", ""), []string{"Alpha", "Bravo", "Delta"}},
			{only("label", "includes_any", quoted(unknown)), nil},
			// priority
			{only("priority", "is", `["urgent","high"]`), []string{"Alpha", "Bravo"}},
			{only("priority", "is_not", `["none"]`), []string{"Alpha", "Bravo", "Delta", "Echo"}},
			// project
			{only("project", "is", quoted(projectID)), all},
			{only("project", "is_not", quoted(projectID)), nil},
			{only("project", "is", quoted(unknown)), nil},
			// due_date: before is exclusive, after D means >= D + 1 day, between is inclusive of both days
			{only("due_date", "before", `{"relative":"today"}`), []string{"Alpha"}},
			{only("due_date", "after", `{"relative":"today"}`), []string{"Delta", "Echo"}},
			{only("due_date", "between", `[{"relative":"today"},{"relative":"today"}]`), []string{"Bravo"}},
			{only("due_date", "between", `[{"relative":"start_of_week"},{"relative":"end_of_week"}]`), []string{"Alpha", "Bravo", "Echo"}},
			{only("due_date", "before", `{"absolute":"2026-09-24"}`), []string{"Alpha"}},
			{only("due_date", "after", `{"relative":"today","offset_days":3}`), []string{"Delta"}},
			{only("due_date", "is_empty", ""), []string{"Charlie"}},
			{only("due_date", "is_not_empty", ""), []string{"Alpha", "Bravo", "Delta", "Echo"}},
			// instants are exact: before T is < T, after T is > T, a between end is <= T
			{only("due_date", "before", `{"instant":1790157600000}`), nil},
			{only("due_date", "before", `{"instant":1790157600001}`), []string{"Alpha"}},
			{only("due_date", "after", `{"instant":1790215200000}`), []string{"Delta", "Echo"}},
			{only("due_date", "after", `{"instant":1790215199999}`), []string{"Bravo", "Delta", "Echo"}},
			{only("due_date", "between", `[{"instant":1790215200000},{"instant":1790215200000}]`), []string{"Bravo"}},
			{only("due_date", "between", `[{"absolute":"2026-09-24"},{"instant":1790553599999}]`), []string{"Bravo", "Echo"}},
			{only("due_date", "between", `[{"absolute":"2026-09-24"},{"instant":1790553599998}]`), []string{"Bravo"}},
			// created_at / updated_at
			{only("created_at", "before", `{"relative":"today","offset_days":-2}`), []string{"Alpha", "Bravo"}},
			{only("created_at", "after", `{"relative":"today","offset_days":-1}`), []string{"Delta"}},
			{only("updated_at", "after", `{"absolute":"2026-09-23"}`), []string{"Delta"}},
			// text: case-insensitive, LIKE wildcards are literal, identifiers and numbers find the task
			{only("text", "contains", `"ALPHA"`), []string{"Alpha"}},
			{only("text", "contains", `"100%"`), []string{"Delta"}},
			{only("text", "contains", `"%"`), []string{"Delta"}},
			{only("text", "contains", `"_ish"`), []string{"Delta"}},
			{only("text", "contains", `"eng-2"`), []string{"Bravo"}},
			{only("text", "contains", `" ENG-3 "`), []string{"Charlie"}},
			{only("text", "contains", `"OPS-3"`), nil},
			{only("text", "contains", `"#4"`), []string{"Delta"}},
			{only("text", "contains", `"5"`), []string{"Echo"}},
			// groups
			{`{"op":"or","children":[` + urgent + `,` + cond("label", "includes_any", quoted(ui)) + `]}`, []string{"Alpha", "Bravo", "Delta"}},
			{tree(notDone, `{"op":"or","children":[`+cond("assignee", "is_empty", "")+`,`+tree(cond("priority", "is", `["low"]`))+`]}`), []string{"Delta"}},
			{tree(), all},
			{tree(`{"op":"or","children":[]}`, urgent), []string{"Alpha"}},
			{`{"op":"or","children":[` + tree() + `,` + urgent + `]}`, all},
		} {
			want := c.want
			if want == nil {
				want = []string{}
			}
			expect(t, c.tree, data.titles(owner, c.tree), want...)
		}
		expect(t, "member me", data.titles(listing{actor: data.member, scope: access.ScopeMember(data.member)},
			only("assignee", "is", `["me"]`)), "Bravo", "Delta", "Echo")
	})
}

// A suspended member is no assignee: is_empty matches their tasks, is does not.
func TestAssigneeConditionsCountActiveMembersOnly(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		p := w.project("ENG", false)
		suspended := w.member("suspended@example.com", "member")
		w.task(p, taskSpec{title: "Suspended", assignees: []id.ID{suspended}})
		w.task(p, taskSpec{title: "Both", assignees: []id.ID{suspended, w.owner}})
		w.task(p, taskSpec{title: "Owner", assignees: []id.ID{w.owner}})
		w.exec("UPDATE users SET suspended_at = 1 WHERE id = $1", suspended)
		owner := listing{scope: access.ScopeAll}
		expect(t, "is_empty", w.titles(owner, only("assignee", "is_empty", "")), "Suspended")
		expect(t, "is_not_empty", w.titles(owner, only("assignee", "is_not_empty", "")), "Both", "Owner")
		expect(t, "is", w.titles(owner, only("assignee", "is", quoted(suspended))))
		expect(t, "is_not", w.titles(owner, only("assignee", "is_not", quoted(suspended))), "Both", "Owner", "Suspended")
	})
}

func TestPresetsResolveDaysAndWeeksInUTC(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		data := newFilterData(t, database)
		sundayLast, mondayFirst := 20_724*filterDay-1, 20_724*filterDay
		ownerAt := func(now int64) listing { return listing{scope: access.ScopeAll, now: now} }
		memberAt := listing{actor: data.member, scope: access.ScopeMember(data.member), now: filterNow}
		for _, c := range []struct {
			name string
			l    listing
			want []string
		}{
			{"overdue", ownerAt(filterNow), []string{"Alpha"}},
			{"due_soon", ownerAt(filterNow), []string{"Bravo", "Delta"}},
			{"current_week", ownerAt(filterNow), []string{"Alpha", "Bravo"}},
			{"mine", ownerAt(filterNow), []string{"Alpha", "Echo"}},
			{"mine", memberAt, []string{"Bravo", "Delta", "Echo"}},
			{"my_week", ownerAt(filterNow), []string{"Alpha"}},
			{"my_week", memberAt, []string{"Bravo"}},
			{"overdue", ownerAt(sundayLast), []string{"Alpha", "Bravo"}},
			{"current_week", ownerAt(sundayLast), []string{"Alpha", "Bravo"}},
			{"current_week", ownerAt(mondayFirst), []string{"Delta"}},
			{"overdue", ownerAt(mondayFirst), []string{"Alpha", "Bravo"}},
		} {
			preset, _ := PresetFilter(c.name)
			expect(t, c.name, data.list(c.l, preset), c.want...)
		}
	})
}

func TestShowCompletedWindowsUseCompletedAt(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		p := w.project("ENG", false)
		for _, c := range []struct {
			title, status string
			ageDays       int64
		}{{"Open", "Backlog", 0}, {"Done recently", "Done", 2}, {"Cancelled recently", "Cancelled", 1},
			{"Done last month", "Done", 20}, {"Done long ago", "Done", 40}} {
			w.task(p, taskSpec{title: c.title, status: c.status, created: filterNow - c.ageDays*filterDay})
		}
		for _, c := range []struct {
			show ShowCompleted
			want []string
		}{
			{ShowCompletedAll, []string{"Cancelled recently", "Done last month", "Done long ago", "Done recently", "Open"}},
			{ShowCompletedPastMonth, []string{"Cancelled recently", "Done last month", "Done recently", "Open"}},
			{ShowCompletedPastWeek, []string{"Cancelled recently", "Done recently", "Open"}},
			{ShowCompletedNone, []string{"Open"}},
		} {
			expect(t, string(c.show), w.titles(listing{scope: access.ScopeAll, show: c.show}, tree()), c.want...)
		}
	})
}

// sub_issue_filters_and_hidden_display_select_by_hierarchy, plus parents the reader cannot see.
func TestSubIssueFiltersSelectByVisibleHierarchy(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		p := w.project("ENG", false)
		secret := w.project("SEC", true)
		member := w.member("reader@example.com", "member")
		parent := w.task(p, taskSpec{title: "Parent"})
		child := w.task(p, taskSpec{title: "Child", parent: &parent})
		w.task(p, taskSpec{title: "Loner"})
		hiddenParent := w.task(secret, taskSpec{title: "Hidden parent"})
		w.task(p, taskSpec{title: "Orphan", parent: &hiddenParent})
		w.task(secret, taskSpec{title: "Hidden child", parent: &parent})
		owner, reader := listing{scope: access.ScopeAll}, listing{actor: member, scope: access.ScopeMember(member)}
		for _, c := range []struct {
			l    listing
			tree string
			want []string
		}{
			{owner, only("parent", "is", quoted(parent)), []string{"Child", "Hidden child"}},
			{owner, only("parent", "is", `["none"]`), []string{"Hidden parent", "Loner", "Parent"}},
			{owner, only("parent", "is", quoted("none", parent)), []string{"Child", "Hidden child", "Hidden parent", "Loner", "Parent"}},
			{owner, only("parent", "is_not", quoted(parent)), []string{"Hidden parent", "Loner", "Orphan", "Parent"}},
			{owner, only("parent", "is_not", `["none"]`), []string{"Child", "Hidden child", "Orphan"}},
			{owner, only("sub_issues", "is", `["has"]`), []string{"Hidden parent", "Parent"}},
			{owner, only("sub_issues", "is", `["none"]`), []string{"Child", "Hidden child", "Loner", "Orphan"}},
			{owner, only("sub_issues", "is", `["has","none"]`), []string{"Child", "Hidden child", "Hidden parent", "Loner", "Orphan", "Parent"}},
			// the member does not see the private project: its parent is none, its child does not count
			{reader, only("parent", "is", `["none"]`), []string{"Loner", "Orphan", "Parent"}},
			{reader, only("parent", "is", quoted(hiddenParent)), nil},
			{reader, only("sub_issues", "is", `["has"]`), []string{"Parent"}},
		} {
			expect(t, c.tree, w.titles(c.l, c.tree), c.want...)
		}
		// Trashed children are not sub-issues, and a trashed parent is no parent.
		w.exec("UPDATE tasks SET deleted_at = 1 WHERE id = $1", child)
		w.exec("UPDATE projects SET deleted_at = 1 WHERE id = $1", secret.id)
		expect(t, "trashed", w.titles(owner, only("sub_issues", "is", `["has"]`)))
		expect(t, "trashed parent", w.titles(owner, only("parent", "is", `["none"]`)), "Loner", "Orphan", "Parent")
	})
}

// labels_belong_to_one_project: label conditions match by trimmed, case-insensitive name in every project.
func TestLabelConditionsMatchByNameAcrossProjects(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		p, other := w.project("ENG", false), w.project("LBL", false)
		bug, docs := w.label(p, "Bug"), w.label(p, "Docs")
		otherBug := w.label(other, "bug")
		w.task(other, taskSpec{title: "Moved", labels: []id.ID{otherBug}})
		w.task(p, taskSpec{title: "Stays", labels: []id.ID{bug}})
		w.task(p, taskSpec{title: "Docs only", labels: []id.ID{docs}})
		legacy := id.New()
		w.exec("INSERT INTO label_name_aliases (label_id, workspace_id, name) VALUES ($1, $2, ' BUG ')", legacy, w.workspace)
		// an alias wins over the label it names (the label kept its id but was renamed)
		w.exec("INSERT INTO label_name_aliases (label_id, workspace_id, name) VALUES ($1, $2, 'docs')", otherBug, w.workspace)
		owner := listing{scope: access.ScopeAll}
		for _, c := range []struct {
			tree string
			want []string
		}{
			{only("label", "includes_any", quoted(bug)), []string{"Moved", "Stays"}},
			{only("label", "includes_all", quoted(bug, docs)), nil},
			{only("label", "excludes", quoted(bug)), []string{"Docs only"}},
			{only("label", "includes_all", `["BUG","  bug "]`), []string{"Moved", "Stays"}},
			{only("label", "includes_all", `["bug","nothing"]`), nil},
			{only("label", "includes_any", quoted(legacy)), []string{"Moved", "Stays"}},
			{only("label", "includes_any", quoted(otherBug)), []string{"Docs only"}},
			{only("label", "includes_any", quoted(id.New())), nil},
			{only("label", "excludes", quoted(id.New())), []string{"Docs only", "Moved", "Stays"}},
		} {
			expect(t, c.tree, w.titles(owner, c.tree), c.want...)
		}
	})
}

// Milestones, cycles (by id and current/next/previous of the task's own project) and estimates.
func TestPlanningConditions(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		p, other := w.project("ENG", false), w.project("OPS", false)
		milestone := id.New()
		w.exec("INSERT INTO task_milestones (id, workspace_id, project_id, name, created_at, updated_at) "+
			"VALUES ($1, $2, $3, 'M1', 0, 0)", milestone, w.workspace, p.id)
		cycle := func(pr project, number, starts, ends int64) id.ID {
			cycleID := id.New()
			w.exec("INSERT INTO task_cycles (id, workspace_id, project_id, number, starts_at, ends_at, created_at, updated_at) "+
				"VALUES ($1, $2, $3, $4, $5, $6, 0, 0)", cycleID, w.workspace, pr.id, number, starts, ends)
			return cycleID
		}
		now := filterNow
		previous := cycle(p, 1, now-14*filterDay, now-7*filterDay)
		older := cycle(p, 2, now-21*filterDay, now-14*filterDay)
		current := cycle(p, 3, now-7*filterDay, now)
		next := cycle(p, 4, now+filterDay, now+8*filterDay)
		later := cycle(p, 5, now+8*filterDay, now+15*filterDay)
		otherCurrent := cycle(other, 1, now-filterDay, now+filterDay)
		w.task(p, taskSpec{title: "Previous", cycle: &previous, milestone: &milestone, estimate: ptr(int64(3))})
		w.task(p, taskSpec{title: "Older", cycle: &older, estimate: ptr(int64(0))})
		w.task(p, taskSpec{title: "Current", cycle: &current})
		w.task(p, taskSpec{title: "Next", cycle: &next})
		w.task(p, taskSpec{title: "Later", cycle: &later})
		w.task(other, taskSpec{title: "Other current", cycle: &otherCurrent})
		w.task(p, taskSpec{title: "None"})
		owner := listing{scope: access.ScopeAll}
		for _, c := range []struct {
			tree string
			want []string
		}{
			{only("milestone", "is", quoted(milestone)), []string{"Previous"}},
			{only("milestone", "is_not", quoted(milestone)), []string{"Current", "Later", "Next", "None", "Older", "Other current"}},
			{only("milestone", "is_empty", ""), []string{"Current", "Later", "Next", "None", "Older", "Other current"}},
			{only("milestone", "is_not_empty", ""), []string{"Previous"}},
			{only("estimate", "is_empty", ""), []string{"Current", "Later", "Next", "None", "Other current"}},
			{only("estimate", "is_not_empty", ""), []string{"Older", "Previous"}},
			{only("cycle", "is", quoted(older)), []string{"Older"}},
			{only("cycle", "is", `["current"]`), []string{"Other current"}},
			{only("cycle", "is", `["next"]`), []string{"Next"}},
			{only("cycle", "is", `["previous"]`), []string{"Current"}},
			{only("cycle", "is", quoted("next", "previous", older)), []string{"Current", "Next", "Older"}},
			{only("cycle", "is_not", `["previous"]`), []string{"Later", "Next", "None", "Older", "Other current", "Previous"}},
			{only("cycle", "is_empty", ""), []string{"None"}},
			{only("cycle", "is_not_empty", ""), []string{"Current", "Later", "Next", "Older", "Other current", "Previous"}},
		} {
			expect(t, c.tree, w.titles(owner, c.tree), c.want...)
		}
		// [starts_at, ends_at): at a cycle's start it is current, at its end it is previous
		at := func(ms int64) listing { return listing{scope: access.ScopeAll, now: ms} }
		expect(t, "current at start", w.titles(at(now-7*filterDay), only("cycle", "is", `["current"]`)), "Current")
		expect(t, "previous at end", w.titles(at(now-7*filterDay), only("cycle", "is", `["previous"]`)), "Previous")
	})
}

type fieldSet struct {
	customer, budget, deadline, notes, link, signed, tags id.ID
	customerOptions, tagOptions                           []string
	tasks                                                 []id.ID
}

// tasksWithFieldValues creates a field set and values: t1..t5 (t4 has no
// values), in id order.
func tasksWithFieldValues(w *world, p project) fieldSet {
	var set fieldSet
	set.customer, set.customerOptions = w.field(KindSelect, "Acme", "Beta", "Cobalt")
	set.tags, set.tagOptions = w.field(KindMultiSelect, "x", "y")
	set.budget, _ = w.field(KindNumber)
	set.deadline, _ = w.field(KindDate)
	set.notes, _ = w.field(KindText)
	set.link, _ = w.field(KindURL)
	set.signed, _ = w.field(KindCheckbox)
	for i, taskID := range sortedIDs(5) {
		set.tasks = append(set.tasks, w.task(p, taskSpec{title: "t" + string(rune('1'+i)), id: taskID}))
	}
	acme, beta, cobalt := set.customerOptions[0], set.customerOptions[1], set.customerOptions[2]
	x, y := set.tagOptions[0], set.tagOptions[1]
	for _, v := range []struct {
		task  int
		field id.ID
		json  string
	}{
		{0, set.customer, `"` + acme + `"`}, {0, set.budget, `10`}, {0, set.deadline, `"2026-01-10"`},
		{0, set.notes, `"Hello World"`}, {0, set.link, `"https://example.com/a"`}, {0, set.signed, `true`},
		{0, set.tags, `["` + x + `","` + y + `"]`},
		{1, set.customer, `"` + beta + `"`}, {1, set.budget, `2.5`}, {1, set.deadline, `"2026-02-01"`},
		{1, set.notes, `"other"`}, {1, set.tags, `["` + y + `"]`},
		{2, set.customer, `"` + cobalt + `"`}, {2, set.budget, `100`}, {2, set.deadline, `"2026-01-31"`},
		{4, set.customer, `"` + acme + `"`}, {4, set.budget, `-1`},
	} {
		w.setValue(set.tasks[v.task], v.field, v.json)
	}
	return set
}

func custom(fieldID id.ID, operator, valueJSON string) string {
	condition := `{"field":"custom_field","field_id":"` + fieldID.String() + `","operator":"` + operator + `"`
	if valueJSON != "" {
		condition += `,"value":` + valueJSON
	}
	return tree(condition + "}")
}

func TestTaskListsFilterByEveryCustomFieldKind(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		p := w.project("ENG", false)
		set := tasksWithFieldValues(w, p)
		acme, beta := set.customerOptions[0], set.customerOptions[1]
		x, y := set.tagOptions[0], set.tagOptions[1]
		date := func(day string) string { return `{"absolute":"` + day + `"}` }
		owner := listing{scope: access.ScopeAll}
		for _, c := range []struct {
			tree string
			want []string
		}{
			{custom(set.customer, "is", quoted(acme)), []string{"t1", "t5"}},
			{custom(set.customer, "is", quoted(acme, beta)), []string{"t1", "t2", "t5"}},
			{custom(set.customer, "is_not", quoted(acme)), []string{"t2", "t3", "t4"}},
			{custom(set.customer, "is_empty", ""), []string{"t4"}},
			{custom(set.customer, "is_not_empty", ""), []string{"t1", "t2", "t3", "t5"}},
			{custom(set.budget, "less_than", `10`), []string{"t2", "t5"}},
			{custom(set.budget, "greater_than", `5`), []string{"t1", "t3"}},
			{custom(set.budget, "is", `10`), []string{"t1"}},
			{custom(set.budget, "is", `10.0`), []string{"t1"}},
			{custom(set.budget, "is", `2.5`), []string{"t2"}},
			{custom(set.budget, "between", `[0, 10]`), []string{"t1", "t2"}},
			{custom(set.budget, "between", `[10, 0]`), nil},
			{custom(set.budget, "is_empty", ""), []string{"t4"}},
			{custom(set.deadline, "before", date("2026-01-31")), []string{"t1"}},
			{custom(set.deadline, "after", date("2026-01-10")), []string{"t2", "t3"}},
			{custom(set.deadline, "between", `[`+date("2026-01-10")+`,`+date("2026-01-31")+`]`), []string{"t1", "t3"}},
			{custom(set.deadline, "before", `{"instant":1769817600000}`), []string{"t1"}},
			{custom(set.deadline, "after", `{"relative":"today","offset_days":-3650}`), []string{"t1", "t2", "t3"}},
			{custom(set.deadline, "is_empty", ""), []string{"t4", "t5"}},
			{custom(set.notes, "contains", `"WORLD"`), []string{"t1"}},
			{custom(set.notes, "contains", `"o"`), []string{"t1", "t2"}},
			{custom(set.notes, "contains", `"o W"`), []string{"t1"}},
			{custom(set.notes, "contains", `"%"`), nil},
			{custom(set.notes, "is_not_empty", ""), []string{"t1", "t2"}},
			{custom(set.link, "contains", `"example.com/"`), []string{"t1"}},
			{custom(set.signed, "is", `true`), []string{"t1"}},
			{custom(set.signed, "is", `false`), []string{"t2", "t3", "t4", "t5"}},
			{custom(set.tags, "includes_any", quoted(x)), []string{"t1"}},
			{custom(set.tags, "includes_any", quoted(y)), []string{"t1", "t2"}},
			{custom(set.tags, "includes_all", quoted(x, y)), []string{"t1"}},
			{custom(set.tags, "excludes", quoted(x)), []string{"t2", "t3", "t4", "t5"}},
			{custom(set.tags, "is_empty", ""), []string{"t3", "t4", "t5"}},
			// a deleted (or unknown) field has no values
			{custom(id.New(), "is_empty", ""), []string{"t1", "t2", "t3", "t4", "t5"}},
			{custom(id.New(), "is", quoted(acme)), nil},
			{custom(id.New(), "is", `false`), []string{"t1", "t2", "t3", "t4", "t5"}},
			{custom(id.New(), "is", `true`), nil},
			{custom(id.New(), "excludes", quoted(acme)), []string{"t1", "t2", "t3", "t4", "t5"}},
		} {
			want := c.want
			if want == nil {
				want = []string{}
			}
			expect(t, c.tree, w.titles(owner, c.tree), want...)
		}

		// an option removed from its field no longer counts
		options := `[{"id":"` + set.customerOptions[0] + `","name":"Acme","color":"#112233"},` +
			`{"id":"` + set.customerOptions[1] + `","name":"Beta","color":"#112233"}]`
		w.exec("UPDATE task_fields SET options_json = $1 WHERE id = $2", options, set.customer)
		w.exec("UPDATE task_fields SET options_json = $1 WHERE id = $2",
			`[{"id":"`+x+`","name":"x","color":"#112233"}]`, set.tags)
		expect(t, "removed is_empty", w.titles(owner, custom(set.customer, "is_empty", "")), "t3", "t4")
		expect(t, "removed is_not", w.titles(owner, custom(set.customer, "is_not", quoted(set.customerOptions[2]))),
			"t1", "t2", "t3", "t4", "t5")
		expect(t, "removed includes_all", w.titles(owner, custom(set.tags, "includes_all", quoted(x, y))))
		expect(t, "removed tags empty", w.titles(owner, custom(set.tags, "is_empty", "")), "t2", "t3", "t4", "t5")

		// operators and values follow the field's kind
		for _, c := range []struct {
			tree, path, message string
		}{
			{custom(set.budget, "contains", `"1"`), "filter.children[0].operator", "is not supported for this field"},
			{custom(set.customer, "includes_any", quoted(acme)), "filter.children[0].operator", "is not supported for this field"},
			{custom(set.deadline, "before", `3`), "filter.children[0].value", "must be a date value"},
			{custom(set.signed, "is", quoted(acme)), "filter.children[0].value", "must be true or false"},
		} {
			group, err := ParseFilter(value(t, c.tree))
			if err == nil {
				err = ValidateCustomFields(group, w.customFields(CustomFieldIDs(group)))
			}
			if fe := filterErr(t, err); fe.Path != c.path || fe.Message != c.message {
				t.Errorf("%s: %s", c.tree, fe)
			}
		}
	})
}

func TestCustomSortKeysKeepEmptyValuesLastAndBreakTiesByID(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		p := w.project("ENG", false)
		set := tasksWithFieldValues(w, p)
		sorted := func(field id.ID, desc bool) []string {
			return w.list(listing{scope: access.ScopeAll, sortField: &field, desc: desc}, AndGroups(nil))
		}
		for _, c := range []struct {
			field     id.ID
			asc, desc []string
		}{
			{set.budget, []string{"t5", "t2", "t1", "t3", "t4"}, []string{"t3", "t1", "t2", "t5", "t4"}},
			// option order, ties by id
			{set.customer, []string{"t1", "t5", "t2", "t3", "t4"}, []string{"t3", "t2", "t5", "t1", "t4"}},
			{set.deadline, []string{"t1", "t3", "t2", "t4", "t5"}, []string{"t2", "t3", "t1", "t5", "t4"}},
			{set.notes, []string{"t1", "t2", "t3", "t4", "t5"}, []string{"t2", "t1", "t5", "t4", "t3"}},
			{set.link, []string{"t1", "t2", "t3", "t4", "t5"}, []string{"t1", "t5", "t4", "t3", "t2"}},
			// unchecked first ascending, checked first descending
			{set.signed, []string{"t2", "t3", "t4", "t5", "t1"}, []string{"t1", "t5", "t4", "t3", "t2"}},
			// the first chosen option in the field's order
			{set.tags, []string{"t1", "t2", "t3", "t4", "t5"}, []string{"t2", "t1", "t5", "t4", "t3"}},
			// a deleted field: every task is empty, so the id order
			{id.New(), []string{"t1", "t2", "t3", "t4", "t5"}, []string{"t5", "t4", "t3", "t2", "t1"}},
		} {
			expect(t, "asc "+c.field.String(), sorted(c.field, false), c.asc...)
			expect(t, "desc "+c.field.String(), sorted(c.field, true), c.desc...)
		}
		// The key types the cursor code decodes.
		for kind, want := range map[TaskFieldKind]SortKeyType{KindNumber: SortKeyReal, KindDate: SortKeyText,
			KindText: SortKeyText, KindURL: SortKeyText, KindSelect: SortKeyInteger, KindMultiSelect: SortKeyInteger,
			KindCheckbox: SortKeyInteger, KindTimeTracking: SortKeyInteger} {
			if got := CustomSortKeyType(&CustomFieldSpec{Kind: kind}); got != want {
				t.Errorf("%s: %v", kind, got)
			}
		}
		if CustomSortKeyType(nil) != SortKeyInteger {
			t.Error("deleted field")
		}
		// the keys themselves, as the cursor reads them back
		query := db.NewSqlBuilder("SELECT ")
		spec := w.customFields([]id.ID{set.budget})[set.budget]
		PushCustomSortKey(query, set.budget, &spec, database.Backend())
		query.Push(" FROM tasks WHERE tasks.id = ").PushBind(set.tasks[1])
		var key float64
		if err := database.Pool().QueryRowContext(context.Background(), query.SQL(), query.Args()...).Scan(&key); err != nil || key != 2.5 {
			t.Fatal(key, err)
		}
	})
}

// custom_field_filters_and_sorting_skip_private_projects_the_reader_does_not_see
func TestCustomFieldFiltersSkipPrivateProjectsTheReaderDoesNotSee(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		p, secret := w.project("ENG", false), w.project("SEC", true)
		set := tasksWithFieldValues(w, p)
		hidden := w.task(secret, taskSpec{title: "hidden"})
		w.setValue(hidden, set.customer, `"`+set.customerOptions[0]+`"`)
		w.setValue(hidden, set.budget, `-5`)
		member := w.member("fields-reader@example.com", "member")
		filter, _ := ParseFilter(value(t, custom(set.customer, "is", quoted(set.customerOptions[0]))))
		expect(t, "owner", w.list(listing{scope: access.ScopeAll, sortField: &set.budget}, filter), "hidden", "t5", "t1")
		expect(t, "member", w.list(listing{actor: member, scope: access.ScopeMember(member), sortField: &set.budget}, filter), "t5", "t1")
	})
}
