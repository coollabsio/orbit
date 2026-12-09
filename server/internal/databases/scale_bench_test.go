package databases

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// Scale bench of the Go server: BENCH_ROWS rows, 21 properties (11 plain, 5 formulas, a relation, 2 rollups),
// as the Rust bench of spec 2026-11-24 section 9.1. Run it only under a resource limit, for example
//
//	BENCH_ROWS=5000 systemd-run --scope --quiet -p MemoryMax=6G -p MemorySwapMax=0 -p CPUQuota=400% -p IOWeight=10 \
//	  go test ./server/internal/databases/ -run TestScaleBench -v
//
// Up to MaxRows the database holds BENCH_ROWS rows after the creates. Above it, the rows are seeded past the cap
// with SQL and a create gets 409. The rows are seeded with positions 0..n, as older code numbered them, so the
// first move spreads them once. The queries run after prepareBench, as the background jobs leave a database; a
// query runs 20 times for its p95.
func TestScaleBench(t *testing.T) {
	rows, _ := strconv.Atoi(os.Getenv("BENCH_ROWS"))
	if rows == 0 {
		t.Skip("BENCH_ROWS not set")
	}
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) { scaleBench(t, database, rows) })
}

// benchDB is the scale bench's database: 21 properties (11 plain, 5 formulas, a relation, 2 rollups) and rows.
type benchDB struct {
	f                                       *fixture
	c                                       *client
	points, status, note, label, done, link string
	main                                    []id.ID
	seeded                                  int
}

// seedBench makes the scale bench's schema and seeds rows rows (fewer by 3 up to MaxRows, which the bench then
// creates) and 10,000 target rows, two links per row.
func seedBench(t *testing.T, database *db.Database, rows int) benchDB {
	f := newFixture(t, database)
	f.bench = true
	c := f.http(t, f.owner)
	target, _, _, _ := f.databasePage(t, "Target")
	prop := func(db id.ID, name, kind, config string) string {
		body := fmt.Sprintf(`{"name":%q,"type":%q`, name, kind)
		if config != "" {
			body += `,"config":` + config
		}
		status, out := c.call("POST", "databases/"+db.String()+"/properties", body+"}")
		if status >= 300 {
			t.Fatalf("property %s: %d %v", name, status, out)
		}
		return benchIDOf(t, out, "property")
	}
	value := prop(target, "Value", "number", "")
	opts := `{"options":[{"id":"a","name":"A","color":"gray"},{"id":"b","name":"B","color":"blue"},{"id":"c","name":"C","color":"red"}]}`
	points := prop(f.database, "Points", "number", "")
	score := prop(f.database, "Score", "number", "")
	amount := prop(f.database, "Amount", "number", "")
	count := prop(f.database, "Count", "number", "")
	size := prop(f.database, "Size", "number", "")
	status := prop(f.database, "Status", "select", opts)
	priority := prop(f.database, "Priority", "select", opts)
	note := prop(f.database, "Note", "text", "")
	label := prop(f.database, "Label", "text", "")
	due := prop(f.database, "Due", "date", "")
	done := prop(f.database, "Done", "checkbox", "")
	for i, expr := range []string{`prop("Points") * 2`, `prop("Points") + prop("Score")`, `if(prop("Done"), 1, 0)`,
		`prop("Note") + "!"`, `prop("Amount") * 3`} {
		prop(f.database, fmt.Sprintf("F%d", i), "formula", fmt.Sprintf(`{"expression":%q}`, expr))
	}
	link := prop(f.database, "Link", "relation", rlRelationConfig(target, false))
	for _, fn := range []string{"sum", "count_all"} {
		prop(f.database, "R "+fn, "rollup",
			fmt.Sprintf(`{"relation_property_id":%q,"target_property_id":%q,"function":%q}`, link, value, fn))
	}

	seeded := rows
	if rows <= MaxRows {
		seeded = rows - 3
	}
	started := time.Now()
	targets := benchSeedRows(t, f, target, 10_000, func(i int) map[string]string {
		return map[string]string{value: strconv.Itoa(i % 97)}
	})
	main := benchSeedRows(t, f, f.database, seeded, func(i int) map[string]string {
		values := map[string]string{
			points: strconv.Itoa(i % 1000), score: strconv.Itoa(i % 37), amount: strconv.Itoa(i % 500),
			count: strconv.Itoa(i % 11), size: strconv.Itoa(i % 7),
			status: `"` + string(rune('a'+i%3)) + `"`, priority: `"` + string(rune('a'+(i/3)%3)) + `"`,
			note: fmt.Sprintf(`"Note %d"`, i), label: fmt.Sprintf(`"L%d"`, i%50),
			due: fmt.Sprintf(`{"start":"2026-%02d-%02d"}`, 1+i%12, 1+i%28),
		}
		if i%2 == 0 {
			values[done] = "true" // the API stores no value for an unchecked box
		}
		return values
	})
	now := timestamp.Now()
	for start := 0; start < len(main); start += 100 {
		var b strings.Builder
		var args []any
		b.WriteString("INSERT INTO page_relations (property_id, page_id, related_page_id, workspace_id, position, created_at) VALUES ")
		for i := start; i < min(start+100, len(main)); i++ {
			for k := 0; k < 2; k++ {
				if len(args) > 0 {
					b.WriteString(", ")
				}
				n := len(args)
				fmt.Fprintf(&b, "($%d, $%d, $%d, $%d, $%d, $%d)", n+1, n+2, n+3, n+4, n+5, n+6)
				args = append(args, link, main[i], targets[(i*2+k)%len(targets)], f.workspace, k, now)
			}
		}
		f.exec(t, b.String(), args...)
	}
	fmt.Printf("seeded %d rows (+10,000 target rows) in %.1f s\n", seeded, time.Since(started).Seconds())
	return benchDB{f: f, c: c, points: points, status: status, note: note, label: label, done: done, link: link,
		main: main, seeded: seeded}
}

func scaleBench(t *testing.T, database *db.Database, rows int) {
	b := seedBench(t, database, rows)
	prepareBench(t, database, b)
	f, c, points, status, note, label, done, main, seeded := b.f, b.c, b.points, b.status, b.note, b.label, b.done,
		b.main, b.seeded

	path := "/api/v1/workspaces/" + f.workspace.String() + "/databases/" + f.database.String()
	var bytes int
	send := func(method, uri, body string) map[string]any {
		request := httptest.NewRequest(method, uri, strings.NewReader(body))
		if body != "" {
			request.Header.Set("Content-Type", "application/json")
		}
		request.Header.Set("Authorization", "Bearer "+c.token)
		response := httptest.NewRecorder()
		c.router.ServeHTTP(response, request)
		if response.Code != 200 {
			t.Fatalf("%s %s: %d %s", method, uri, response.Code, response.Body.String()[:min(200, response.Body.Len())])
		}
		bytes = response.Body.Len()
		var decoded map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	benchReport("GET database (row_count, no rows)", benchMeasure(5, func() { send("GET", path, "") }))
	fmt.Printf("  response %.1f KB, process RSS %.0f MB\n", float64(bytes)/1e3, benchRSSMB())
	benchReport("GET one row", benchMeasure(5, func() { send("GET", path+"/rows/"+main[seeded/2].String(), "") }))

	viewQuery := func(extra string) string {
		return `{"limit":100,"config":{"sorts":[{"property_id":"` + status + `","direction":"asc"},` +
			`{"property_id":"` + points + `","direction":"desc"}],"filter":{"op":"and","children":[` +
			`{"property_id":"` + points + `","operator":">","value":100},` +
			`{"property_id":"` + done + `","operator":"is","value":true},` +
			`{"property_id":"` + note + `","operator":"contains","value":"1"}]}` + extra
	}
	var first map[string]any
	benchReport("query first page: 2 sorts + 3 filters, 100 rows", benchMeasure(20, func() {
		first = send("POST", path+"/query", viewQuery("}}"))
	}))
	fmt.Printf("  %v rows match, page %.1f KB, process RSS %.0f MB\n", first["total"], float64(bytes)/1e3, benchRSSMB())
	next := viewQuery(`}, "cursor":"` + first["next_cursor"].(string) + `"}`)
	benchReport("query next page (keyset cursor)", benchMeasure(20, func() { send("POST", path+"/query", next) }))
	benchReport("query first page with footer sum", benchMeasure(20, func() {
		send("POST", path+"/query", viewQuery(`,"calculations":{"`+points+`":"sum"}}}`))
	}))
	board := benchIDOf(t, c.must(201, "POST", "databases/"+f.database.String()+"/views",
		`{"name":"Board","type":"board","config":{"group_by":"`+status+`"}}`), "view")
	benchReport("board first page with group counts", benchMeasure(20, func() {
		send("POST", path+"/query", `{"view_id":"`+board+`"}`)
	}))
	benchReport("board column page (group)", benchMeasure(20, func() {
		send("POST", path+"/query", `{"view_id":"`+board+`","group":{"key":"a"}}`)
	}))
	properties, err := f.store.Properties(context.Background(), f.workspace, f.database, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	named := map[string]string{}
	for _, property := range properties {
		named[property.Name] = property.ID.String()
	}
	formulaQuery := `{"limit":100,"config":{"sorts":[{"property_id":"` + named["F1"] +
		`","direction":"desc"}],"filter":{"op":"and","children":[{"property_id":"` + named["R sum"] +
		`","operator":">","value":100}]},"calculations":{"` + named["F0"] + `":"sum"}}}`
	benchReport("formula sort, rollup filter, formula sum", benchMeasure(20, func() {
		send("POST", path+"/query", formulaQuery)
	}))
	fmt.Printf("  process RSS after the queries %.0f MB\n", benchRSSMB())

	limit := 50
	var filter, sorts any
	_ = json.Unmarshal([]byte(`{"op":"and","children":[{"property_id":"Points","operator":">","value":100},`+
		`{"property_id":"Done","operator":"is","value":true},{"property_id":"Note","operator":"contains","value":"1"}]}`), &filter)
	_ = json.Unmarshal([]byte(`[{"property_id":"Status","direction":"asc"},{"property_id":"Points","direction":"desc"}]`), &sorts)
	query := AgentQuery{Sorts: sorts, Filter: filter, Limit: &limit}
	agent := func() {
		if _, err := f.store.AgentQuery(context.Background(), f.workspace, f.database, f.owner, query, "http://x"); err != nil {
			t.Fatal(err)
		}
	}
	benchReport("query: 2 sorts + 3 filters, 50 rows (MCP/REST query_database)", benchMeasure(3, agent))

	db := "databases/" + f.database.String()
	benchReport("create a row at the top", benchMeasure(3, func() {
		if status, out := c.call("POST", db+"/rows", `{"title":"New","after_row_id":null}`); status != 201 {
			fmt.Printf("  create: %d %v (past the row cap)\n", status, out.(map[string]any)["code"])
		}
	}))
	i := 0
	benchReport("edit a number of a row", benchMeasure(3, func() {
		i++
		c.must(200, "PATCH", db+"/rows/"+main[seeded/2].String()+"/values", fmt.Sprintf(`{%q:%d}`, points, i))
	}))
	// The edit stores the row's own formulas (F0, F1 read Points), so the formula query answers 200, not 503.
	benchReport("edit a number, then the formula sort", benchMeasure(3, func() {
		i++
		c.must(200, "PATCH", db+"/rows/"+main[seeded/3].String()+"/values", fmt.Sprintf(`{%q:%d}`, points, 1000+i))
		send("POST", path+"/query", formulaQuery)
	}))
	move := func() {
		i++
		c.must(200, "POST", db+"/rows/"+main[i].String()+"/move", fmt.Sprintf(`{"after_row_id":%q}`, main[seeded/2+i]))
	}
	benchReport("first move of a row to the middle (spreads the 0..n rows)", benchMeasure(1, move))
	benchReport("move a row to the middle", benchMeasure(3, move))
	benchReport("delete a text property", benchMeasure(1, func() { c.must(204, "DELETE", db+"/properties/"+label, "") }))
	benchReport("search text job after the delete", benchMeasure(1, func() { f.runSearchTextJobs(t) }))
}

// prepareBench brings the bench's database to the state the background jobs leave it in: the keys filled, the
// formula and rollup values stored and the planner statistics read (spec 9.18-9.20). Before that, a query of a
// database over MemoryEngineRows gets 503 database_indexing.
func prepareBench(t *testing.T, database *db.Database, b benchDB) {
	f, ctx := b.f, context.Background()
	started := time.Now()
	for {
		filled, err := f.store.FillCellKeys(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if filled == 0 {
			break
		}
	}
	fmt.Printf("keys filled in %.1f s\n", time.Since(started).Seconds())
	started = time.Now()
	run, err := f.store.RunComputedValuesJob(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("computed values stored in %.1f s: %d values in %d transactions, slowest %d ms, RSS %.0f MB\n",
		time.Since(started).Seconds(), run.Values, run.Transactions, run.Slowest.Milliseconds(), benchRSSMB())
	if database.Backend() == db.Postgres {
		// Autovacuum analyzes the seeded tables at a random time, and a plan without statistics nests loops over
		// the matching rows (spec 9.19).
		f.exec(t, "ANALYZE")
		return
	}
	// What the job database.statistics does, then the new connections that the pool opens within 30 minutes: a
	// connection plans with the statistics it read when it opened (spec 9.20).
	started = time.Now()
	tables, err := database.RefreshStatistics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("statistics of %d tables in %d ms\n", len(tables), time.Since(started).Milliseconds())
	database.Pool().SetMaxIdleConns(0)
	database.Pool().SetMaxIdleConns(5)
}

// TestQueryEngineBench times the view queries of the scale bench on the engine that the planner picks, once the
// keys are filled, the job stored the formula and rollup values and the planner has statistics (spec 9.18-9.20): first page (2 sorts + 3
// filters), next page, footer sum, board counts and a formula sort with a rollup filter, p95 of 20 runs. Each
// query then runs once with one title key missing: the memory engine up to MemoryEngineRows, else a refusal. The gate of a 50,000 row cap (spec 4.6)
// is a p95 of 300 ms. Run it under the same resource limit as TestScaleBench.
func TestQueryEngineBench(t *testing.T) {
	rows, _ := strconv.Atoi(os.Getenv("BENCH_QUERY_ROWS"))
	if rows == 0 {
		t.Skip("BENCH_QUERY_ROWS not set")
	}
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		b := seedBench(t, database, rows)
		f, ctx := b.f, context.Background()
		prepareBench(t, database, b)
		var config ViewConfig
		if err := json.Unmarshal([]byte(`{"sorts":[{"property_id":"`+b.status+`","direction":"asc"},`+
			`{"property_id":"`+b.points+`","direction":"desc"}],"filter":{"op":"and","children":[`+
			`{"property_id":"`+b.points+`","operator":">","value":100},`+
			`{"property_id":"`+b.done+`","operator":"is","value":true},`+
			`{"property_id":"`+b.note+`","operator":"contains","value":"1"}]}}`), &config); err != nil {
			t.Fatal(err)
		}
		footer := config
		footer.Calculations = map[id.ID]Calculation{id.MustParse(b.points): "sum"}
		properties, err := f.store.Properties(ctx, f.workspace, f.database, f.owner)
		if err != nil {
			t.Fatal(err)
		}
		named := func(name string) string {
			for _, property := range properties {
				if property.Name == name {
					return property.ID.String()
				}
			}
			t.Fatalf("no %s", name)
			return ""
		}
		var computed ViewConfig
		if err := json.Unmarshal([]byte(`{"sorts":[{"property_id":"`+named("F1")+`","direction":"desc"}],`+
			`"filter":{"op":"and","children":[{"property_id":"`+named("R sum")+`","operator":">","value":100}]},`+
			`"calculations":{"`+named("F0")+`":"sum"}}`), &computed); err != nil {
			t.Fatal(err)
		}
		board := id.MustParse(benchIDOf(t, b.c.must(201, "POST", "databases/"+f.database.String()+"/views",
			`{"name":"Board","type":"board","config":{"group_by":"`+b.status+`"}}`), "view"))
		limit := 100
		scope := UTCScope(f.workspace, f.owner)
		query := func(input ViewQuery) RowPage {
			page, err := f.store.QueryView(ctx, scope, f.database, input)
			if err != nil {
				t.Fatal(err)
			}
			return page
		}
		first := query(ViewQuery{Config: &config, Limit: &limit})
		if first.NextCursor == nil {
			t.Fatal("one page only")
		}
		queries := []struct {
			name  string
			input ViewQuery
		}{
			{"first page: 2 sorts + 3 filters, 100 rows", ViewQuery{Config: &config, Limit: &limit}},
			{"next page (keyset cursor)", ViewQuery{Config: &config, Limit: &limit, Cursor: first.NextCursor}},
			{"first page with footer sum", ViewQuery{Config: &footer, Limit: &limit}},
			{"board first page with group counts", ViewQuery{ViewID: &board}},
			{"formula sort, rollup filter, formula sum", ViewQuery{Config: &computed, Limit: &limit}},
		}
		fmt.Printf("%s, %d rows, %d match the filter\n", database.Backend(), b.seeded, first.Total)
		for _, q := range queries {
			var engine string
			times := benchMeasure(20, func() { engine = query(q.input).engine })
			p95 := times[(len(times)*95+99)/100-1]
			fmt.Printf("  %s: %s, median %.0f ms, p95 %.0f ms, gate %s\n", q.name, engine, times[len(times)/2], p95,
				map[bool]string{true: "pass", false: "FAIL"}[p95 <= 300])
		}
		// Above MemoryEngineRows a query that would run on the memory engine is refused (spec 9.21).
		f.exec(t, "UPDATE pages SET title_key = NULL WHERE id = $1", b.main[0])
		for _, q := range queries {
			if q.input.Cursor != nil {
				continue // a cursor of the SQL engine is refused by the memory engine
			}
			var outcome string
			times := benchMeasure(1, func() {
				page, err := f.store.QueryView(ctx, scope, f.database, q.input)
				outcome = page.engine
				if err != nil {
					outcome = err.Error()
				}
			})
			fmt.Printf("  keys missing, %s: %s, %.0f ms\n", q.name, outcome, times[0])
		}
	})
}

// TestCellKeysBackfillBench times docs.cell_keys on BENCH_KEYS_ROWS rows of 12 values each and a title, all
// seeded without keys (spec 9.17). Run it under the same resource limit as TestScaleBench.
func TestCellKeysBackfillBench(t *testing.T) {
	rows, _ := strconv.Atoi(os.Getenv("BENCH_KEYS_ROWS"))
	if rows == 0 {
		t.Skip("BENCH_KEYS_ROWS not set")
	}
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		prop := func(name, kind, config string) string {
			body := fmt.Sprintf(`{"name":%q,"type":%q`, name, kind)
			if config != "" {
				body += `,"config":` + config
			}
			return benchIDOf(t, c.must(201, "POST", "databases/"+f.database.String()+"/properties", body+"}"), "property")
		}
		opts := `{"options":[{"id":"a","name":"A"},{"id":"b","name":"B"},{"id":"c","name":"C"}]}`
		var numbers []string
		for _, name := range []string{"Points", "Score", "Amount", "Count", "Size"} {
			numbers = append(numbers, prop(name, "number", ""))
		}
		status, priority, tags := prop("Status", "select", opts), prop("Priority", "select", opts),
			prop("Tags", "multi_select", opts)
		note, label, due, done := prop("Note", "text", ""), prop("Label", "text", ""), prop("Due", "date", ""),
			prop("Done", "checkbox", "")
		benchSeedRows(t, f, f.database, rows, func(i int) map[string]string {
			values := map[string]string{
				status: `"` + string(rune('a'+i%3)) + `"`, priority: `"` + string(rune('a'+(i/3)%3)) + `"`,
				tags: `["a","c"]`, note: fmt.Sprintf(`"Note %d of the bench"`, i), label: fmt.Sprintf(`"L%d"`, i%50),
				due:  fmt.Sprintf(`{"start":"2026-%02d-%02d","end":"2026-12-%02d"}`, 1+i%11, 1+i%28, 1+i%28),
				done: "true",
			}
			for at, number := range numbers {
				values[number] = strconv.Itoa(i % (7 + at*100))
			}
			return values
		})
		var values int64
		if err := f.db.Pool().QueryRow("SELECT COUNT(*) FROM page_property_values WHERE keys_version IS NULL").
			Scan(&values); err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		started := time.Now()
		var rounds int
		var slowest time.Duration
		for {
			round := time.Now()
			filled, err := f.store.FillCellKeys(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if filled == 0 {
				break
			}
			rounds++
			slowest = max(slowest, time.Since(round))
		}
		elapsed := time.Since(started)
		fmt.Printf("%s: %d values and %d titles in %.1f s (%.0f values/s), %d transactions, slowest %d ms\n",
			database.Backend(), values, rows, elapsed.Seconds(), float64(values)/elapsed.Seconds(), rounds,
			slowest.Milliseconds())
		if ready, err := keysReady(ctx, f.db.Pool(), f.db.Backend(), f.database); err != nil || !ready {
			t.Fatalf("not ready after the job: %v", err)
		}
	})
}

func benchIDOf(t *testing.T, out any, key string) string {
	t.Helper()
	m, _ := out.(map[string]any)
	if inner, ok := m[key].(map[string]any); ok {
		m = inner
	}
	s, ok := m["id"].(string)
	if !ok {
		t.Fatalf("no id in %v", out)
	}
	return s
}

// benchSeedRows inserts n live rows with values (property id → value JSON), 100 rows per statement.
func benchSeedRows(t *testing.T, f *fixture, database id.ID, n int, values func(int) map[string]string) []id.ID {
	ids := make([]id.ID, n)
	now := timestamp.Now()
	for start := 0; start < n; start += 100 {
		end := min(start+100, n)
		var pages, vals strings.Builder
		var pageArgs, valArgs []any
		pages.WriteString("INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, title, content_json, " +
			"content_text, position, creator_id, updated_by, version, created_at, updated_at, kind, property_text) VALUES ")
		vals.WriteString("INSERT INTO page_property_values (page_id, property_id, workspace_id, value_json, updated_by, updated_at) VALUES ")
		for i := start; i < end; i++ {
			ids[i] = id.New()
			if i > start {
				pages.WriteString(", ")
			}
			p := len(pageArgs)
			fmt.Fprintf(&pages, "($%d, $%d, $%d, $%d, $%d, '[]', '', $%d, $%d, $%d, 0, $%d, $%d, 'page', '')",
				p+1, p+2, p+3, p+4, p+5, p+6, p+7, p+8, p+9, p+10)
			pageArgs = append(pageArgs, ids[i], f.workspace, database, f.teamspace, fmt.Sprintf("Row %d", i), i,
				f.owner, f.owner, now, now)
			keys := make([]string, 0)
			row := values(i)
			for k := range row {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if len(valArgs) > 0 {
					vals.WriteString(", ")
				}
				v := len(valArgs)
				fmt.Fprintf(&vals, "($%d, $%d, $%d, $%d, $%d, $%d)", v+1, v+2, v+3, v+4, v+5, v+6)
				valArgs = append(valArgs, ids[i], k, f.workspace, row[k], f.owner, now)
			}
		}
		f.exec(t, pages.String(), pageArgs...)
		f.exec(t, vals.String(), valArgs...)
	}
	return ids
}

func benchMeasure(runs int, work func()) []float64 {
	times := make([]float64, runs)
	for i := range times {
		started := time.Now()
		work()
		times[i] = float64(time.Since(started).Microseconds()) / 1000
	}
	sort.Float64s(times)
	return times
}

// benchReport prints the median and the range, and the p95 from 20 runs on.
func benchReport(name string, times []float64) {
	p95 := ""
	if len(times) >= 20 {
		p95 = fmt.Sprintf(", p95 %.0f ms", times[(len(times)*95+99)/100-1])
	}
	fmt.Printf("%s: median %.0f ms%s (range %.0f..%.0f)\n", name, times[len(times)/2], p95, times[0],
		times[len(times)-1])
}

// benchRSSMB is the resident memory of the test process.
func benchRSSMB() float64 {
	data, _ := os.ReadFile("/proc/self/status")
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			kb, _ := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "kB")), 64)
			return kb / 1024
		}
	}
	return 0
}
