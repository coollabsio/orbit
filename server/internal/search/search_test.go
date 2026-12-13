package search_test

// ⌘K's search (`GET /search`) over tasks, docs, chat and people, its looser tiers, access rules, and the backfill
// of the unified indexes (port of apps/server/tests/unified_search.rs).

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/search"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func TestOneSearchFindsTasksDocsChatAndPeople(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		task := f.task("Fix the login loop", "Users bounce between pages")
		page := f.page(f.owner, map[string]any{"title": "Login runbook"}, "Reset the login cookie first")
		general := f.general()
		message := f.message(general, "the login fix is live")

		results := f.search("login")
		if !has(results, "task", task) || !has(results, "page", page) || !has(results, "message", message) {
			t.Fatalf("login: %s", show(results))
		}
		if get(results, "corrected") != nil {
			t.Fatalf("corrected: %s", show(results))
		}
		// The title that is the query leads.
		if len(get(results, "top").([]any)) > 3 {
			t.Fatalf("top: %s", show(results))
		}

		// A title starting with the words beats a body match; word forms count.
		results = f.search("login%20run")
		if all := found(results); len(all) == 0 || all[0] != (hit{"page", page}) {
			t.Fatalf("login run: %s", show(results))
		}
		results = f.search("bouncing")
		if !has(results, "task", task) {
			t.Fatalf("word forms: %s", show(results))
		}

		// People by name, and an identifier finds its task.
		results = f.search("olivia")
		if !slices.ContainsFunc(found(results), func(h hit) bool { return h.kind == "person" }) {
			t.Fatalf("olivia: %s", show(results))
		}
		number := f.integer("SELECT number FROM tasks WHERE id = $1", task)
		key := f.text("SELECT project_key FROM projects WHERE id = $1", f.projectID)
		results = f.search(fmt.Sprintf("%s-%d", key, number))
		if all := found(results); len(all) == 0 || all[0] != (hit{"task", task}) {
			t.Fatalf("identifier: %s", show(results))
		}

		// One tab: that kind only.
		status, results := f.call(f.owner, "GET", f.uri("/search?q=login&section=docs"), nil)
		if status != http.StatusOK {
			t.Fatalf("section: %d %s", status, show(results))
		}
		if len(get(results, "top").([]any)) != 0 {
			t.Fatalf("section top: %s", show(results))
		}
		sections := get(results, "sections").([]any)
		if len(sections) != 1 || get(sections[0], "kind") != "docs" {
			t.Fatalf("sections: %s", show(results))
		}
	})
}

func TestLooserTiersFindAnyWordAndTypos(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		task := f.task("Deployment checklist", "")

		// Not every word matches: any word does.
		results := f.search("deployment%20banana")
		if !has(results, "task", task) || get(results, "corrected") != nil {
			t.Fatalf("any word: %s", show(results))
		}

		// A typo: the corrected words find it, and the answer says what was searched.
		results = f.search("deploymnet")
		if !has(results, "task", task) || get(results, "corrected") != "deployment" {
			t.Fatalf("typo: %s", show(results))
		}

		// Any word already found it: the corrected words add nothing, so no correction is named.
		results = f.search("deployment%20checlist")
		if !has(results, "task", task) || get(results, "corrected") != nil {
			t.Fatalf("typo found nothing new: %s", show(results))
		}

		// Nothing close: nothing, and no correction.
		results = f.search("xylophone")
		if len(found(results)) != 0 || get(results, "corrected") != nil {
			t.Fatalf("nothing: %s", show(results))
		}
	})
}

func TestLooserTiersDoNotCountAMatchTwice(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		f.task("Deployment banana", "")
		f.task("Deployment checklist", "")

		// every word finds the first task, any word finds both: two tasks, not three
		results := f.search("deployment%20banana")
		if got := get(results, "sections", 0, "total"); get(results, "sections", 0, "kind") != "tasks" || got != float64(2) {
			t.Fatalf("total: %s", show(results))
		}
	})
}

func TestTypoCorrectionsDoNotRevealWordsTheCallerCannotSee(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		f.page(f.owner, map[string]any{"title": "Globex acquisition", "private": true}, "")
		shared := f.page(f.owner, map[string]any{"title": "Globes for the office"}, "")
		member := f.member("mia", "member")

		// "globex" is a word only in the owner's private page: for the member, it is a typo of "globes"
		results := f.searchAs(member, "globex")
		if get(results, "corrected") != "globes" || !has(results, "page", shared) {
			t.Fatalf("member: %s", show(results))
		}
	})
}

func TestResultsOnlyIncludeWhatTheCallerMayOpen(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		task := f.task("Quokka migration", "")
		privatePage := f.page(f.owner, map[string]any{"title": "Quokka diary", "private": true}, "")
		sharedPage := f.page(f.owner, map[string]any{"title": "Quokka handbook"}, "")
		general := f.general()
		message := f.message(general, "quokka sighting")
		member := f.member("mia", "member")
		guest := f.member("gus", "guest")

		results := f.searchAs(member, "quokka")
		if !has(results, "task", task) || !has(results, "page", sharedPage) || has(results, "page", privatePage) ||
			!has(results, "message", message) {
			t.Fatalf("member: %s", show(results))
		}

		// A private project the member is not in hides its tasks.
		f.exec("UPDATE projects SET private = 1 WHERE id = $1", f.projectID)
		results = f.searchAs(member, "quokka")
		if has(results, "task", task) {
			t.Fatalf("private project: %s", show(results))
		}
		if !has(f.search("quokka"), "task", task) {
			t.Fatal("the owner still finds the task")
		}

		// A guest only searches the conversations it is in: not #general, no tasks, docs or people.
		results = f.searchAs(guest, "quokka")
		if len(found(results)) != 0 {
			t.Fatalf("guest: %s", show(results))
		}
		results = f.searchAs(guest, "olivia")
		if len(found(results)) != 0 {
			t.Fatalf("guest people: %s", show(results))
		}

		// Someone who is not signed in gets a 401.
		status, _ := f.call(cookie("nobody"), "GET", f.uri("/search?q=quokka"), nil)
		if status != http.StatusUnauthorized {
			t.Fatalf("nobody: %d", status)
		}
	})
}

func TestFilterWordsNarrowEachKindAndLeaveOutWhatCannotApplyThem(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		task := f.task("Narwhal rollout", "")
		general := f.general()
		message := f.message(general, "narwhal rollout tonight")
		member := f.member("mia", "member")

		// from: the owner wrote both; another member wrote neither
		results := f.search("narwhal%20from:me")
		if !has(results, "task", task) || !has(results, "message", message) {
			t.Fatalf("from:me: %s", show(results))
		}
		results = f.search("narwhal%20from:mia@example.com")
		if len(found(results)) != 0 {
			t.Fatalf("from:mia: %s", show(results))
		}
		results = f.searchAs(member, "narwhal%20from:me")
		if len(found(results)) != 0 {
			t.Fatalf("member from:me: %s", show(results))
		}

		// in:#general is a channel: chat applies it, tasks cannot and are left out
		results = f.search("narwhal%20in:%23general")
		if !has(results, "message", message) || has(results, "task", task) {
			t.Fatalf("in:#general: %s", show(results))
		}

		// is:open is a task state: chat is left out
		results = f.search("narwhal%20is:open")
		if !has(results, "task", task) || has(results, "message", message) {
			t.Fatalf("is:open: %s", show(results))
		}
		results = f.search("narwhal%20is:done")
		if has(results, "task", task) {
			t.Fatalf("is:done: %s", show(results))
		}

		// is:mine and an assignee: of someone else name nobody: an empty result, not a failed (partial) search
		results = f.search("narwhal%20is:mine%20assignee:mia@example.com")
		if len(found(results)) != 0 || get(results, "partial") != false {
			t.Fatalf("is:mine assignee:mia: %s", show(results))
		}

		// status: a task has one status, so two different ones match nothing; the same one twice still matches
		results = f.search("narwhal%20status:backlog%20status:backlog")
		if !has(results, "task", task) {
			t.Fatalf("status:backlog twice: %s", show(results))
		}
		results = f.search("narwhal%20status:todo%20status:backlog")
		if has(results, "task", task) {
			t.Fatalf("status:todo status:backlog: %s", show(results))
		}

		// dates: before the epoch nothing, after it everything
		results = f.search("narwhal%20before:2000-01-01")
		if len(found(results)) != 0 {
			t.Fatalf("before: %s", show(results))
		}
		results = f.search("narwhal%20after:2000-01-01")
		if !has(results, "task", task) || !has(results, "message", message) {
			t.Fatalf("after: %s", show(results))
		}

		// filters alone list the newest items that pass them
		results = f.search("in:%23general")
		if !has(results, "message", message) {
			t.Fatalf("filters alone: %s", show(results))
		}

		// an in: that names no channel, project or folder stays text: the task that says it is found
		quokkalab := f.task("Move to in:quokkalab", "")
		results = f.search("in:quokkalab")
		if !has(results, "task", quokkalab) {
			t.Fatalf("in:quokkalab: %s", show(results))
		}

		// a value no filter understands stays text: chat is not left out as for a task state
		results = f.search("narwhal%20is:bogus")
		if !has(results, "message", message) {
			t.Fatalf("is:bogus: %s", show(results))
		}

		// an email names its member even when 20 earlier names hold it
		for i := range 20 {
			f.member(fmt.Sprintf("a%02d", i), "member")
			f.exec("UPDATE users SET display_name = $1 WHERE email = $2",
				fmt.Sprintf("A%02d owner@example.com", i), fmt.Sprintf("a%02d@example.com", i))
		}
		results = f.search("narwhal%20from:owner@example.com")
		if !has(results, "task", task) || !has(results, "message", message) {
			t.Fatalf("from:owner@example.com: %s", show(results))
		}
	})
}

func TestPlainWordsOfferFiltersWithoutApplyingThem(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		task := f.task("Otter report", "")
		results := f.search("otter%20from%20oliv")
		want := map[string]any{"label": "From Olivia Owner", "token": "from:owner@example.com",
			"replace": map[string]any{"start": 6.0, "end": 15.0}}
		if !reflect.DeepEqual(get(results, "suggestions", 0), want) {
			t.Fatalf("from oliv: %s", show(results))
		}
		// offered, not applied: "from" and "oliv" are still words of the search, so nothing matches every word,
		// and the task comes from the looser tier
		if !has(results, "task", task) {
			t.Fatalf("looser tier: %s", show(results))
		}

		results = f.search("otter%20last%20week")
		token, _ := get(results, "suggestions", 0, "token").(string)
		if !strings.HasPrefix(token, "after:") || get(results, "suggestions", 0, "label") != "Last 7 days" {
			t.Fatalf("last week: %s", show(results))
		}

		results = f.search("otter%20in%20gen")
		if get(results, "suggestions", 0, "token") != "in:#general" {
			t.Fatalf("in gen: %s", show(results))
		}

		// a filter already written is not offered again
		results = f.search("otter%20from:me")
		if !reflect.DeepEqual(get(results, "suggestions"), []any{}) {
			t.Fatalf("written: %s", show(results))
		}

		// a guest is offered no members or tasks filters
		guest := f.member("gus", "guest")
		results = f.searchAs(guest, "otter%20from%20oliv%20overdue")
		if !reflect.DeepEqual(get(results, "suggestions"), []any{}) {
			t.Fatalf("guest: %s", show(results))
		}
	})
}

func TestRecentItemsListWhatWasOpenedNewestFirstAndOnlyWhatMayBeOpened(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		task := f.task("Puffin census", "")
		general := f.general()
		visit := func(kind, itemID string) {
			t.Helper()
			status, body := f.call(f.owner, "POST", f.uri("/search/visits"), map[string]any{"kind": kind, "id": itemID})
			if status != http.StatusNoContent {
				t.Fatalf("visit: %d %s", status, show(body))
			}
		}
		ids := func(recent any) []string {
			out := []string{}
			for _, item := range get(recent, "items").([]any) {
				out = append(out, get(item, "id").(string))
			}
			return out
		}
		visit("task", task)
		// the clock has millisecond steps: keep the order clear
		time.Sleep(5 * time.Millisecond)
		visit("conversation", general)
		status, recent := f.call(f.owner, "GET", f.uri("/search/recent"), nil)
		if status != http.StatusOK || !reflect.DeepEqual(ids(recent), []string{general, task}) {
			t.Fatalf("recent: %d %s", status, show(recent))
		}

		// a visit again moves it first, and stays one row
		time.Sleep(5 * time.Millisecond)
		visit("task", task)
		_, recent = f.call(f.owner, "GET", f.uri("/search/recent?limit=1"), nil)
		if !reflect.DeepEqual(ids(recent), []string{task}) {
			t.Fatalf("again: %s", show(recent))
		}

		// a task that is gone is left out
		f.exec("UPDATE tasks SET deleted_at = 1 WHERE id = $1", task)
		_, recent = f.call(f.owner, "GET", f.uri("/search/recent"), nil)
		if strings.Contains(show(recent), task) {
			t.Fatalf("gone: %s", show(recent))
		}

		// another member's list is their own
		member := f.member("mia", "member")
		_, theirs := f.call(member, "GET", f.uri("/search/recent"), nil)
		if !reflect.DeepEqual(get(theirs, "items"), []any{}) {
			t.Fatalf("theirs: %s", show(theirs))
		}

		// bad input
		status, _ = f.call(f.owner, "POST", f.uri("/search/visits"), map[string]any{"kind": "planet", "id": task})
		if status < 400 || status > 499 {
			t.Fatalf("planet: %d", status)
		}
		status, _ = f.call(f.owner, "GET", f.uri("/search/recent?limit=99"), nil)
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("limit=99: %d", status)
		}
	})
}

func TestTheBackfillIndexesOlderItemsOnce(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		task := f.task("Walrus inventory", "count the tusks")
		page := f.page(f.owner, map[string]any{"title": "Walrus facts"}, "they like ice")
		general := f.general()
		message := f.message(general, "walrus spotted")
		// As if these were written before the indexes existed.
		for _, table := range []string{"search_tasks", "search_task_comments", "search_pages", "search_page_comments",
			"search_chat"} {
			f.exec("DELETE FROM " + table)
		}
		f.exec("DELETE FROM search_rows")
		f.exec("UPDATE search_fill SET done = 0, cursor = ''")
		// Until a source is filled, its search uses the older index: still found.
		if !has(f.search("walrus"), "page", page) {
			t.Fatal("the older page index still finds the page")
		}

		for round := range 2 {
			for {
				indexed, err := search.FillBatchOnce(context.Background(), database)
				if err != nil {
					t.Fatal(err)
				}
				if indexed == 0 {
					break
				}
			}
			if undone := f.integer("SELECT COUNT(*) FROM search_fill WHERE done = 0"); undone != 0 {
				t.Fatalf("round %d: %d sources undone", round, undone)
			}
			results := f.search("walrus")
			if !has(results, "task", task) || !has(results, "page", page) || !has(results, "message", message) {
				t.Fatalf("round %d: %s", round, show(results))
			}
			// Running it again indexes nothing twice.
			if all := found(results); len(all) != 3 {
				t.Fatalf("round %d: %s", round, show(results))
			}
			if !has(f.search("tusks"), "task", task) {
				t.Fatalf("round %d: tusks", round)
			}
			f.exec("UPDATE search_fill SET done = 0, cursor = ''")
		}
	})
}

func TestTheQuickSearchFindsTasksByWordsCommentsAndID(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		login := f.task("Login page", "")
		other := f.task("Billing", "the invoice layout")
		commented := f.task("Onboarding", "")
		status, comment := f.call(f.owner, "POST", f.uri("/tasks/"+commented+"/comments"),
			map[string]any{"body": "needs a page for login errors"})
		if status < 200 || status > 299 {
			t.Fatalf("comment: %d %s", status, show(comment))
		}
		ids := func(value any) []string {
			out := []string{}
			for _, value := range get(value, "ids").([]any) {
				out = append(out, value.(string))
			}
			slices.Sort(out)
			return out
		}
		status, matching := f.call(f.owner, "GET", f.uri("/search/task-ids?q=login"), nil)
		if status != http.StatusOK {
			t.Fatalf("task-ids: %d %s", status, show(matching))
		}
		expected := []string{login, commented}
		slices.Sort(expected)
		if got := ids(matching); !reflect.DeepEqual(got, expected) || get(matching, "complete") != true {
			t.Fatalf("login: got %v (complete %v), want %v", got, get(matching, "complete"), expected)
		}
		// words in any order
		_, matching = f.call(f.owner, "GET", f.uri("/search/task-ids?q=layout%20invoice"), nil)
		if got := ids(matching); !reflect.DeepEqual(got, []string{other}) {
			t.Fatalf("layout invoice: got %v, want %v", got, []string{other})
		}
	})
}

// A task picker's `tasks_only`: comments, projects and pull requests leave the Tasks section before its limit, so
// many matching comments cannot push out a task whose description holds the word once.
func TestTasksOnlyKeepsTasksBeforeTheSectionLimit(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		chatty := f.task("Alpha", "")
		for range 31 {
			status, comment := f.call(f.owner, "POST", f.uri("/tasks/"+chatty+"/comments"), map[string]any{"body": "deploy"})
			if status < 200 || status > 299 {
				t.Fatalf("comment: %d %s", status, show(comment))
			}
		}
		quiet := f.task("Beta", strings.Repeat("some other words here ", 40)+"then deploy")

		status, results := f.call(f.owner, "GET", f.uri("/search?q=deploy&section=tasks&tasks_only=true"), nil)
		if status != http.StatusOK {
			t.Fatalf("tasks_only: %d %s", status, show(results))
		}
		kinds := map[string]bool{}
		for _, section := range get(results, "sections").([]any) {
			for _, item := range get(section, "items").([]any) {
				kinds[get(item, "kind").(string)] = true
			}
		}
		if !reflect.DeepEqual(kinds, map[string]bool{"task": true}) || !has(results, "task", quiet) {
			t.Fatalf("tasks_only: %s", show(results))
		}
	})
}

// ⌘K's project chip sends `project:<id>`: it names one project even when another project is named as its key.
func TestProjectFilterByIDNamesOneProject(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ours := f.task("Narwhal migration", "")
		key := f.text("SELECT project_key FROM projects WHERE id = $1", f.projectID)
		status, other := f.call(f.owner, "POST", f.uri("/projects"), map[string]any{"key": "ZZQ", "name": key, "color": "#000000"})
		if status != http.StatusCreated {
			t.Fatalf("create project: %d %s", status, show(other))
		}
		otherID := get(other, "id").(string)
		statusID := f.text("SELECT id FROM task_statuses WHERE project_id = $1 ORDER BY position LIMIT 1", otherID)
		status, theirs := f.call(f.owner, "POST", f.uri("/tasks"), map[string]any{"project_id": otherID, "status_id": statusID, "title": "Narwhal cleanup"})
		if status != http.StatusCreated {
			t.Fatalf("create task: %d %s", status, show(theirs))
		}

		// the key also matches the other project's name
		results := f.search("narwhal%20in:" + key)
		if !has(results, "task", ours) || !has(results, "task", get(theirs, "id").(string)) {
			t.Fatalf("in:%s: %s", key, show(results))
		}
		results = f.search("narwhal%20project:" + f.projectID)
		if !has(results, "task", ours) || has(results, "task", get(theirs, "id").(string)) {
			t.Fatalf("project:<id>: %s", show(results))
		}
	})
}

func TestPeopleSaysMoreWhenItsCandidatesLeaveMatchesOut(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		// the All tab reads 15 people (3 × its 5 per section)
		for index := range 15 {
			f.member(fmt.Sprintf("Zephyr %02d", index), "member")
		}
		people := func() any {
			for _, section := range get(f.search("zephyr"), "sections").([]any) {
				if get(section, "kind") == "people" {
					return section
				}
			}
			return nil
		}
		if section := people(); get(section, "total") != float64(15) || get(section, "more") != false {
			t.Fatalf("15 people: %s", show(section))
		}
		f.member("Zephyr 15", "member")
		if section := people(); get(section, "total") != float64(15) || get(section, "more") != true {
			t.Fatalf("16 people: %s", show(section))
		}
	})
}
