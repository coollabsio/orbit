package tasks

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/searchindex"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// searchFixture is setup's workspace plus a private project with one task the member does not see, a comment on
// d and a pull request linked to c.
type searchFixture struct {
	fixture
	private, secret, comment id.ID
}

func searchSetup(t *testing.T, database *db.Database) searchFixture {
	t.Helper()
	f := searchFixture{fixture: setup(t, database)}
	now := timestamp.Now()
	exec(t, database, "UPDATE tasks SET description = 'The flux capacitor needs a new housing' WHERE id = $1", f.c)
	f.private, f.secret, f.comment = id.New(), id.New(), id.New()
	exec(t, database, "INSERT INTO projects (id, workspace_id, name, project_key, color, private, created_at, updated_at) "+
		"VALUES ($1, $2, 'Secret Ops', 'OPS', '#445566', 1, $3, $4)", f.private, f.ws, now, now)
	status := id.New()
	exec(t, database, "INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, "+
		"position, created_at, updated_at) VALUES ($1, $2, $3, 'Todo', '', '#000000', 'unstarted', 0, $4, $5)",
		status, f.ws, f.private, now, now)
	exec(t, database, "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, creator_id, version, "+
		"created_at, updated_at) VALUES ($1, $2, $3, $4, 'Canonical secret plan', $5, 0, $6, $7)",
		f.secret, f.ws, f.private, status, f.owner, now, now)
	exec(t, database, "INSERT INTO task_comments (id, workspace_id, task_id, author_id, body, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, 'The gizmo rattles when the blocker spins', $5, $6)",
		f.comment, f.ws, f.d, f.member, now, now)
	exec(t, database, "INSERT INTO github_pull_links (workspace_id, repository, pull_number, task_id, title, url, "+
		"state, updated_at) VALUES ($1, 'acme/rocket', 482, $2, 'Fix the launch sequence', "+
		"'https://github.com/acme/rocket/pull/482', 'open', $3)", f.ws, f.c, now)
	exec(t, database, "INSERT INTO github_pull_links (workspace_id, repository, pull_number, task_id, title, url, "+
		"state, updated_at) VALUES ($1, 'acme/rocket', 482, $2, 'Fix the launch sequence', "+
		"'https://github.com/acme/rocket/pull/482', 'open', $3)", f.ws, f.d, now)
	return f
}

func parseQuery(text string) searchtext.Query { return searchtext.Parse(text, nil) }

func taskIDs(found searchindex.Found[TaskHit]) []id.ID {
	out := []id.ID{}
	for _, item := range found.Items {
		out = append(out, item.Item.ID)
	}
	return out
}

func TestSearchTasksRankedFindsWordsIdentifiersAndNumbers(t *testing.T) {
	testdb.EachBackendNamed(t, "go_search_tasks_", func(t *testing.T, database *db.Database) {
		f := searchSetup(t, database)
		ctx := context.Background()
		store := NewStore(database)
		search := func(actor id.ID, text string, mode searchtext.Mode) searchindex.Found[TaskHit] {
			t.Helper()
			found, err := store.SearchTasksRanked(ctx, f.ws, actor, parseQuery(text), nil, mode, false, 10)
			if err != nil {
				t.Fatalf("%q: %v", text, err)
			}
			return found
		}
		// A title word: the owner sees the private project's task too, the member does not.
		if got := taskIDs(search(f.owner, "canonical", searchtext.ModeAll)); !slices.Contains(got, f.c) ||
			!slices.Contains(got, f.secret) {
			t.Fatalf("owner canonical: %v", got)
		}
		if got := taskIDs(search(f.member, "canonical", searchtext.ModeAll)); !slices.Equal(got, []id.ID{f.c}) {
			t.Fatalf("member canonical: %v", got)
		}
		// A description word gives a snippet with highlights; the title has none.
		found := search(f.member, "capacitor", searchtext.ModeAll)
		if len(found.Items) != 1 || found.Items[0].Item.ID != f.c {
			t.Fatalf("capacitor: %+v", found.Items)
		}
		hit := found.Items[0].Item
		if !strings.Contains(hit.Snippet, "capacitor") || len(hit.SnippetHighlights) != 1 ||
			len(hit.TitleHighlights) != 0 || hit.ProjectKey != "ENG" || hit.ProjectName != "Engineering" {
			t.Fatalf("capacitor hit: %+v", hit)
		}
		// A prefix of the word being typed.
		if got := taskIDs(search(f.member, "capac", searchtext.ModeAll)); !slices.Equal(got, []id.ID{f.c}) {
			t.Fatalf("prefix: %v", got)
		}
		// Every word in ModeAll, any word in ModeAny.
		if got := taskIDs(search(f.member, "parent blocker ", searchtext.ModeAll)); len(got) != 0 {
			t.Fatalf("all: %v", got)
		}
		if got := taskIDs(search(f.member, "parent blocker ", searchtext.ModeAny)); len(got) != 2 ||
			!slices.Contains(got, f.a) || !slices.Contains(got, f.d) {
			t.Fatalf("any: %v", got)
		}
		// An identifier (any case) and a number find their task first, as an exact match.
		for _, text := range []string{"eng-3", "ENG-3", "#3", "3"} {
			found := search(f.member, text, searchtext.ModeAll)
			if len(found.Items) == 0 || found.Items[0].Item.ID != f.c ||
				found.Items[0].Score.Tier != searchtext.TierExact {
				t.Fatalf("%q: %+v", text, found.Items)
			}
		}
		// A task the number and the text both find counts once, also when the scorer's rows leave it out.
		exec(t, database, "UPDATE tasks SET description = 'Step 3 of the plan' WHERE id IN ($1, $2, $3, $4)",
			f.a, f.b, f.c, f.d)
		exec(t, database, "UPDATE tasks SET updated_at = 1 WHERE id = $1", f.c)
		both, err := store.SearchTasksRanked(ctx, f.ws, f.member, parseQuery("3"), nil, searchtext.ModeAll, false, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(both.Items) != 1 || both.Items[0].Item.ID != f.c || both.Total != 4 {
			t.Fatalf("number and text: %v, total %d", taskIDs(both), both.Total)
		}
		// A corrected query skips the identifier.
		corrected, err := store.SearchTasksRanked(ctx, f.ws, f.member, parseQuery("ENG-3"), nil, searchtext.ModeAll,
			true, 10)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(taskIDs(corrected), f.c) {
			t.Fatalf("corrected identifier: %v", taskIDs(corrected))
		}
		// Filters narrow, and filters without words list the newest tasks that pass them.
		filters := &searchindex.Filters{Projects: []id.ID{f.private}}
		narrowed, err := store.SearchTasksRanked(ctx, f.ws, f.owner, parseQuery("canonical"), filters,
			searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		if got := taskIDs(narrowed); !slices.Equal(got, []id.ID{f.secret}) {
			t.Fatalf("filtered: %v", got)
		}
		onlyFilters, err := store.SearchTasksRanked(ctx, f.ws, f.owner, parseQuery(""),
			&searchindex.Filters{Projects: []id.ID{f.project}}, searchtext.ModeAll, false, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(onlyFilters.Items) != 2 || onlyFilters.Total != 4 {
			t.Fatalf("filters only: %d items, total %d", len(onlyFilters.Items), onlyFilters.Total)
		}
		// No words and no filters: nothing.
		if got := search(f.member, "", searchtext.ModeAll); len(got.Items) != 0 {
			t.Fatalf("empty: %+v", got.Items)
		}
		// The grant of an API token limits the projects.
		granted, err := store.SearchTasksRanked(ctx, f.ws, f.owner, parseQuery("canonical"),
			&searchindex.Filters{Grant: []id.ID{f.project}}, searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		if got := taskIDs(granted); !slices.Equal(got, []id.ID{f.c}) {
			t.Fatalf("granted: %v", got)
		}
		// Not a member.
		if _, err := store.SearchTasksRanked(ctx, f.ws, id.New(), parseQuery("canonical"), nil, searchtext.ModeAll,
			false, 10); !errors.Is(err, access.ErrNotFound) {
			t.Fatalf("outsider: %v", err)
		}
	})
}

func TestSearchTasksRankedUsesTheTextFilterBeforeTheIndexIsFilled(t *testing.T) {
	testdb.EachBackendNamed(t, "go_search_tasks_", func(t *testing.T, database *db.Database) {
		f := searchSetup(t, database)
		ctx := context.Background()
		store := NewStore(database)
		exec(t, database, "UPDATE search_fill SET done = 0 WHERE source IN ('tasks', 'task_comments')")
		// The strict mode: the text as one phrase in the title or description.
		found, err := store.SearchTasksRanked(ctx, f.ws, f.member, parseQuery("CAPACITOR NEEDS"), nil,
			searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		if got := taskIDs(found); !slices.Equal(got, []id.ID{f.c}) {
			t.Fatalf("phrase: %v", got)
		}
		// The total counts every visible match, not only the rows the scorer reads (limit * searchRescore).
		exec(t, database, "UPDATE tasks SET description = 'A spare capacitor' WHERE id IN ($1, $2, $3)", f.a, f.b, f.d)
		counted, err := store.SearchTasksRanked(ctx, f.ws, f.member, parseQuery("capacitor"), nil,
			searchtext.ModeAll, false, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(counted.Items) != 1 || counted.Total != 4 {
			t.Fatalf("count: %d items, total %d", len(counted.Items), counted.Total)
		}
		// A task the number and the phrase both find counts once.
		exec(t, database, "UPDATE tasks SET description = 'Step 3 of the plan' WHERE id IN ($1, $2, $3, $4)",
			f.a, f.b, f.c, f.d)
		exec(t, database, "UPDATE tasks SET updated_at = 1 WHERE id = $1", f.c)
		both, err := store.SearchTasksRanked(ctx, f.ws, f.member, parseQuery("3"), nil, searchtext.ModeAll, false, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(both.Items) != 1 || both.Items[0].Item.ID != f.c || both.Total != 4 {
			t.Fatalf("number and phrase: %v, total %d", taskIDs(both), both.Total)
		}
		// The words apart are no phrase.
		found, err = store.SearchTasksRanked(ctx, f.ws, f.member, parseQuery("needs capacitor"), nil,
			searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(found.Items) != 0 {
			t.Fatalf("apart: %v", taskIDs(found))
		}
		// The looser modes find nothing yet, and comments wait for their index.
		found, err = store.SearchTasksRanked(ctx, f.ws, f.member, parseQuery("capacitor"), nil, searchtext.ModeAny,
			false, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(found.Items) != 0 {
			t.Fatalf("any: %v", taskIDs(found))
		}
		comments, err := store.SearchTaskComments(ctx, f.ws, f.member, parseQuery("gizmo"), nil, searchtext.ModeAll,
			false, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(comments.Items) != 0 {
			t.Fatalf("comments: %+v", comments.Items)
		}
	})
}

func TestSearchTaskCommentsAndMatchingTaskIDs(t *testing.T) {
	testdb.EachBackendNamed(t, "go_search_tasks_", func(t *testing.T, database *db.Database) {
		f := searchSetup(t, database)
		ctx := context.Background()
		store := NewStore(database)
		found, err := store.SearchTaskComments(ctx, f.ws, f.member, parseQuery("gizmo"), nil, searchtext.ModeAll,
			false, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(found.Items) != 1 {
			t.Fatalf("comments: %+v", found.Items)
		}
		hit := found.Items[0].Item
		if hit.CommentID != f.comment || hit.TaskID != f.d || hit.ProjectID != f.project || hit.TaskTitle != "Blocker" ||
			hit.AuthorID == nil || *hit.AuthorID != f.member || hit.Number == nil || *hit.Number != 4 ||
			!strings.Contains(hit.Snippet, "gizmo") || len(hit.SnippetHighlights) != 1 {
			t.Fatalf("comment hit: %+v", hit)
		}
		// Filters by author.
		other, err := store.SearchTaskComments(ctx, f.ws, f.member, parseQuery("gizmo"),
			&searchindex.Filters{Authors: []id.ID{f.owner}}, searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(other.Items) != 0 {
			t.Fatalf("author filter: %+v", other.Items)
		}
		// The quick search: tasks by title, then tasks by comment, each once, in that order.
		ids, complete, err := store.MatchingTaskIDs(ctx, f.ws, f.member, parseQuery("blocker"))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ids, []id.ID{f.d}) || !complete {
			t.Fatalf("blocker: %v, complete %v", ids, complete)
		}
		ids, _, err = store.MatchingTaskIDs(ctx, f.ws, f.member, parseQuery("gizmo"))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ids, []id.ID{f.d}) {
			t.Fatalf("gizmo: %v", ids)
		}
		ids, _, err = store.MatchingTaskIDs(ctx, f.ws, f.member, parseQuery("ENG-1"))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ids, []id.ID{f.a}) {
			t.Fatalf("identifier: %v", ids)
		}
		if _, _, err := store.MatchingTaskIDs(ctx, f.ws, id.New(), parseQuery("gizmo")); !errors.Is(err, access.ErrNotFound) {
			t.Fatalf("outsider: %v", err)
		}
	})
}

// More matches than the quick search returns: it says the ids are not complete, so a list keeps the tasks it
// matches itself (an older task of the view may be one the cut left out).
func TestMatchingTaskIDsSaysWhenTheMatchesAreCut(t *testing.T) {
	testdb.EachBackendNamed(t, "go_search_tasks_", func(t *testing.T, database *db.Database) {
		f := searchSetup(t, database)
		ctx := context.Background()
		now := timestamp.Now()
		for batch := 0; batch*200 <= searchindex.CAP; batch++ {
			sql := db.NewSqlBuilder("INSERT INTO tasks (id, workspace_id, project_id, status_id, title, creator_id, " +
				"version, created_at, updated_at) VALUES ")
			for row := range 200 {
				if row > 0 {
					sql.Push(", ")
				}
				sql.Push("(").PushBind(id.New().String()).Push(", ").PushBind(f.ws.String()).Push(", ").
					PushBind(f.project.String()).Push(", ").PushBind(f.open.String()).Push(", 'Launch step', ").
					PushBind(f.owner.String()).Push(", 0, ").PushBind(now).Push(", ").PushBind(now).Push(")")
			}
			if _, err := database.Pool().ExecContext(ctx, sql.SQL(), sql.Args()...); err != nil {
				t.Fatal(err)
			}
		}
		ids, complete, err := NewStore(database).MatchingTaskIDs(ctx, f.ws, f.member, parseQuery("launch"))
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != searchindex.CAP || complete {
			t.Fatalf("%d ids, complete %v", len(ids), complete)
		}
	})
}

func TestTasksByIDsKeepsVisibleLiveTasks(t *testing.T) {
	testdb.EachBackendNamed(t, "go_search_tasks_", func(t *testing.T, database *db.Database) {
		f := searchSetup(t, database)
		ctx := context.Background()
		store := NewStore(database)
		exec(t, database, "UPDATE tasks SET deleted_at = $1 WHERE id = $2", timestamp.Now(), f.b)
		hits, err := store.TasksByIDs(ctx, f.ws, f.member, []id.ID{f.a, f.b, f.secret, id.New()})
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 || hits[0].ID != f.a || hits[0].Title != "Parent" || hits[0].Number == nil ||
			*hits[0].Number != 1 {
			t.Fatalf("hits: %+v", hits)
		}
		empty, err := store.TasksByIDs(ctx, f.ws, id.New(), nil)
		if err != nil || empty == nil || len(empty) != 0 {
			t.Fatalf("empty: %v %v", empty, err)
		}
		// The JSON of a hit: null number, [] highlights.
		hits[0].Number = nil
		encoded, err := jsonx.Marshal(hits[0])
		if err != nil {
			t.Fatal(err)
		}
		want := `{"id":"` + f.a.String() + `","project_id":"` + f.project.String() + `","project_key":"ENG",` +
			`"project_name":"Engineering","number":null,"title":"Parent","status_id":"` + f.open.String() + `",` +
			`"title_highlights":[],"snippet":"","snippet_highlights":[],"updated_at":` +
			strings.TrimSpace(string(mustJSON(t, hits[0].UpdatedAt))) + `}`
		if string(encoded) != want {
			t.Fatalf("json:\n got %s\nwant %s", encoded, want)
		}
	})
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := jsonx.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestSearchProjectsAndPulls(t *testing.T) {
	testdb.EachBackendNamed(t, "go_search_tasks_", func(t *testing.T, database *db.Database) {
		f := searchSetup(t, database)
		ctx := context.Background()
		store := NewStore(database)
		projects, err := store.SearchProjects(ctx, f.ws, f.owner, parseQuery("ops"), searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(projects.Items) != 1 || projects.Items[0].Item.ID != f.private || !projects.Items[0].Item.Private ||
			projects.Items[0].Item.ProjectKey != "OPS" {
			t.Fatalf("owner projects: %+v", projects.Items)
		}
		projects, err = store.SearchProjects(ctx, f.ws, f.member, parseQuery("ops"), searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(projects.Items) != 0 {
			t.Fatalf("member sees private project: %+v", projects.Items)
		}
		projects, err = store.SearchProjects(ctx, f.ws, f.member, parseQuery("engin"), searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(projects.Items) != 1 || projects.Items[0].Item.ID != f.project ||
			len(projects.Items[0].Item.TitleHighlights) != 1 {
			t.Fatalf("engin: %+v", projects.Items)
		}
		// An exact name leads even when more names that only contain it sort before it.
		for _, name := range []string{"A Platform", "B Platform", "C Platform", "Platform"} {
			exec(t, database, "INSERT INTO projects (id, workspace_id, name, project_key, color, private, created_at, "+
				"updated_at) VALUES ($1, $2, $3, $4, '#445566', 0, 0, 0)", id.New(), f.ws, name,
				"P"+strings.ToUpper(name[:1]))
		}
		projects, err = store.SearchProjects(ctx, f.ws, f.owner, parseQuery("Platform"), searchtext.ModeAll, false, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(projects.Items) != 1 || projects.Items[0].Item.Name != "Platform" || projects.Total != 4 {
			t.Fatalf("exact project: %+v (total %d)", projects.Items, projects.Total)
		}
		// A pull request linked to two tasks shows once, by number (exact) or words.
		for _, text := range []string{"#482", "482", "launch", "rocket"} {
			pulls, err := store.SearchPulls(ctx, f.ws, f.member, parseQuery(text), searchtext.ModeAll, false, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(pulls.Items) != 1 || pulls.Items[0].Item.Number != 482 ||
				pulls.Items[0].Item.Repository != "acme/rocket" || pulls.Items[0].Item.State != "open" {
				t.Fatalf("%q: %+v", text, pulls.Items)
			}
			if exact := pulls.Items[0].Score.Tier == searchtext.TierExact; exact != strings.Contains(text, "482") {
				t.Fatalf("%q tier: %v", text, pulls.Items[0].Score)
			}
		}
		pulls, err := store.SearchPulls(ctx, f.ws, f.member, parseQuery("nothing"), searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(pulls.Items) != 0 {
			t.Fatalf("nothing: %+v", pulls.Items)
		}
		if _, err := store.SearchPulls(ctx, f.ws, id.New(), parseQuery("rocket"), searchtext.ModeAll, false,
			10); !errors.Is(err, access.ErrNotFound) {
			t.Fatalf("outsider: %v", err)
		}
	})
}

func TestSearchPullsLimitsDistinctPullRequests(t *testing.T) {
	testdb.EachBackendNamed(t, "go_search_pulls_", func(t *testing.T, database *db.Database) {
		f := searchSetup(t, database)
		now := timestamp.Now()
		// #482 gets four newer links (more than the shortlist of a limit of one); #100 is older.
		for _, task := range []id.ID{f.a, f.b} {
			exec(t, database, "INSERT INTO github_pull_links (workspace_id, repository, pull_number, task_id, title, "+
				"url, state, updated_at) VALUES ($1, 'acme/rocket', 482, $2, 'Fix the launch sequence', "+
				"'https://github.com/acme/rocket/pull/482', 'open', $3)", f.ws, task, now)
		}
		exec(t, database, "INSERT INTO github_pull_links (workspace_id, repository, pull_number, task_id, title, url, "+
			"state, updated_at) VALUES ($1, 'acme/rocket', 100, $2, 'Launch checklist', "+
			"'https://github.com/acme/rocket/pull/100', 'merged', $3)", f.ws, f.c, now-1000)
		pulls, err := NewStore(database).SearchPulls(context.Background(), f.ws, f.member, parseQuery("launch"),
			searchtext.ModeAll, false, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(pulls.Items) != 1 || pulls.Total != 2 {
			t.Fatalf("launch: total %d, %+v", pulls.Total, pulls.Items)
		}
	})
}
