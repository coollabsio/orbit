package search_test

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// TestBenchmark is the speed target of the design (`ORBIT_SEARCH_BENCH=1 go test -run TestBenchmark -v
// ./server/internal/search/`, with ORBIT_TEST_POSTGRES_URL for Postgres): 400k messages in 2,000 workspaces (20 %
// in the one measured) and 50k tasks, then the p95 of searches over everything and of chat alone. It is skipped
// without ORBIT_SEARCH_BENCH: minutes of seeding.
func TestBenchmark(t *testing.T) {
	if os.Getenv("ORBIT_SEARCH_BENCH") == "" {
		t.Skip("a benchmark: minutes of seeding (set ORBIT_SEARCH_BENCH=1)")
	}
	const (
		messages       = 400_000
		tasksCount     = 50_000
		workspaceCount = 2_000
	)
	// One backend, as the Rust TestDatabase: Postgres with ORBIT_TEST_POSTGRES_URL, else SQLite.
	var database *db.Database
	if server := os.Getenv("ORBIT_TEST_POSTGRES_URL"); server != "" {
		database = testdb.Postgres(t, server)
	} else {
		database = testdb.Sqlite(t)
	}
	ctx := context.Background()
	postgres := database.Backend() == db.Postgres
	f := newFixture(t, database)
	general := f.general()
	owner := f.text("SELECT user_id FROM memberships WHERE workspace_id = $1", f.workspaceID)

	// Words with a skewed frequency, as text has: a few common, many rare.
	syllables := []string{"ba", "co", "di", "fe", "go", "hu", "ji", "ka", "lo", "mi", "nu", "pa", "re", "si", "ta", "vo"}
	random := xorshift(7)
	vocabulary := make([]string, 20_000)
	for i := range vocabulary {
		var word strings.Builder
		for range 2 + random.next()%3 {
			word.WriteString(syllables[random.next()%16])
		}
		vocabulary[i] = word.String()
	}
	sentence := func(random *xorshift, words int) string {
		out := make([]string, words)
		for i := range out {
			// index ~ 1/x: the first words are by far the most common
			pick := int(math.Pow(20_000.0, float64(random.next()%10_000)/10_000.0)) - 1
			out[i] = vocabulary[min(pick, 19_999)]
		}
		return strings.Join(out, " ")
	}

	started := time.Now()
	now := timestamp.Now().Int64()
	execBuilt := func(sql *db.SqlBuilder) {
		if _, err := database.Pool().ExecContext(ctx, sql.SQL(), sql.Args()...); err != nil {
			t.Fatal(err)
		}
	}
	for index := 0; index < messages; {
		ours := db.NewSqlBuilder("INSERT INTO chat_messages (id, conversation_id, kind, author_id, body, created_at) VALUES ")
		theirs := db.NewSqlBuilder("INSERT INTO search_chat (rowid, ws, body) VALUES ")
		if postgres {
			theirs = db.NewSqlBuilder("INSERT INTO search_chat (rowid, workspace_id, body) VALUES ")
		}
		ourRows, theirRows := 0, 0
		for range min(500, messages-index) {
			words := 5 + int(random.next()%30)
			body := sentence(&random, words)
			if index%5 == 0 {
				if ourRows > 0 {
					ours.Push(", ")
				}
				ours.Push("(").PushBind(id.New().String()).Push(", ").PushBind(general).Push(", 'message', ").
					PushBind(owner).Push(", ").PushBind(body).Push(", ").PushBind(now + int64(index)).Push(")")
				ourRows++
			} else {
				// rows of other workspaces: only their index matters to a search here
				workspace := fmt.Sprintf("00000000-0000-7000-8000-%012d", (index%(workspaceCount-1))+1)
				if theirRows > 0 {
					theirs.Push(", ")
				}
				value := workspace
				if !postgres {
					value = searchtext.WorkspaceToken(workspace)
				}
				theirs.Push("(").PushBind(int64(10_000_000 + index)).Push(", ").PushBind(value).Push(", ").
					PushBind(body).Push(")")
				theirRows++
			}
			index++
		}
		if ourRows > 0 {
			execBuilt(ours)
		}
		if theirRows > 0 {
			execBuilt(theirs)
		}
	}
	for chunk := range tasksCount / 500 {
		rows := db.NewSqlBuilder("INSERT INTO tasks (id, workspace_id, project_id, status_id, title, description, " +
			"position, creator_id, created_at, updated_at, number) VALUES ")
		for row := range 500 {
			number := chunk*500 + row + 1
			title := sentence(&random, 3+int(random.next()%6))
			description := sentence(&random, int(random.next()%40))
			if row > 0 {
				rows.Push(", ")
			}
			rows.Push("(").PushBind(id.New().String()).Push(", ").PushBind(f.workspaceID).Push(", ").
				PushBind(f.projectID).Push(", ").PushBind(f.statusID).Push(", ").PushBind(title).Push(", ").
				PushBind(description).Push(", 0, ").PushBind(owner).Push(", ").PushBind(now).Push(", ").
				PushBind(now).Push(", ").PushBind(int64(1_000 + number)).Push(")")
		}
		execBuilt(rows)
	}
	if postgres {
		f.exec("ANALYZE")
	}
	t.Logf("seeded in %.1fs", time.Since(started).Seconds())
	if postgres {
		// a settled database, as in use: fresh statistics, and no autovacuum during the runs
		f.exec("VACUUM (ANALYZE)")
	}

	common := vocabulary[0]
	rare := vocabulary[5_000]
	typo := []rune(vocabulary[40])
	typo[0], typo[1] = typo[1], typo[0]
	queries := []struct{ name, query string }{
		{"common word", common},
		{"rare word", rare},
		{"two letters", common[:2]},
		{"two words", common + " " + vocabulary[1]},
		{"typo", string(typo)},
	}
	percentile := func(times []float64, at int) float64 {
		sort.Float64s(times)
		return times[min(len(times)*at/100, len(times)-1)]
	}
	const runs = 60
	escape := func(query string) string { return strings.ReplaceAll(query, " ", "%20") }
	t.Logf("%-12s %10s %10s %10s %10s", "query", "all p50", "all p95", "chat p50", "chat p95")
	// warm up: the caches, and the typo vocabulary the first search starts building
	for _, q := range queries {
		for range 3 {
			f.search(escape(q.query))
		}
	}
	for _, q := range queries {
		var all, chat []float64
		for range runs {
			started := time.Now()
			f.search(escape(q.query))
			all = append(all, float64(time.Since(started).Microseconds())/1000)
			started = time.Now()
			status, _ := f.call(f.owner, "GET", f.uri("/search?q="+escape(q.query)+"&section=chat"), nil)
			if status != http.StatusOK {
				t.Fatalf("chat %s: %d", q.name, status)
			}
			chat = append(chat, float64(time.Since(started).Microseconds())/1000)
		}
		t.Logf("%-12s %10.1f %10.1f %10.1f %10.1f", q.name, percentile(all, 50), percentile(all, 95),
			percentile(chat, 50), percentile(chat, 95))
	}
}

// xorshift is a small deterministic generator for the benchmark's text.
type xorshift uint64

func (r *xorshift) next() uint64 {
	*r ^= *r << 13
	*r ^= *r >> 7
	*r ^= *r << 17
	return uint64(*r)
}
