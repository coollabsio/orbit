package publicapi_test

// GET /search: ⌘K's search over everything for a token, in each section its read scopes cover.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// sectionKinds are the kinds of a search result's sections.
func sectionKinds(t *testing.T, r response) []string {
	t.Helper()
	sections, ok := r.body["sections"].([]any)
	if !ok {
		t.Fatalf("no sections: %d %s", r.status, r.raw)
	}
	kinds := make([]string, 0, len(sections))
	for _, section := range sections {
		kinds = append(kinds, section.(map[string]any)["kind"].(string))
	}
	return kinds
}

func TestSearchCoversTheTokensReadScopesAndApprovedProjects(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := contentSetup(t, database)
		other := f.createProject("Other", "OTH")
		writer := f.token(f.owner, nil, apitokens.TasksRead, apitokens.TasksWrite)
		task := f.createTask(writer, f.project.ID, "Approved task")
		otherTask := f.createTask(writer, other.ID, "Secret task")

		tasksOnly := f.token(f.owner, []id.ID{f.project.ID}, apitokens.TasksRead)
		found := tasksOnly.call("GET", f.base+"/search?q=task", "")
		if found.status != http.StatusOK {
			t.Fatalf("search: %d %s", found.status, found.raw)
		}
		if !strings.Contains(found.raw, task) || strings.Contains(found.raw, otherTask) {
			t.Fatalf("search finds %s", found.raw)
		}
		// tasks and people only: docs and chat need their scopes
		for _, kind := range sectionKinds(t, found) {
			if kind != "tasks" && kind != "people" {
				t.Errorf("a tasks:read token searches %s: %s", kind, found.raw)
			}
		}
		docs := tasksOnly.call("GET", f.base+"/search?q=task&section=docs", "")
		if docs.status != http.StatusOK {
			t.Fatalf("docs section: %d %s", docs.status, docs.raw)
		}
		if kinds := sectionKinds(t, docs); len(kinds) != 0 {
			t.Errorf("docs section without docs:read: %s", docs.raw)
		}

		// a filter word narrows it; one no section can apply finds nothing
		done := tasksOnly.call("GET", f.base+"/search?q=task%20is:done", "")
		if strings.Contains(done.raw, task) {
			t.Errorf("is:done finds the open task: %s", done.raw)
		}

		// A service account gets tasks and people only, in its approved projects.
		service := f.serviceToken(apitokens.TasksRead)
		bot := service.call("GET", f.base+"/search?q=task", "")
		if bot.status != http.StatusOK || !strings.Contains(bot.raw, task) {
			t.Fatalf("service account search: %d %s", bot.status, bot.raw)
		}
		for _, kind := range sectionKinds(t, bot) {
			if kind != "tasks" && kind != "people" {
				t.Errorf("a service account searches %s: %s", kind, bot.raw)
			}
		}

		noRead := f.token(f.owner, nil, apitokens.WorkspaceExportPersonal)
		expect(t, noRead.call("GET", f.base+"/search?q=task", ""), http.StatusForbidden, "insufficient_scope")

		long := strings.Repeat("a", 201)
		for _, path := range []string{"/search?q=" + long, "/search?q=task&utc_offset=900", "/search"} {
			if got := tasksOnly.call("GET", f.base+path, ""); got.status != http.StatusBadRequest {
				t.Errorf("%s: %d %s", path, got.status, got.raw)
			}
		}
	})
}
