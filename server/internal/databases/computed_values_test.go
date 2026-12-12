package databases

// Stored formula and rollup values (spec 9.19): after every write a value depends on, the job leaves each stored
// value equal to a fresh compute of its row; what is never stored stays computed; the job converges.

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// storedMismatches is every stored formula or rollup value of the workspace that differs from a fresh compute of
// its row as reader reads it in three zones, every stored property that is not current, and every live row without
// a value. Run the job first.
func storedMismatches(t *testing.T, database *db.Database, workspaceID, reader id.ID) []string {
	t.Helper()
	ctx := context.Background()
	databases, err := strings1(ctx, database.Pool(), "SELECT DISTINCT database_properties.database_id "+
		"FROM database_properties JOIN pages ON pages.id = database_properties.database_id "+
		"WHERE pages.workspace_id = $1 AND database_properties.type IN ('formula', 'rollup')", workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, text := range databases {
		databaseID := id.MustParse(text)
		tx, err := database.Transaction(ctx)
		if err != nil {
			t.Fatal(err)
		}
		properties, err := propertiesInTx(ctx, tx, databaseID)
		if err != nil {
			t.Fatal(err)
		}
		stored, _, err := storages(ctx, tx, properties)
		if err != nil {
			t.Fatal(err)
		}
		entries, err := computedEntries(ctx, tx, databaseID)
		if err != nil {
			t.Fatal(err)
		}
		for propertyID, entry := range entries {
			if s, ok := stored[propertyID]; !ok || s.fingerprint != entry.fingerprint || !entry.ready || entry.dirty {
				out = append(out, fmt.Sprintf("%s: entry %+v is not current", propertyID, entry))
			}
		}
		held := map[string]string{}
		for propertyID := range stored {
			if _, ok := entries[propertyID]; !ok {
				out = append(out, fmt.Sprintf("%s: stored, but no entry", propertyID))
				continue
			}
			if err := each(ctx, tx, "SELECT v.page_id, v.value_json, v.text_json, v.num_key, v.text_key, "+
				"v.date_key, v.date_end_key, v.date_day, v.epoch, (SELECT "+itemsAgg(database.Backend())+
				" FROM page_computed_items i WHERE i.page_id = v.page_id AND i.property_id = v.property_id) "+
				"FROM page_computed_values v WHERE v.property_id = $1", []any{propertyID}, func(r *sql.Rows) error {
				var page string
				var epoch int64
				var value storedValue
				var items *string
				if err := r.Scan(&page, &value.valueJSON, &value.textJSON, &value.keys.num, &value.keys.text,
					&value.keys.date, &value.keys.dateEnd, &value.keys.dateDay, &epoch, &items); err != nil {
					return err
				}
				if items != nil {
					value.keys.items = strings.Split(*items, "\x1f")
				}
				held[page+propertyID.String()] = describeStored(value, epoch)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		for _, zone := range []string{"UTC", "Europe/Budapest", "Pacific/Kiritimati"} {
			rows, err := rowsInTx(ctx, tx, databaseID, nil)
			if err != nil {
				t.Fatal(err)
			}
			scope := ComputeScope{WorkspaceID: workspaceID, ActorID: reader, TZ: zone}
			if _, err := fillAt(ctx, tx, scope, databaseID, properties, rows, 0, false); err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				for propertyID := range stored {
					entry, ok := entries[propertyID]
					if !ok {
						continue
					}
					raw, present := row.Values[propertyID.String()]
					want, err := storedValueOf(*findProperty(properties, propertyID), raw, present)
					if err != nil {
						t.Fatal(err)
					}
					if got := held[row.ID.String()+propertyID.String()]; got != describeStored(want, entry.epoch) {
						out = append(out, fmt.Sprintf("%s of %s in %s: stored %s, computed %s", propertyID, row.ID,
							zone, got, describeStored(want, entry.epoch)))
					}
				}
			}
		}
		tx.Rollback()
	}
	return out
}

func itemsAgg(backend db.Backend) string {
	if backend == db.Postgres {
		return "string_agg(i.item, chr(31) ORDER BY i.position)"
	}
	return "group_concat(i.item, char(31) ORDER BY i.position)"
}

func describeStored(value storedValue, epoch int64) string {
	text, _ := jsonx.Marshal(map[string]any{"value": value.valueJSON, "text": value.textJSON, "num": value.keys.num,
		"key": value.keys.text, "date": value.keys.date, "end": value.keys.dateEnd, "day": value.keys.dateDay,
		"items": value.keys.items, "epoch": epoch})
	return string(text)
}

// assertStored runs the job until it has nothing left, wants every stored value current, then wants a second run
// to write nothing.
func (f *fixture) assertStored(t *testing.T, step string) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.store.RunComputedValuesJob(ctx, nil); err != nil {
		t.Fatalf("%s: job: %v", step, err)
	}
	for _, mismatch := range storedMismatches(t, f.db, f.workspace, f.owner) {
		t.Errorf("%s: %s", step, mismatch)
	}
	again, err := f.store.RunComputedValuesJob(ctx, nil)
	if err != nil || again.Transactions != 0 || again.Values != 0 {
		t.Errorf("%s: a second run wrote %d values in %d transactions (%v), want none", step, again.Values,
			again.Transactions, err)
	}
}

// cvModel is Projects (Points, Lead) and Tasks (Hours, a relation Project, rollups and formulas over them).
type cvModel struct {
	projects, tasks, points, lead, hours, project, total, names, earliest, double, label, linked, broken id.ID
	// Never stored.
	clock, creator, leads, private id.ID
	p1, p2, t1, t2                 id.ID
}

func (f *fixture) cvModel(t *testing.T) cvModel {
	t.Helper()
	var m cvModel
	m.projects = f.rlDatabase(t, "Projects")
	m.tasks = f.rlDatabase(t, "Tasks")
	add := func(database id.ID, name string, kind PropertyType, config string) id.ID {
		return rlID(t, f.rlAddProperty(t, f.owner, database, name, kind, config))
	}
	m.points = add(m.projects, "Points", TypeNumber, "")
	m.lead = add(m.projects, "Lead", TypePerson, "")
	due := add(m.projects, "Due", TypeDate, "")
	m.hours = add(m.tasks, "Hours", TypeNumber, "")
	m.project = rlID(t, f.rlRelate(t, m.tasks, "Project", m.projects, false))
	rollup := func(name string, target id.ID, function string) id.ID {
		return add(m.tasks, name, TypeRollup, fmt.Sprintf(`{"relation_property_id":%q,"target_property_id":%q,`+
			`"function":%q}`, m.project, target, function))
	}
	m.total = rollup("Total", m.points, "sum")
	m.names = rollup("Names", m.points, "show_original")
	m.earliest = rollup("Earliest", due, "earliest_date")
	m.leads = rollup("Leads", m.lead, "show_original")
	formula := func(name, expression string) id.ID {
		return add(m.tasks, name, TypeFormula, fmt.Sprintf(`{"expression":%q}`, expression))
	}
	m.double = formula("Double", `prop("Hours") * 2 + prop("Total")`)
	m.label = formula("Label", `prop("Name") + " / " + format(prop("Hours"))`)
	m.linked = formula("Linked", `length(prop("Project"))`)
	m.broken = formula("Broken", `prop("Hours") / 0 + toNumber("x")`)
	m.clock = formula("Clock", `now()`)
	add(m.tasks, "Made by", TypeCreatedBy, "")
	m.creator = formula("Creator", `prop("Made by")`)
	diary := f.rlPrivateDatabase(t, f.owner, "Diary")
	secret := rlID(t, f.rlRelate(t, m.tasks, "Secret", diary, false))
	m.private = add(m.tasks, "Private", TypeRollup, fmt.Sprintf(`{"relation_property_id":%q,"target_property_id":%q,`+
		`"function":"count_all"}`, secret, add(diary, "Size", TypeNumber, "")))
	m.p1 = f.rlRow(t, f.owner, m.projects, "Apollo", fmt.Sprintf(`{%q: 2, %q: {"start": "2026-11-05"}}`, m.points, due))
	m.p2 = f.rlRow(t, f.owner, m.projects, "Gemini", fmt.Sprintf(`{%q: 5.25}`, m.points))
	m.t1 = f.rlRow(t, f.owner, m.tasks, "Write", fmt.Sprintf(`{%q: 3, %q: [%q]}`, m.hours, m.project, m.p1))
	m.t2 = f.rlRow(t, f.owner, m.tasks, "Ship", fmt.Sprintf(`{%q: 1.1}`, m.hours))
	return m
}

func TestStoredValuesFollowEveryWriteTheyDependOn(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		m := f.cvModel(t)
		ctx := context.Background()
		f.assertStored(t, "created")
		set := func(database, row id.ID, values string) {
			t.Helper()
			if err := f.rlSet(t, f.owner, database, row, values); err != nil {
				t.Fatal(err)
			}
		}
		set(m.tasks, m.t1, fmt.Sprintf(`{%q: 4.5}`, m.hours))
		f.assertStored(t, "own value")
		f.exec(t, "UPDATE pages SET title = 'Rewrite', title_key = $1 WHERE id = $2", TextKey("Rewrite"), m.t1)
		f.assertStored(t, "title")
		f.rlTrash(t, m.projects, m.p1)
		f.assertStored(t, "target trashed")
		f.rlRestore(t, m.p1)
		f.assertStored(t, "target restored")
		f.rlTrash(t, m.tasks, m.t2)
		f.assertStored(t, "row trashed")
		f.rlRestore(t, m.t2)
		f.assertStored(t, "row restored")
		f.rlLink(t, m.tasks, m.t2, m.project, m.p2, m.p1)
		f.assertStored(t, "link added")
		f.rlLink(t, m.tasks, m.t1, m.project)
		f.assertStored(t, "link removed")
		set(m.projects, m.p2, fmt.Sprintf(`{%q: 7}`, m.points))
		f.assertStored(t, "target value")
		expression := `{"expression":"prop(\"Hours\") * 3"}`
		if _, err := f.store.UpdateProperty(ctx, f.workspace, m.tasks, m.double, f.owner,
			PropertyChanges{Config: []byte(expression)}, "req", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		f.assertStored(t, "expression")
		if err := f.store.DeleteProperty(ctx, f.workspace, m.tasks, m.hours, f.owner, "req",
			timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		f.assertStored(t, "a read property deleted")
		row := rlRowOf(t, f.rlGet(t, f.owner, m.tasks), m.t2)["values"].(map[string]any)
		rlWant(t, row[m.double.String()], `{"error":"A property was deleted."}`, "the error is stored and read")
		if err := f.store.DeleteProperty(ctx, f.workspace, m.tasks, m.double, f.owner, "req",
			timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		if n := f.rlCount(t, "SELECT COUNT(*) FROM page_computed_values WHERE property_id = $1", m.double); n != 0 {
			t.Errorf("a deleted formula keeps %d stored values", n)
		}
		f.assertStored(t, "a formula deleted")
	})
}

func TestStoredValuesAreReadWhenCurrentAndNeverForReaderDependentKinds(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		m := f.cvModel(t)
		ctx := context.Background()
		f.assertStored(t, "created")
		for _, never := range []id.ID{m.clock, m.creator, m.leads, m.private} {
			if n := f.rlCount(t, "SELECT COUNT(*) FROM page_computed_properties WHERE property_id = $1", never) +
				f.rlCount(t, "SELECT COUNT(*) FROM page_computed_values WHERE property_id = $1", never); n != 0 {
				t.Errorf("%s is stored", never)
			}
		}
		for _, stored := range []id.ID{m.total, m.names, m.earliest, m.double, m.label, m.linked, m.broken} {
			if n := f.rlCount(t, "SELECT COUNT(*) FROM page_computed_values WHERE property_id = $1", stored); n != 2 {
				t.Errorf("%s has %d stored values, want 2", stored, n)
			}
		}
		// A planted value is what a read returns while it is current, and nothing once its row is marked.
		f.exec(t, "UPDATE page_computed_values SET value_json = '123.0' WHERE property_id = $1 AND page_id = $2",
			m.double, m.t1)
		read := func() any {
			return rlValue(t, f.rlGet(t, f.owner, m.tasks), m.t1, m.double)
		}
		rlWant(t, read(), `123.0`, "a current stored value")
		f.exec(t, "INSERT INTO page_computed_dirty (property_id, page_id) VALUES ($1, $2)", m.double, m.t1)
		rlWant(t, read(), `8.0`, "a marked row computes")
		page, err := f.store.QueryView(ctx, UTCScope(f.workspace, f.owner), m.tasks, ViewQuery{
			Config: &ViewConfig{Sorts: []ViewSort{{PropertyID: m.double}}}})
		if err != nil {
			t.Fatal(err)
		}
		if page.engine != engineMemory || page.blocker.Reason != reasonNotReady {
			t.Errorf("a marked property: %s (%v), want the memory engine", page.engine, page.blocker)
		}
		if n := f.rlCount(t, "SELECT COUNT(*) FROM jobs WHERE kind = $1 AND state = 'queued'",
			ComputedValuesJob); n == 0 {
			t.Error("a read of a marked property queues no job")
		}
		f.assertStored(t, "drained")
		for _, sort := range []id.ID{m.double, m.total, m.names, m.label} {
			page, err := f.store.QueryView(ctx, UTCScope(f.workspace, f.owner), m.tasks, ViewQuery{
				Config: &ViewConfig{Sorts: []ViewSort{{PropertyID: sort, Direction: SortDesc}}}})
			if err != nil {
				t.Fatal(err)
			}
			if page.engine != engineSQL {
				t.Errorf("a sort by stored %s: %v", sort, page.blocker)
			}
		}
		page, err = f.store.QueryView(ctx, UTCScope(f.workspace, f.owner), m.tasks, ViewQuery{
			Config: &ViewConfig{Sorts: []ViewSort{{PropertyID: m.private}}}})
		if err != nil {
			t.Fatal(err)
		}
		if page.engine != engineMemory || page.blocker.Reason != "related pages that some readers cannot read" {
			t.Errorf("a rollup over a private database: %s (%v)", page.engine, page.blocker)
		}
	})
}

func TestAFormulaThatRunsOutOfTimeIsStoredAsItsError(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		m := f.cvModel(t)
		budget := formulaReadBudget
		formulaReadBudget = -time.Second
		defer func() { formulaReadBudget = budget }()
		run, err := f.store.RunComputedValuesJob(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if run.Values == 0 {
			t.Fatal("the job stored nothing")
		}
		if n := f.rlCount(t, "SELECT COUNT(*) FROM page_computed_properties WHERE database_id = $1 AND ready = 0",
			m.tasks) + f.rlCount(t, "SELECT COUNT(*) FROM page_computed_dirty"); n != 0 {
			t.Errorf("%d properties not ready or marks left", n)
		}
		var stored string
		if err := f.db.Pool().QueryRow("SELECT value_json FROM page_computed_values WHERE property_id = $1 "+
			"AND page_id = $2", m.label, m.t1).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stored, formulaTooSlow) {
			t.Errorf("stored %s, want the timeout error", stored)
		}
		// The error stays until its row changes; the fixture's check wants values a fresh compute gives.
		formulaReadBudget = budget
		f.exec(t, "DELETE FROM page_computed_properties")
	})
}

// A stored number reads back as the computed one: the same JSON text and the same key.
func TestStoredNumbersRoundTripExactly(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	property := Property{ID: id.New(), Kind: PropertyKind{Type: TypeFormula,
		Formula: FormulaConfig{ResultType: formulaScalar(FormulaNumber)}}}
	numbers := []float64{0.1 + 0.2, 1e21, 1e-7, math.Copysign(0, -1), 123456789.123456789, math.MaxFloat64,
		math.SmallestNonzeroFloat64}
	for range 20_000 {
		numbers = append(numbers, math.Float64frombits(random.Uint64()))
	}
	for _, number := range numbers {
		if math.IsNaN(number) || math.IsInf(number, 0) {
			continue
		}
		value, err := storedValueOf(property, number, true)
		if err != nil {
			t.Fatal(err)
		}
		computed, _ := jsonx.Marshal(number)
		decoded, err := decodeStored(*value.valueJSON)
		if err != nil {
			t.Fatal(err)
		}
		read, _ := jsonx.Marshal(decoded)
		back, _ := asF64(decoded)
		if string(computed) != string(read) || *value.keys.num != number || math.Float64bits(back) !=
			math.Float64bits(number) {
			t.Fatalf("%v: computed %s, read back %s (%v), key %v", number, computed, read, back, *value.keys.num)
		}
	}
}

// The full pass goes on after the last row of the round before (spec 9.20). A row restored behind that cursor
// lacks a value: the pass looks again from the start before the property is ready (the restore's mark is the
// drain's).
func TestTheFullPassStoresARowRestoredBehindItsCursor(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		points := scAddProperty(c, f.database, `{"name": "Points", "type": "number"}`)["id"].(string)
		scAddProperty(c, f.database, `{"name": "Double", "type": "formula", "config": {"expression": "prop(\"Points\") * 2"}}`)
		rows := benchSeedRows(t, f, f.database, computedBatch+50, func(i int) map[string]string {
			return map[string]string{points: fmt.Sprint(i)}
		})
		ctx := context.Background()
		f.exec(t, "UPDATE pages SET deleted_at = $1 WHERE id = $2", timestamp.Now(), rows[0])
		run := ComputedValuesRun{logged: map[id.ID]bool{}}
		if err := f.store.syncComputed(ctx, f.database, &run); err != nil {
			t.Fatal(err)
		}
		for rounds := 0; run.fillAfter == ""; rounds++ {
			if _, err := f.store.fillComputed(ctx, &run); err != nil || rounds == 5 {
				t.Fatalf("no round stored rows: %v", err)
			}
		}
		f.exec(t, "UPDATE pages SET deleted_at = NULL WHERE id = $1", rows[0])
		for rounds := 0; ; rounds++ {
			worked, err := f.store.fillComputed(ctx, &run)
			if err != nil || rounds == 10 {
				t.Fatalf("the full pass does not end: %v", err)
			}
			if !worked {
				break
			}
		}
		if n := f.rlCount(t, "SELECT COUNT(*) FROM page_computed_values WHERE page_id = $1", rows[0]); n != 1 {
			t.Fatalf("the restored row has %d stored values after the full pass", n)
		}
		for worked := true; worked; {
			var err error
			if worked, err = f.store.drainComputed(ctx, &run); err != nil {
				t.Fatal(err)
			}
		}
		if mismatches := storedMismatches(t, database, f.workspace, f.owner); len(mismatches) > 0 {
			t.Fatalf("after the full pass:\n%s", strings.Join(mismatches, "\n"))
		}
	})
}

// A round of the full pass writes only rows that did not change since its read: a row purged in between gets no
// value (no foreign-key error), and a row edited in between keeps the value its edit stored.
func TestTheFullPassSkipsRowsChangedSinceItsRead(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		points := scAddProperty(c, f.database, `{"name": "Points", "type": "number"}`)["id"].(string)
		scAddProperty(c, f.database, `{"name": "Double", "type": "formula", "config": {"expression": "prop(\"Points\") * 2"}}`)
		rows := benchSeedRows(t, f, f.database, 5, func(i int) map[string]string {
			return map[string]string{points: fmt.Sprint(i)}
		})
		ctx := context.Background()
		run := ComputedValuesRun{logged: map[id.ID]bool{}}
		if err := f.store.syncComputed(ctx, f.database, &run); err != nil {
			t.Fatal(err)
		}
		run.beforeWrite = func() {
			run.beforeWrite = nil
			f.exec(t, "DELETE FROM pages WHERE id = $1", rows[1])
			if status, body := scSetValues(c, f.database, rows[2].String(), `{"`+points+`": 100}`); status != 200 {
				t.Fatalf("edit: %d %v", status, body)
			}
		}
		for rounds := 0; ; rounds++ {
			worked, err := f.store.fillComputed(ctx, &run)
			if err != nil || rounds == 10 {
				t.Fatalf("the full pass does not end: %v", err)
			}
			if !worked {
				break
			}
		}
		for worked := true; worked; {
			var err error
			if worked, err = f.store.drainComputed(ctx, &run); err != nil {
				t.Fatal(err)
			}
		}
		if mismatches := storedMismatches(t, database, f.workspace, f.owner); len(mismatches) > 0 {
			t.Fatalf("after the full pass:\n%s", strings.Join(mismatches, "\n"))
		}
	})
}
