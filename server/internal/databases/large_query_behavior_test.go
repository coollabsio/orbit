package databases

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// A database above MemoryEngineRows refuses a query that only the memory engine runs (spec 9.21): 422 with the
// term, or 503 while the jobs fill keys or stored values. Queries the SQL engine runs still answer.
func TestALargeDatabaseRefusesQueriesOnlyTheMemoryEngineRuns(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		score := scAddProperty(c, f.database, `{"name": "Score", "type": "number"}`)["id"].(string)
		rows := benchSeedRows(t, f, f.database, MemoryEngineRows+1, func(i int) map[string]string {
			return map[string]string{score: fmt.Sprint(i)}
		})
		fillKeys(t, f)
		today := scAddProperty(c, f.database,
			`{"name": "Today", "type": "formula", "config": {"expression": "format(today())"}}`)["id"].(string)
		double := scAddProperty(c, f.database,
			`{"name": "Double", "type": "formula", "config": {"expression": "prop(\"Score\") * 2"}}`)["id"].(string)
		path := "databases/" + f.database.String() + "/query"
		sorted := func(property string) string {
			return fmt.Sprintf(`{"config": {"sorts": [{"property_id": %q, "direction": "desc"}]}, "limit": 1}`, property)
		}

		page := c.must(200, "POST", path, sorted(score)).(map[string]any)
		if page["total"] != float64(MemoryEngineRows+1) {
			t.Fatalf("SQL query total %v", page["total"])
		}
		status, problem := c.call("POST", path, sorted(today))
		scExpect(t, "sort by today()", status, problem, 422, "code", "database_query_unsupported")
		want := `Sort by "Today" (` + storageReason(t, f, today) + `) is not supported in a database this large.`
		if detail := problem.(map[string]any)["detail"]; detail != want {
			t.Fatalf("detail %q, want %q", detail, want)
		}

		// The stored formula waits for the job: indexing, then the SQL engine.
		indexing := func(name, body string) {
			t.Helper()
			response := c.raw("POST", path, body)
			if response.Code != 503 || !strings.Contains(response.Body.String(), `"database_indexing"`) ||
				response.Header().Get("Retry-After") != "30" {
				t.Fatalf("%s: %d %q %s", name, response.Code, response.Header().Get("Retry-After"), response.Body)
			}
		}
		indexing("stored formula not ready", sorted(double))
		if _, err := f.store.RunComputedValuesJob(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		first := c.must(200, "POST", path, sorted(double)).(map[string]any)["rows"].([]any)[0].(map[string]any)
		if first["id"] != rows[len(rows)-1].String() {
			t.Fatalf("first row by Double %v", first["id"])
		}

		f.exec(t, "UPDATE pages SET title_key = NULL WHERE id = $1", rows[0])
		indexing("keys missing", `{}`)
		fillKeys(t, f)
		c.must(200, "POST", path, `{}`)

		// At the limit, the memory engine still answers.
		f.exec(t, "UPDATE pages SET deleted_at = 1 WHERE id = $1", rows[1])
		c.must(200, "POST", path, sorted(today))
	})
}

// fillKeys runs the keys job until it writes nothing.
func fillKeys(t *testing.T, f *fixture) {
	t.Helper()
	for {
		filled, err := f.store.FillCellKeys(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if filled == 0 {
			return
		}
	}
}

// storageReason is why propertyID of the fixture's database is never stored.
func storageReason(t *testing.T, f *fixture, propertyID string) string {
	t.Helper()
	tx, err := f.db.Pool().BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	properties, err := propertiesInTx(context.Background(), tx, f.database)
	if err != nil {
		t.Fatal(err)
	}
	_, unstored, err := storages(context.Background(), tx, properties)
	if err != nil {
		t.Fatal(err)
	}
	for id, reason := range unstored {
		if id.String() == propertyID {
			return reason
		}
	}
	t.Fatalf("%s is stored", propertyID)
	return ""
}

// raw is call with the whole response, for its headers.
func (c *client) raw(method, path, body string) *httptest.ResponseRecorder {
	c.t.Helper()
	request := httptest.NewRequest(method, "/api/v1/workspaces/"+c.f.workspace.String()+"/"+path,
		strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+c.token)
	response := httptest.NewRecorder()
	c.router.ServeHTTP(response, request)
	return response
}

// A write stores its own row's formulas and rollups in its transaction (spec 9.22), so a view of a large database
// that sorts or filters by them answers at once. A rollup of another row that links to the edited row waits for the
// drain: 503 with a short Retry-After, then the new value.
func TestAWriteKeepsItsOwnStoredValuesCurrentForALargeDatabase(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		m := f.cvModel(t)
		f.assertStored(t, "created")
		LowerMemoryEngineRows(m.tasks, 1)
		c := f.http(t, f.owner)
		path := "databases/" + m.tasks.String() + "/query"
		first := func(body string) map[string]any {
			t.Helper()
			rows := c.must(200, "POST", path, body).(map[string]any)["rows"].([]any)
			if len(rows) == 0 {
				t.Fatalf("%s: no rows", body)
			}
			return rows[0].(map[string]any)
		}
		byDouble := fmt.Sprintf(`{"config": {"sorts": [{"property_id": %q, "direction": "desc"}]}, "limit": 1}`,
			m.double)
		if got := first(byDouble)["id"]; got != m.t1.String() {
			t.Fatalf("first by Double %v, want t1", got)
		}

		// t2's Hours: its Double is stored with the edit.
		if err := f.rlSet(t, f.owner, m.tasks, m.t2, fmt.Sprintf(`{%q: 10}`, m.hours)); err != nil {
			t.Fatal(err)
		}
		row := first(byDouble)
		if row["id"] != m.t2.String() || row["values"].(map[string]any)[m.double.String()] != 20.0 {
			t.Fatalf("after the edit, first by Double %v %v, want t2 with 20", row["id"], row["values"])
		}
		// t2's own link to p2 (5.25 points): its Total is stored with the edit.
		if err := f.rlSet(t, f.owner, m.tasks, m.t2, fmt.Sprintf(`{%q: [%q]}`, m.project, m.p2)); err != nil {
			t.Fatal(err)
		}
		filtered := fmt.Sprintf(`{"config": {"filter": {"op": "and", "children": [{"property_id": %q, "operator": ">", "value": 4}]}}}`, m.total)
		if rows := c.must(200, "POST", path, filtered).(map[string]any)["rows"].([]any); len(rows) != 1 ||
			rows[0].(map[string]any)["id"] != m.t2.String() {
			t.Fatalf("filter Total > 4: %v", rows)
		}

		// p1's Points feed t1's Total through the relation: t1 is marked until the drain.
		if err := f.rlSet(t, f.owner, m.projects, m.p1, fmt.Sprintf(`{%q: 100}`, m.points)); err != nil {
			t.Fatal(err)
		}
		byTotal := fmt.Sprintf(`{"config": {"sorts": [{"property_id": %q, "direction": "desc"}]}, "limit": 1}`,
			m.total)
		response := c.raw("POST", path, byTotal)
		if response.Code != 503 || response.Header().Get("Retry-After") != fmt.Sprint(IndexingMarksRetrySeconds) {
			t.Fatalf("a marked rollup: %d %q %s", response.Code, response.Header().Get("Retry-After"), response.Body)
		}
		if n := f.rlCount(t, "SELECT COUNT(*) FROM jobs WHERE kind = $1 AND state = 'queued'",
			ComputedValuesJob); n == 0 {
			t.Fatal("the edit of a linked row queues no drain")
		}
		if _, err := f.store.RunComputedValuesJob(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		row = first(byTotal)
		if row["id"] != m.t1.String() || row["values"].(map[string]any)[m.total.String()] != 100.0 {
			t.Fatalf("after the drain, first by Total %v %v, want t1 with 100", row["id"], row["values"])
		}
		f.assertStored(t, "after the edits")
	})
}

// A restore marks the restored row (and the rows that link to it), not its whole database: a view of a large
// database sorted by a stored formula answers 503 with the drain's short Retry-After, then the row's value. The
// row lost its values in the trash (a linked row changed), so only its own mark brings them back.
func TestARestoreMarksTheRestoredRowOfALargeDatabase(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		m := f.cvModel(t)
		LowerMemoryEngineRows(m.tasks, 1)
		c := f.http(t, f.owner)
		ctx := context.Background()
		f.exec(t, "UPDATE pages SET deleted_at = $1 WHERE id = $2", timestamp.Now(), m.t1)
		if err := f.rlSet(t, f.owner, m.projects, m.p1, fmt.Sprintf(`{%q: 100}`, m.points)); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.RunComputedValuesJob(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if n := f.rlCount(t, "SELECT COUNT(*) FROM page_computed_values WHERE page_id = $1 AND property_id = $2",
			m.t1, m.double); n != 0 {
			t.Fatalf("the trashed row keeps %d Double values", n)
		}

		f.exec(t, "UPDATE pages SET deleted_at = NULL WHERE id = $1", m.t1)
		path := "databases/" + m.tasks.String() + "/query"
		byDouble := fmt.Sprintf(`{"config": {"sorts": [{"property_id": %q, "direction": "desc"}]}, "limit": 1}`,
			m.double)
		response := c.raw("POST", path, byDouble)
		if response.Code != 503 || response.Header().Get("Retry-After") != fmt.Sprint(IndexingMarksRetrySeconds) {
			t.Fatalf("after the restore: %d %q %s", response.Code, response.Header().Get("Retry-After"),
				response.Body)
		}
		if _, err := f.store.RunComputedValuesJob(ctx, nil); err != nil {
			t.Fatal(err)
		}
		row := c.must(200, "POST", path, byDouble).(map[string]any)["rows"].([]any)[0].(map[string]any)
		if row["id"] != m.t1.String() || row["values"].(map[string]any)[m.double.String()] != 106.0 {
			t.Fatalf("after the drain, first by Double %v %v, want t1 with 106", row["id"], row["values"])
		}
		f.assertStored(t, "after the restore")
	})
}
