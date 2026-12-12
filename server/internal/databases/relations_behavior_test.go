package databases

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// The tests of relation and rollup properties (spec 11), on the store.

// rlJSON is v as a client reads it: encoded, then decoded with jsonx (numbers keep their text, so 3 and 3.0
// stay apart).
func rlJSON(t *testing.T, v any) any {
	t.Helper()
	return decodeJSON(t, encodeJSON(t, v))
}

// rlWant fails unless got encodes as the JSON text want (keys in any order).
func rlWant(t *testing.T, got any, want string, what string) {
	t.Helper()
	if g, w := encodeJSON(t, got), encodeJSON(t, decodeJSON(t, want)); g != w {
		t.Fatalf("%s:\n got %s\nwant %s", what, g, w)
	}
}

// rlIDs is the JSON array of ids.
func rlIDs(ids ...id.ID) string {
	text := "["
	for i, page := range ids {
		if i > 0 {
			text += ","
		}
		text += `"` + page.String() + `"`
	}
	return text + "]"
}

// rlDatabase is a new database page with the starter schema (Name, Tags, a table view).
func (f *fixture) rlDatabase(t *testing.T, title string) id.ID {
	t.Helper()
	page, _, _, _ := f.databasePage(t, title)
	return page
}

func (f *fixture) rlAddPropertyErr(t *testing.T, actor, database id.ID, name string, kind PropertyType,
	config string) (map[string]any, error) {
	t.Helper()
	input := NewProperty{Name: &name, Type: kind}
	if config != "" {
		input.Config = []byte(config)
	}
	property, err := f.store.CreateProperty(context.Background(), f.workspace, database, actor, input, "req",
		timestamp.Now())
	if err != nil {
		return nil, err
	}
	return rlJSON(t, property).(map[string]any), nil
}

// rlAddProperty creates a property as actor and returns it as JSON.
func (f *fixture) rlAddProperty(t *testing.T, actor, database id.ID, name string, kind PropertyType,
	config string) map[string]any {
	t.Helper()
	property, err := f.rlAddPropertyErr(t, actor, database, name, kind, config)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return property
}

func rlRelationConfig(target id.ID, twoWay bool) string {
	return fmt.Sprintf(`{"database_id":%q,"limit":"none","two_way":%t}`, target.String(), twoWay)
}

// rlRelate adds a relation from database to target as the owner.
func (f *fixture) rlRelate(t *testing.T, database id.ID, name string, target id.ID, twoWay bool) map[string]any {
	t.Helper()
	return f.rlAddProperty(t, f.owner, database, name, TypeRelation, rlRelationConfig(target, twoWay))
}

func rlID(t *testing.T, value any) id.ID {
	t.Helper()
	text, _ := value.(string)
	if m, ok := value.(map[string]any); ok {
		text, _ = m["id"].(string)
	}
	parsed, err := id.Parse(text)
	if err != nil {
		t.Fatalf("no id in %v", value)
	}
	return parsed
}

// rlValues is a JSON object of property id → raw value as RawValues.
func rlValues(t *testing.T, values string) []RawValue {
	t.Helper()
	if values == "" {
		return nil
	}
	var out []RawValue
	for key, value := range decodeJSON(t, values).(map[string]any) {
		out = append(out, RawValue{PropertyID: rlID(t, key), Value: value})
	}
	return out
}

// rlRow creates a row as actor with values (a JSON object by property id, or "").
func (f *fixture) rlRow(t *testing.T, actor, database id.ID, title, values string) id.ID {
	t.Helper()
	row, err := f.store.CreateRow(context.Background(), f.workspace, database, actor,
		NewRow{Title: title, Values: rlValues(t, values)}, "req", timestamp.Now())
	if err != nil {
		t.Fatalf("%s: %v", title, err)
	}
	return row.ID
}

// rlSet writes values (a JSON object by property id) of a row as actor.
func (f *fixture) rlSet(t *testing.T, actor, database, row id.ID, values string) error {
	t.Helper()
	_, err := f.store.UpdateValues(context.Background(), f.workspace, database, row, actor, rlValues(t, values), "req",
		timestamp.Now())
	return err
}

// rlLink sets a relation cell as the owner.
func (f *fixture) rlLink(t *testing.T, database, row, property id.ID, pages ...id.ID) {
	t.Helper()
	if err := f.rlSet(t, f.owner, database, row, `{"`+property.String()+`":`+rlIDs(pages...)+`}`); err != nil {
		t.Fatalf("link: %v", err)
	}
}

// rlGet is the database as actor reads it, as JSON.
func (f *fixture) rlGet(t *testing.T, actor, database id.ID) map[string]any {
	t.Helper()
	detail, err := getWithRows(context.Background(), f.store, f.workspace, database, actor, nil)
	if err != nil {
		t.Fatal(err)
	}
	return rlJSON(t, detail).(map[string]any)
}

func rlRowOf(t *testing.T, detail map[string]any, row id.ID) map[string]any {
	t.Helper()
	for _, item := range detail["rows"].([]any) {
		if item.(map[string]any)["id"] == row.String() {
			return item.(map[string]any)
		}
	}
	t.Fatalf("no row %s", row)
	return nil
}

// rlValue is a row's value of a property; nil when empty.
func rlValue(t *testing.T, detail map[string]any, row, property id.ID) any {
	t.Helper()
	values, _ := rlRowOf(t, detail, row)["values"].(map[string]any)
	return values[property.String()]
}

func rlProperty(t *testing.T, detail map[string]any, name string) map[string]any {
	t.Helper()
	for _, item := range detail["properties"].([]any) {
		if item.(map[string]any)["name"] == name {
			return item.(map[string]any)
		}
	}
	t.Fatalf("no property %q", name)
	return nil
}

func rlRelated(detail map[string]any, page id.ID) map[string]any {
	related, _ := detail["related_pages"].(map[string]any)
	item, _ := related[page.String()].(map[string]any)
	return item
}

func rlField(t *testing.T, err error, want string) {
	t.Helper()
	if got := invalidField(err); got != want {
		t.Fatalf("error %v: field %q, want %q", err, got, want)
	}
}

// rlPair: Tasks (t1, t2) relate to Projects (p1, p2) through a two-way pair "Project" (a) / "Tasks" (b).
type rlPair struct {
	tasks, projects, a, b, t1, t2, p1, p2 id.ID
}

func (f *fixture) rlPair(t *testing.T) rlPair {
	t.Helper()
	var p rlPair
	p.tasks = f.rlDatabase(t, "Tasks")
	p.projects = f.rlDatabase(t, "Projects")
	a := f.rlRelate(t, p.tasks, "Project", p.projects, true)
	p.a = rlID(t, a)
	p.b = rlID(t, a["config"].(map[string]any)["synced_property_id"])
	p.t1 = f.rlRow(t, f.owner, p.tasks, "Write", "")
	p.t2 = f.rlRow(t, f.owner, p.tasks, "Ship", "")
	p.p1 = f.rlRow(t, f.owner, p.projects, "Apollo", "")
	p.p2 = f.rlRow(t, f.owner, p.projects, "Gemini", "")
	return p
}

// rlAuditActions is the audit actions recorded on database, oldest first.
func (f *fixture) rlAuditActions(t *testing.T, database id.ID) []string {
	t.Helper()
	rows, err := f.db.Pool().QueryContext(context.Background(), "SELECT action FROM audit_events WHERE "+
		"workspace_id = $1 AND resource_type = 'database' AND resource_id = $2 ORDER BY occurred_at, id",
		f.workspace, database)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var action string
		if err := rows.Scan(&action); err != nil {
			t.Fatal(err)
		}
		out = append(out, action)
	}
	return out
}

func (f *fixture) rlCount(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := f.db.Pool().QueryRowContext(context.Background(), query, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// rlTrash trashes a row page as the page trash does (TrashRows writes the same columns).
func (f *fixture) rlTrash(t *testing.T, database, row id.ID) {
	t.Helper()
	if err := f.store.TrashRows(context.Background(), f.workspace, database, f.owner, []id.ID{row}, "req",
		timestamp.Now()); err != nil {
		t.Fatal(err)
	}
}

// rlRestore brings a trashed page back, as the page restore leaves it.
func (f *fixture) rlRestore(t *testing.T, page id.ID) {
	t.Helper()
	f.exec(t, "UPDATE pages SET deleted_at = NULL, trashed_with = NULL, version = version + 1 WHERE id = $1", page)
}

// rlPurge deletes a page forever, as the trash's permanent delete does (rows referencing it cascade).
func (f *fixture) rlPurge(t *testing.T, database, page id.ID) {
	t.Helper()
	f.rlTrash(t, database, page)
	f.exec(t, "DELETE FROM pages WHERE id = $1", page)
}

func TestATwoWayRelationReadsAndWritesFromBothSides(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		p := f.rlPair(t)

		projects := f.rlGet(t, f.owner, p.projects)
		synced := rlProperty(t, projects, "Tasks")
		if rlID(t, synced) != p.b {
			t.Fatalf("synced %v, want %s", synced, p.b)
		}
		rlWant(t, synced["type"], `"relation"`, "synced type")
		rlWant(t, synced["config"], fmt.Sprintf(`{"database_id":%q,"limit":"none","synced_property_id":%q,`+
			`"primary":false}`, p.tasks.String(), p.a.String()), "the synced property points back")

		f.rlLink(t, p.tasks, p.t1, p.a, p.p2, p.p1)
		f.rlLink(t, p.tasks, p.t2, p.a, p.p1)
		tasks := f.rlGet(t, f.owner, p.tasks)
		rlWant(t, rlValue(t, tasks, p.t1, p.a), rlIDs(p.p2, p.p1), "cell order")
		rlWant(t, rlValue(t, tasks, p.t2, p.a), rlIDs(p.p1), "t2")
		rlWant(t, rlRelated(tasks, p.p1)["title"], `"Apollo"`, "related title")
		rlWant(t, rlRelated(tasks, p.p2)["database_id"], `"`+p.projects.String()+`"`, "related database")

		projects = f.rlGet(t, f.owner, p.projects)
		rlWant(t, rlValue(t, projects, p.p1, p.b), rlIDs(p.t1, p.t2), "p1")
		rlWant(t, rlValue(t, projects, p.p2, p.b), rlIDs(p.t1), "p2")
		rlWant(t, rlRelated(projects, p.t2)["title"], `"Ship"`, "related title")

		// A write on the synced side changes the same links.
		f.rlLink(t, p.projects, p.p2, p.b, p.t2)
		tasks = f.rlGet(t, f.owner, p.tasks)
		rlWant(t, rlValue(t, tasks, p.t1, p.a), rlIDs(p.p1), "t1 after the synced write")
		rlWant(t, rlValue(t, tasks, p.t2, p.a), rlIDs(p.p1, p.p2), "t2 after the synced write")

		relatedChanged := func(actions []string) int {
			count := 0
			for _, action := range actions {
				if action == "database.related_changed" {
					count++
				}
			}
			return count
		}
		if got := relatedChanged(f.rlAuditActions(t, p.projects)); got != 2 {
			t.Fatalf("each value write in Tasks tells Projects: %d", got)
		}
		if got := relatedChanged(f.rlAuditActions(t, p.tasks)); got != 1 {
			t.Fatalf("related_changed on Tasks: %d", got)
		}
	})
}

func TestDeletingThePrimaryHandsItsLinksToTheSyncedProperty(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		p := f.rlPair(t)
		f.rlLink(t, p.tasks, p.t1, p.a, p.p1, p.p2)
		f.rlLink(t, p.tasks, p.t2, p.a, p.p1)

		if err := f.store.DeleteProperty(context.Background(), f.workspace, p.tasks, p.a, f.owner, "req",
			timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		tasks := f.rlGet(t, f.owner, p.tasks)
		for _, property := range tasks["properties"].([]any) {
			if property.(map[string]any)["id"] == p.a.String() {
				t.Fatal("the deleted property stays")
			}
		}
		projects := f.rlGet(t, f.owner, p.projects)
		rlWant(t, rlProperty(t, projects, "Tasks")["config"], fmt.Sprintf(`{"database_id":%q,"limit":"none",`+
			`"synced_property_id":null,"primary":true}`, p.tasks.String()), "the new primary")
		rlWant(t, rlValue(t, projects, p.p1, p.b), rlIDs(p.t1, p.t2), "p1")
		rlWant(t, rlValue(t, projects, p.p2, p.b), rlIDs(p.t1), "p2")

		// The new primary takes writes alone.
		f.rlLink(t, p.projects, p.p2, p.b, p.t2, p.t1)
		projects = f.rlGet(t, f.owner, p.projects)
		rlWant(t, rlValue(t, projects, p.p2, p.b), rlIDs(p.t2, p.t1), "p2 after the write")
	})
}

func TestTurningTwoWayOffDeletesTheSyncedPropertyAndKeepsTheLinks(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		p := f.rlPair(t)
		f.rlLink(t, p.tasks, p.t1, p.a, p.p1)

		if _, err := f.store.UpdateProperty(context.Background(), f.workspace, p.tasks, p.a, f.owner,
			PropertyChanges{Config: []byte(rlRelationConfig(p.projects, false))}, "req", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		projects := f.rlGet(t, f.owner, p.projects)
		var names []string
		for _, property := range projects["properties"].([]any) {
			names = append(names, property.(map[string]any)["name"].(string))
		}
		rlWant(t, names, `["Name","Tags"]`, "Projects properties")
		tasks := f.rlGet(t, f.owner, p.tasks)
		rlWant(t, rlValue(t, tasks, p.t1, p.a), rlIDs(p.p1), "t1")
		rlWant(t, rlProperty(t, tasks, "Project")["config"].(map[string]any)["synced_property_id"], `null`,
			"synced_property_id")
	})
}

func TestATwoWaySelfRelationGivesBlockedByAndBlocking(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		issues := f.rlDatabase(t, "Issues")
		created := f.rlRelate(t, issues, "Blocked by", issues, true)
		blocking := rlID(t, created["config"].(map[string]any)["synced_property_id"])
		blockedBy := rlID(t, created)
		name := "Blocking"
		if _, err := f.store.UpdateProperty(context.Background(), f.workspace, issues, blocking, f.owner,
			PropertyChanges{Name: &name}, "req", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		first := f.rlRow(t, f.owner, issues, "Design", "")
		second := f.rlRow(t, f.owner, issues, "Build", "")
		f.rlLink(t, issues, second, blockedBy, first)

		detail := f.rlGet(t, f.owner, issues)
		if rlID(t, rlProperty(t, detail, "Blocking")) != blocking {
			t.Fatal("both properties live in the one database")
		}
		rlWant(t, rlValue(t, detail, second, blockedBy), rlIDs(first), "second blocked by")
		rlWant(t, rlValue(t, detail, first, blocking), rlIDs(second), "first blocking")
		rlWant(t, rlValue(t, detail, first, blockedBy), `null`, "first blocked by")
		rlWant(t, rlValue(t, detail, second, blocking), `null`, "second blocking")
	})
}

func TestTrashedPagesLeaveValuesAndRollupsUntilRestoredAndPurgedPagesLoseTheirLinks(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		p := f.rlPair(t)
		name := rlID(t, rlProperty(t, f.rlGet(t, f.owner, p.projects), "Name"))
		count := rlID(t, f.rlAddProperty(t, f.owner, p.tasks, "Count", TypeRollup, fmt.Sprintf(
			`{"relation_property_id":%q,"target_property_id":%q,"function":"count_all"}`, p.a.String(),
			name.String())))
		f.rlLink(t, p.tasks, p.t1, p.a, p.p1, p.p2)

		f.rlTrash(t, p.projects, p.p1)
		tasks := f.rlGet(t, f.owner, p.tasks)
		rlWant(t, rlValue(t, tasks, p.t1, p.a), rlIDs(p.p2), "trashed p1")
		rlWant(t, rlValue(t, tasks, p.t1, count), `1`, "count with p1 trashed")
		if rlRelated(tasks, p.p1) != nil {
			t.Fatal("a trashed page is not a related page")
		}

		f.rlRestore(t, p.p1)
		tasks = f.rlGet(t, f.owner, p.tasks)
		rlWant(t, rlValue(t, tasks, p.t1, p.a), rlIDs(p.p1, p.p2), "restored p1")
		rlWant(t, rlValue(t, tasks, p.t1, count), `2`, "count with p1 restored")

		f.rlPurge(t, p.projects, p.p2)
		tasks = f.rlGet(t, f.owner, p.tasks)
		rlWant(t, rlValue(t, tasks, p.t1, p.a), rlIDs(p.p1), "purged p2")
		if stored := f.rlCount(t, "SELECT COUNT(*) FROM page_relations WHERE page_id = $1 OR related_page_id = $2",
			p.p2, p.p2); stored != 0 {
			t.Fatalf("a page deleted forever takes its links along: %d", stored)
		}

		// A trashed row keeps its own links too.
		f.rlTrash(t, p.tasks, p.t1)
		projects := f.rlGet(t, f.owner, p.projects)
		rlWant(t, rlValue(t, projects, p.p1, p.b), `null`, "p1 with t1 trashed")
		f.rlRestore(t, p.t1)
		projects = f.rlGet(t, f.owner, p.projects)
		rlWant(t, rlValue(t, projects, p.p1, p.b), rlIDs(p.t1), "p1 with t1 restored")
	})
}

// rlPrivateDatabase is a database page that only member can see (a private page of its own).
func (f *fixture) rlPrivateDatabase(t *testing.T, owner id.ID, title string) id.ID {
	t.Helper()
	page := f.rlDatabase(t, title)
	f.exec(t, "UPDATE pages SET teamspace_id = NULL, owner_id = $1, creator_id = $2, updated_by = $3 WHERE id = $4",
		owner, owner, owner, page)
	return page
}

func TestARelationNeedsReadAccessAndTwoWayAnUnlockedTarget(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		tasks := f.rlDatabase(t, "Tasks")
		diary := f.rlPrivateDatabase(t, f.member, "Diary")
		for _, twoWay := range []bool{false, true} {
			_, err := f.rlAddPropertyErr(t, f.owner, tasks, "Diary", TypeRelation, rlRelationConfig(diary, twoWay))
			rlField(t, err, "config.database_id")
		}

		archive := f.rlDatabase(t, "Archive")
		f.exec(t, "UPDATE pages SET locked_at = $1, locked_by = $2 WHERE id = $3", timestamp.Now(), f.owner, archive)
		_, err := f.rlAddPropertyErr(t, f.owner, tasks, "Archive", TypeRelation, rlRelationConfig(archive, true))
		if !errors.Is(err, ErrLocked) {
			t.Fatalf("two-way adds a property to the locked target: %v", err)
		}
		f.http(t, f.owner).must(423, "POST", "databases/"+tasks.String()+"/properties",
			`{"name":"Archive","type":"relation","config":`+rlRelationConfig(archive, true)+`}`)
		oneWay := f.rlRelate(t, tasks, "Archive", archive, false)
		rlWant(t, oneWay["config"].(map[string]any)["synced_property_id"], `null`, "one-way")
		if got := len(f.rlGet(t, f.owner, archive)["properties"].([]any)); got != 2 {
			t.Fatalf("a one-way relation leaves the target alone: %d properties", got)
		}
	})
}

func TestLinksToPagesTheReaderCannotReadAreHiddenKeptAndLeftOutOfRollups(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		tasks := f.rlDatabase(t, "Tasks")
		task := f.rlRow(t, f.owner, tasks, "Shared task", "")
		diary := f.rlPrivateDatabase(t, f.member, "Diary")
		points := rlID(t, f.rlAddProperty(t, f.member, diary, "Points", TypeNumber, ""))
		entry := f.rlRow(t, f.member, diary, "Private entry", `{"`+points.String()+`":5}`)
		relation := rlID(t, f.rlAddProperty(t, f.member, tasks, "Entries", TypeRelation,
			rlRelationConfig(diary, false)))
		sum := rlID(t, f.rlAddProperty(t, f.member, tasks, "Points", TypeRollup, fmt.Sprintf(
			`{"relation_property_id":%q,"target_property_id":%q,"function":"sum"}`, relation.String(),
			points.String())))
		cell := func(pages string) string { return `{"` + relation.String() + `":` + pages + `}` }
		if err := f.rlSet(t, f.member, tasks, task, cell(rlIDs(entry))); err != nil {
			t.Fatal(err)
		}

		mine := f.rlGet(t, f.member, tasks)
		rlWant(t, rlValue(t, mine, task, relation), rlIDs(entry), "member's cell")
		rlWant(t, rlValue(t, mine, task, sum), `5.0`, "member's sum")
		if _, ok := rlRowOf(t, mine, task)["hidden_links"]; ok {
			t.Fatal("the member sees every link")
		}

		theirs := f.rlGet(t, f.owner, tasks)
		rlWant(t, rlValue(t, theirs, task, relation), `null`, "owner's cell")
		rlWant(t, rlRowOf(t, theirs, task)["hidden_links"], `{"`+relation.String()+`":1}`, "hidden_links")
		if rlRelated(theirs, entry) != nil {
			t.Fatal("the private page is not a related page")
		}
		rlWant(t, rlValue(t, theirs, task, sum), `0.0`, "hidden pages do not count")

		// The owner can neither link the private page nor drop it by writing the cell.
		rlField(t, f.rlSet(t, f.owner, tasks, task, cell(rlIDs(entry))), "values."+relation.String())
		other := f.rlRow(t, f.owner, tasks, "Unrelated", "")
		if err := f.rlSet(t, f.owner, tasks, task, cell(rlIDs(other))); invalidField(err) == "" {
			t.Fatalf("a row of another database: %v", err)
		}
		if err := f.rlSet(t, f.owner, tasks, task, cell(`[]`)); err != nil {
			t.Fatal(err)
		}
		mine = f.rlGet(t, f.member, tasks)
		rlWant(t, rlValue(t, mine, task, relation), rlIDs(entry), "the hidden link stays")
	})
}

func TestACellHolds100LinksAndTheReverseSideRefusesWritesBeyond(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		p := f.rlPair(t)
		var rows []id.ID
		for n := range 101 {
			rows = append(rows, f.rlRow(t, f.owner, p.tasks, fmt.Sprintf("Task %d", n),
				`{"`+p.a.String()+`":`+rlIDs(p.p1)+`}`))
		}
		projects := f.rlGet(t, f.owner, p.projects)
		if got := len(rlValue(t, projects, p.p1, p.b).([]any)); got != 101 {
			t.Fatalf("the reverse side shows every link: %d", got)
		}
		cell := func(pages ...id.ID) string { return `{"` + p.b.String() + `":` + rlIDs(pages...) + `}` }
		rlField(t, f.rlSet(t, f.owner, p.projects, p.p1, cell(rows[0])), "values."+p.b.String()+".too_many_links")
		rlField(t, f.rlSet(t, f.owner, p.projects, p.p2, cell(rows...)), "values."+p.b.String())
		projects = f.rlGet(t, f.owner, p.projects)
		if got := len(rlValue(t, projects, p.p1, p.b).([]any)); got != 101 {
			t.Fatalf("p1 links: %d", got)
		}
		rlWant(t, rlValue(t, projects, p.p2, p.b), `null`, "p2")
	})
}

func TestRollupsComputeNumbersDatesCheckboxesAndListsAndEmptyCells(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		orders := f.rlDatabase(t, "Orders")
		items := f.rlDatabase(t, "Items")
		add := func(name string, kind PropertyType) id.ID {
			return rlID(t, f.rlAddProperty(t, f.owner, items, name, kind, ""))
		}
		points, when, done, label := add("Points", TypeNumber), add("When", TypeDate), add("Done", TypeCheckbox),
			add("Label", TypeText)
		item := func(title, values string) id.ID {
			for from, to := range map[string]id.ID{"$points": points, "$when": when, "$done": done, "$label": label} {
				values = strings.ReplaceAll(values, from, to.String())
			}
			return f.rlRow(t, f.owner, items, title, values)
		}
		first := item("First", `{"$points":2,"$when":{"start":"2026-11-01","end":null},"$done":true,"$label":"a"}`)
		second := item("Second", `{"$points":4,"$when":{"start":"2026-11-05","end":"2026-11-07"},"$label":"b"}`)
		third := item("Third", `{"$done":true,"$label":"a"}`)
		relation := rlID(t, f.rlRelate(t, orders, "Items", items, false))
		full := f.rlRow(t, f.owner, orders, "Full", "")
		empty := f.rlRow(t, f.owner, orders, "Empty", "")
		f.rlLink(t, orders, full, relation, first, second, third)

		cases := []struct {
			function    string
			target      id.ID
			full, empty string
		}{
			{"sum", points, `6.0`, `0.0`},
			{"average", points, `3.0`, `null`},
			{"median", points, `3.0`, `null`},
			{"min", points, `2.0`, `null`},
			{"max", points, `4.0`, `null`},
			{"range", points, `2.0`, `null`},
			{"count_all", points, `3`, `0`},
			{"count_values", points, `2`, `0`},
			{"count_unique", label, `2`, `0`},
			{"count_empty", points, `1`, `0`},
			{"count_not_empty", points, `2`, `0`},
			{"percent_empty", points, `0.3333333333333333`, `0.0`},
			{"percent_not_empty", points, `0.6666666666666666`, `0.0`},
			{"earliest_date", when, `{"start":"2026-11-01","end":null}`, `null`},
			{"latest_date", when, `{"start":"2026-11-07","end":null}`, `null`},
			{"date_range", when, `{"start":"2026-11-01","end":"2026-11-07"}`, `null`},
			{"checked", done, `2`, `0`},
			{"unchecked", done, `1`, `0`},
			{"percent_checked", done, `0.6666666666666666`, `0.0`},
			{"percent_unchecked", done, `0.3333333333333333`, `0.0`},
			{"show_original", label, `["a","b","a"]`, `null`},
			{"show_unique", label, `["a","b"]`, `null`},
		}
		rollups := make([]id.ID, len(cases))
		for i, c := range cases {
			rollups[i] = rlID(t, f.rlAddProperty(t, f.owner, orders, c.function, TypeRollup, fmt.Sprintf(
				`{"relation_property_id":%q,"target_property_id":%q,"function":%q}`, relation.String(),
				c.target.String(), c.function)))
		}
		detail := f.rlGet(t, f.owner, orders)
		for i, c := range cases {
			rlWant(t, rlValue(t, detail, full, rollups[i]), c.full, c.function+" full")
			rlWant(t, rlValue(t, detail, empty, rollups[i]), c.empty, c.function+" empty")
		}

		// A rollup over a rollup works one level deep; a deeper chain is refused.
		lists := f.rlDatabase(t, "Lists")
		toOrders := rlID(t, f.rlRelate(t, lists, "Orders", orders, false))
		nested := rlID(t, f.rlAddProperty(t, f.owner, lists, "Sums", TypeRollup, fmt.Sprintf(
			`{"relation_property_id":%q,"target_property_id":%q,"function":"sum"}`, toOrders.String(),
			rollups[0].String())))
		list := f.rlRow(t, f.owner, lists, "Both orders", "")
		f.rlLink(t, lists, list, toOrders, full, empty)
		rlWant(t, rlValue(t, f.rlGet(t, f.owner, lists), list, nested), `6.0`, "nested rollup")
		shelves := f.rlDatabase(t, "Shelves")
		toLists := rlID(t, f.rlRelate(t, shelves, "Lists", lists, false))
		_, err := f.rlAddPropertyErr(t, f.owner, shelves, "Deep", TypeRollup, fmt.Sprintf(
			`{"relation_property_id":%q,"target_property_id":%q,"function":"sum"}`, toLists.String(),
			nested.String()))
		if invalidField(err) == "" {
			t.Fatalf("a rollup two levels deep: %v", err)
		}
	})
}

func TestATemplateKeepsItsLinksAndGivesThemToNewRows(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		p := f.rlPair(t)
		f.rlLink(t, p.tasks, p.t1, p.a, p.p1)
		template, err := f.store.CreateTemplate(ctx, f.workspace, p.tasks, f.owner,
			NewTemplate{Name: "Like Write", From: &p.t1}, "req", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		tasks := f.rlGet(t, f.owner, p.tasks)
		var kept map[string]any
		for _, item := range tasks["templates"].([]any) {
			if item.(map[string]any)["id"] == template.ID.String() {
				kept = item.(map[string]any)
			}
		}
		rlWant(t, kept["values"].(map[string]any)[p.a.String()], rlIDs(p.p1), "the template's links")

		made, err := f.store.CreateRowFromTemplate(ctx, f.workspace, p.tasks, f.owner, NewRow{Title: "Made"},
			template.ID, nil, "req", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		tasks = f.rlGet(t, f.owner, p.tasks)
		rlWant(t, rlValue(t, tasks, made.ID, p.a), rlIDs(p.p1), "the new row's links")
		projects := f.rlGet(t, f.owner, p.projects)
		rlWant(t, rlValue(t, projects, p.p1, p.b), rlIDs(p.t1, made.ID), "the reverse cell leaves the template out")
	})
}

// rlDuplicate copies a database page and its rows as the page duplicate does: new pages under the copy, then
// CopyDatabaseData. It returns the copy's id.
func (f *fixture) rlDuplicate(t *testing.T, database id.ID, rows ...id.ID) id.ID {
	t.Helper()
	ctx := context.Background()
	now := timestamp.Now()
	tx, err := f.db.ImmediateTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	copies := map[id.ID]id.ID{database: id.New()}
	for _, row := range rows {
		copies[row] = id.New()
	}
	// The database copy goes first: a row's parent must exist when the row is inserted.
	for _, original := range append([]id.ID{database}, rows...) {
		copy := copies[original]
		var parent *id.ID
		if original != database {
			parent = &[]id.ID{copies[database]}[0]
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, title, "+
			"content_json, content_text, position, creator_id, updated_by, version, created_at, updated_at, full_width, "+
			"kind) SELECT $1, workspace_id, $2, teamspace_id, title, content_json, content_text, position, creator_id, "+
			"updated_by, 0, $3, $4, full_width, kind FROM pages WHERE id = $5", copy, parent, now, now,
			original); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := CopyDatabaseData(ctx, tx, f.workspace, []id.ID{database}, copies, nil, nil, f.owner, now); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return copies[database]
}

func TestADuplicatedDatabaseKeepsTargetsAndLinksButTurnsOneWay(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		p := f.rlPair(t)
		f.rlLink(t, p.tasks, p.t1, p.a, p.p1, p.p2)

		copy := f.rlGet(t, f.owner, f.rlDuplicate(t, p.tasks, p.t1, p.t2))
		relation := rlProperty(t, copy, "Project")
		if rlID(t, relation) == p.a {
			t.Fatal("the copy keeps the property id")
		}
		rlWant(t, relation["config"], fmt.Sprintf(`{"database_id":%q,"limit":"none","synced_property_id":null,`+
			`"primary":true}`, p.projects.String()), "the copied relation")
		var copied map[string]any
		for _, row := range copy["rows"].([]any) {
			if row.(map[string]any)["title"] == "Write" {
				copied = row.(map[string]any)
			}
		}
		rlWant(t, copied["values"].(map[string]any)[relation["id"].(string)], rlIDs(p.p1, p.p2), "copied links")

		projects := f.rlGet(t, f.owner, p.projects)
		if got := len(projects["properties"].([]any)); got != 3 {
			t.Fatalf("no second synced property: %d properties", got)
		}
		rlWant(t, rlValue(t, projects, p.p1, p.b), rlIDs(p.t1), "the reverse side")
	})
}

func TestATypeChangeToARelationIsRefusedAndFromOneClearsTheLinks(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		p := f.rlPair(t)
		f.rlLink(t, p.tasks, p.t1, p.a, p.p1)
		notes := rlID(t, f.rlAddProperty(t, f.owner, p.tasks, "Notes", TypeText, ""))
		relationType, textType := TypeRelation, TypeText
		_, err := f.store.UpdateProperty(ctx, f.workspace, p.tasks, notes, f.owner, PropertyChanges{
			Type: &relationType, Config: []byte(`{"database_id":"` + p.projects.String() + `"}`)}, "req",
			timestamp.Now())
		rlField(t, err, "type")

		if _, err := f.store.UpdateProperty(ctx, f.workspace, p.tasks, p.a, f.owner, PropertyChanges{Type: &textType},
			"req", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		tasks := f.rlGet(t, f.owner, p.tasks)
		rlWant(t, rlValue(t, tasks, p.t1, p.a), `null`, "the former relation cell")
		projects := f.rlGet(t, f.owner, p.projects)
		rlWant(t, rlProperty(t, projects, "Tasks")["config"], fmt.Sprintf(`{"database_id":%q,"limit":"none",`+
			`"synced_property_id":null,"primary":true}`, p.tasks.String()), "the synced property becomes one-way")
		rlWant(t, rlValue(t, projects, p.p1, p.b), `null`, "p1")
	})
}

// rlMoveOut moves a row to the top level as the page move does: the new parent, then CarryRowValues.
func (f *fixture) rlMoveOut(t *testing.T, database, row id.ID) {
	t.Helper()
	ctx := context.Background()
	now := timestamp.Now()
	tx, err := f.db.ImmediateTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE pages SET parent_id = NULL, version = version + 1 WHERE id = $1",
		row); err != nil {
		t.Fatal(err)
	}
	if _, err := CarryRowValues(ctx, tx, f.workspace, row, &database, nil, f.owner, "req", now); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestARowMovedOutOfItsDatabaseLosesItsLinksOnBothSides(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		p := f.rlPair(t)
		f.rlLink(t, p.tasks, p.t1, p.a, p.p1)
		f.rlLink(t, p.tasks, p.t2, p.a, p.p1, p.p2)

		f.rlMoveOut(t, p.tasks, p.t1)
		f.rlMoveOut(t, p.projects, p.p2)
		tasks := f.rlGet(t, f.owner, p.tasks)
		rlWant(t, rlValue(t, tasks, p.t2, p.a), rlIDs(p.p1), "t2")
		projects := f.rlGet(t, f.owner, p.projects)
		rlWant(t, rlValue(t, projects, p.p1, p.b), rlIDs(p.t2), "p1")
		if stored := f.rlCount(t, "SELECT COUNT(*) FROM page_relations WHERE page_id IN ($1, $2) OR "+
			"related_page_id IN ($3, $4)", p.t1, p.p2, p.t1, p.p2); stored != 0 {
			t.Fatalf("links of moved rows: %d", stored)
		}
	})
}

// Rollups read only the target rows that the read's rows link to (at most linkedLoad, by id in batches): one row
// and a full query give the same values, with the targets' own formulas computed.
func TestRollupsOfOneRowAndOfAQueryReadTheLinkedRows(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		orders, items := f.rlDatabase(t, "Orders"), f.rlDatabase(t, "Items")
		value := rlID(t, f.rlAddProperty(t, f.owner, items, "Value", TypeNumber, ""))
		double := rlID(t, f.rlAddProperty(t, f.owner, items, "Double", TypeFormula, `{"expression":"prop(\"Value\") * 2"}`))
		targets := benchSeedRows(t, f, items, 6*MaxLinks, func(i int) map[string]string {
			return map[string]string{value.String(): fmt.Sprint(i)}
		})
		link := rlID(t, f.rlRelate(t, orders, "Items", items, false))
		rollup := func(name, target, function string) id.ID {
			return rlID(t, f.rlAddProperty(t, f.owner, orders, name, TypeRollup, fmt.Sprintf(
				`{"relation_property_id":%q,"target_property_id":%q,"function":%q}`, link, target, function)))
		}
		sum, count := rollup("Sum", double.String(), "sum"), rollup("Count", value.String(), "count_all")
		rows := make([]id.ID, 6)
		for k := range rows {
			rows[k] = f.rlRow(t, f.owner, orders, fmt.Sprint("Order ", k), "{}")
			f.rlLink(t, orders, rows[k], link, targets[k*MaxLinks:(k+1)*MaxLinks]...)
		}
		// Row k links the items k*100 … k*100+99, whose Double is twice their Value.
		want := func(k int) (string, string) {
			return fmt.Sprint(2 * (MaxLinks*k*MaxLinks + MaxLinks*(MaxLinks-1)/2)), fmt.Sprint(MaxLinks)
		}
		c := f.http(t, f.owner)
		all := c.getRows(orders)
		for k, row := range rows {
			wantSum, wantCount := want(k)
			one := c.must(200, "GET", "databases/"+orders.String()+"/rows/"+row.String(), "").(map[string]any)
			values := one["row"].(map[string]any)["values"].(map[string]any)
			for what, got := range map[string][2]any{
				"one row": {values[sum.String()], values[count.String()]},
				"query":   {rlValue(t, all, row, sum), rlValue(t, all, row, count)},
			} {
				if fmt.Sprint(got[0]) != wantSum || fmt.Sprint(got[1]) != wantCount {
					t.Fatalf("%s %d: sum %v count %v, want %s and %s", what, k, got[0], got[1], wantSum, wantCount)
				}
			}
		}
	})
}
