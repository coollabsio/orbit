package databases

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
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
