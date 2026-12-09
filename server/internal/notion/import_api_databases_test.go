package notion

// Import API tests: the read-only cloud workspace and the database fixture
// (testdata/import/databases.json).

import (
	"net/http"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/billing"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
)

func TestImportAnImportIntoAReadOnlyCloudWorkspaceStops(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		importID := h.scanned(h.owner)
		h.start(h.owner, importID, obj{"selection": obj{"all": true}})
		before := h.pageCount()
		// Not the exempt root workspace and past its trial, so without a subscription it is read-only.
		h.exec("UPDATE workspaces SET created_at = 0, trial_started_at = 0, billing_exempt = 0 WHERE id = $1",
			h.workspaceID)
		restoreBillingHooks(t)
		billing.New(config.BillingConfig{SecretKey: "sk_test_unused", WebhookSecret: "whsec_unused",
			Trial: config.DefaultTrial()}, h.database, jobs.NewJobStore(h.database), "https://orbit.test").SetHooks()
		h.runImport(importID)
		view := h.detail(h.owner, importID)
		iaSame(t, iaAt(view, "status"), `"failed"`)
		iaSame(t, iaAt(view, "error"),
			`"The import stopped because the workspace is read-only: it has no active subscription."`)
		iaExpect(t, !h.tokenStored(importID), "the token stays")
		iaExpect(t, h.pageCount() == before, "pages %d, want %d", h.pageCount(), before)
	})
}

// restoreBillingHooks puts back the self-hosted hooks that Billing.SetHooks replaces when the test ends.
func restoreBillingHooks(t *testing.T) {
	ensure, collab, readOnly, write := hooks.EnsureTrialCapacity, hooks.CollabReadOnly, hooks.WorkspaceReadOnly,
		hooks.WriteAccess
	count, remember, emails, cancel := hooks.CountTrials, hooks.RememberTrial, hooks.EnqueueCustomerEmails,
		hooks.CancelSubscriptionOnDelete
	t.Cleanup(func() {
		hooks.EnsureTrialCapacity, hooks.CollabReadOnly, hooks.WorkspaceReadOnly, hooks.WriteAccess = ensure, collab,
			readOnly, write
		hooks.CountTrials, hooks.RememberTrial, hooks.EnqueueCustomerEmails, hooks.CancelSubscriptionOnDelete = count,
			remember, emails, cancel
	})
}

const (
	iaHome       = "a0000000-0000-4000-8000-000000000010"
	iaCoverageDB = "d0000000-0000-4000-8000-000000000002"
	iaCoverageDS = "d5000000-0000-4000-8000-000000000002"
	iaInlineDB   = "d0000000-0000-4000-8000-000000000003"
	iaMultiA     = "d5000000-0000-4000-8000-000000000004"
	iaMultiB     = "d5000000-0000-4000-8000-000000000005"
)

var iaCoverageRows = []string{
	"c1000000-0000-4000-8000-000000000001",
	"c1000000-0000-4000-8000-000000000002",
	"c1000000-0000-4000-8000-000000000003",
}

// imported is a database detail with properties and values by name.
type imported struct {
	t      *testing.T
	detail any
}

func (h *importHarness) imported(importID, notionID string) imported {
	return imported{t: h.t, detail: h.databaseDetail(h.orbitID(importID, notionID))}
}

func (d imported) property(name string) any {
	d.t.Helper()
	for _, property := range iaList(iaAt(d.detail, "properties")) {
		if iaAt(property, "name") == name {
			return property
		}
	}
	d.t.Fatalf("no property %s", name)
	return nil
}

func (d imported) names() []string {
	names := []string{}
	for _, property := range iaList(iaAt(d.detail, "properties")) {
		names = append(names, iaAt(property, "name").(string))
	}
	return names
}

func (d imported) option(property, name string) any {
	d.t.Helper()
	for _, option := range iaList(iaAt(d.property(property), "config", "options")) {
		if iaAt(option, "name") == name {
			return option
		}
	}
	d.t.Fatalf("no option %s", name)
	return nil
}

func (d imported) value(row, property string) any {
	d.t.Helper()
	for _, candidate := range iaList(iaAt(d.detail, "rows")) {
		if iaAt(candidate, "id") == row {
			return iaAt(candidate, "values", iaAt(d.property(property), "id").(string))
		}
	}
	d.t.Fatalf("no row %s", row)
	return nil
}

func (d imported) views() []string {
	names := []string{}
	for _, view := range iaList(iaAt(d.detail, "views")) {
		names = append(names, iaAt(view, "name").(string))
	}
	return names
}

func TestImportDatabasesImportWithTypedPropertiesValuesAndViews(t *testing.T) {
	eachImportBackend(t, true, func(t *testing.T, h *importHarness) {
		importID := h.scanned(h.owner)
		tree := h.detailWithTree(h.owner, importID)
		node := func(notionID string) any {
			for _, node := range iaList(iaAt(tree, "tree", "nodes")) {
				if iaAt(node, "notion_id") == notionID {
					return node
				}
			}
			t.Fatalf("no node %s", notionID)
			return nil
		}
		iaSame(t, iaAt(node(iaMultiA), "kind"), `"database"`, "one node per data source")
		iaSame(t, iaAt(node(iaMultiB), "title"), `"Beta source"`)
		iaSame(t, iaAt(node(iaInlineDB), "parent_id"), iaQuote(iaHome))
		status, started := h.start(h.owner, importID, obj{
			"selection":   obj{"notion_ids": []string{iaHome, iaCoverageDB, iaMultiA, iaMultiB}},
			"destination": obj{"private": true}})
		iaStatus(t, status, http.StatusOK, started)
		h.runImport(importID)
		view := h.detail(h.owner, importID)
		iaSame(t, iaAt(view, "status"), `"completed"`, iaText(view))
		iaSame(t, iaAt(view, "progress", "failed"), `0`, iaText(view))
		report := iaAt(view, "report")
		iaSame(t, iaAt(report, "databases_imported"), `4`)
		iaSame(t, iaAt(report, "rows_truncated"), `0`)
		iaSame(t, iaAt(report, "skipped"), `{"property:button": 1, "property:place": 1, "property:verification": 1}`)
		iaSame(t, iaAt(report, "lossy"), `{"files_dropped": 1, "invalid_values": 1, "number_format": 1,
			"people_as_text": 1, "relation_titles": 1, "unmatched_people": 26, "view_filter": 1, "view_sort": 1,
			"views_unavailable": 1}`)

		coverage := h.imported(importID, iaCoverageDB)
		iaSame(t, iaAt(coverage.detail, "database", "title"), `"Coverage"`)
		names := coverage.names()
		iaExpect(t, len(names) == 25, "%q", names)
		// The first view's columns lead.
		iaStrings(t, names[:4], "Name", "Stage", "Notes", "Attachments")
		var types []any
		for _, name := range []string{"Notes", "Estimate", "Budget", "Ratio", "Coins", "Stage", "Tags", "State",
			"Due", "Owner", "Done", "Link", "Email", "Phone", "Attachments", "Created", "Edited", "Creator", "Editor",
			"Double", "Sum", "Related", "Related (titles)", "Ticket"} {
			property := coverage.property(name)
			types = append(types, []any{name, iaAt(property, "type"), iaAt(property, "config", "format")})
		}
		iaSame(t, types, `[["Notes", "text", null], ["Estimate", "number", "number"],
			["Budget", "number", "currency"], ["Ratio", "number", "percent"], ["Coins", "number", "number"],
			["Stage", "select", null], ["Tags", "multi_select", null], ["State", "status", null],
			["Due", "date", null], ["Owner", "person", null], ["Done", "checkbox", null], ["Link", "url", null],
			["Email", "email", null], ["Phone", "phone", null], ["Attachments", "files", null],
			["Created", "date", null], ["Edited", "date", null], ["Creator", "person", null],
			["Editor", "text", null], ["Double", "formula", null], ["Sum", "rollup", null],
			["Related", "relation", null], ["Related (titles)", "text", null], ["Ticket", "unique_id", null]]`)
		iaSame(t, iaAt(coverage.property("Budget"), "config", "currency"), `"USD"`)
		iaSame(t, iaAt(coverage.option("Stage", "Idea"), "color"), `"gray"`)
		iaSame(t, iaAt(coverage.option("Stage", "Building"), "color"), `"blue"`)
		iaSame(t, iaAt(coverage.option("Tags", "odd"), "color"), `"default"`,
			"names are trimmed, unknown colors become default")
		var groups []any
		for _, option := range iaList(iaAt(coverage.property("State"), "config", "options")) {
			groups = append(groups, []any{iaAt(option, "name"), iaAt(option, "group")})
		}
		iaSame(t, groups, `[["Not started", "todo"], ["In progress", "in_progress"], ["In review", "in_progress"],
			["Done", "done"]]`)

		owner := h.ownerID.String()
		var rows []string
		for _, notionID := range iaCoverageRows {
			rows = append(rows, h.orbitID(importID, notionID))
		}
		var order []string
		for _, row := range iaList(iaAt(coverage.detail, "rows")) {
			order = append(order, iaAt(row, "id").(string))
		}
		// Rows keep Notion's order.
		iaStrings(t, order, rows...)
		one := rows[0]
		stageIdea := iaText(iaAt(coverage.option("Stage", "Idea"), "id"))
		for _, c := range []struct{ property, want string }{
			{"Notes", `"note one"`},
			{"Estimate", `3.0`},
			{"Budget", `12.5`},
			{"Ratio", `0.25`},
			{"Coins", `0.001`},
			{"Stage", stageIdea},
			{"Tags", "[" + iaText(iaAt(coverage.option("Tags", "bug"), "id")) + "," +
				iaText(iaAt(coverage.option("Tags", "docs"), "id")) + "]"},
			{"State", iaText(iaAt(coverage.option("State", "In review"), "id"))},
			{"Due", `{"start": "2026-11-09T13:00:00Z", "end": null}`},
			{"Owner", `[` + iaQuote(owner) + `]`},
			{"Done", `true`},
			{"Link", `"https://example.com/1"`},
			{"Email", `"one@example.com"`},
			{"Phone", `"+36 1 234 567"`},
			{"Created", `{"start": "2026-11-01T10:00:00Z", "end": null}`},
			{"Edited", `{"start": "2026-11-02T11:30:00Z", "end": null}`},
			{"Creator", `[` + iaQuote(owner) + `]`},
			{"Editor", `"Importer bot"`},
			{"Double", `6.0`},
			{"Sum", `4.0`},
			{"Related", `[` + iaQuote(rows[1]) + `]`},
			{"Related (titles)", `"Home"`},
			{"Ticket", `1`},
		} {
			iaSame(t, coverage.value(one, c.property), c.want, c.property)
		}
		attachments := coverage.value(one, "Attachments")
		fileID, _ := iaAt(attachments, 0, "file_id").(string)
		// The hosted file imports as a file of the row; the external link is dropped.
		iaSame(t, attachments, `[{"file_id": `+iaQuote(fileID)+`, "name": "photo.png"}]`)
		status, bytes := h.callRaw(h.owner, "GET", "/api/v1/workspaces/"+h.workspaceID+"/pages/"+one+"/files/"+fileID,
			nil)
		iaStatus(t, status, http.StatusOK, string(bytes))
		iaExpect(t, string(bytes) == string(iaPNG), "file bytes %q", bytes)
		two := rows[1]
		iaSame(t, coverage.value(two, "Link"), `null`, "not a URL: left out")
		iaSame(t, coverage.value(two, "Done"), `null`)
		iaSame(t, coverage.value(two, "Ticket"), `2`)
		three := rows[2]
		iaSame(t, coverage.value(three, "Owner"), `[`+iaQuote(owner)+`]`,
			"people beyond the first 25 come from the property-item endpoint")
		related, _ := coverage.value(three, "Related (titles)").(string)
		iaExpect(t, strings.HasSuffix(related, ", Home"), "26 relations: %q", related)

		iaStrings(t, coverage.views(), "All", "Board", "Either", "Calendar")
		all := iaAt(coverage.detail, "views", 0, "config")
		idOf := func(name string) string { return iaText(iaAt(coverage.property(name), "id")) }
		board := iaAt(coverage.detail, "views", 1)
		iaSame(t, iaAt(board, "type"), `"board"`)
		// The board groups by its Notion people property, in lanes by its sub-group.
		iaSame(t, []any{iaAt(board, "config", "group_by"), iaAt(board, "config", "sub_group_by"),
			iaAt(board, "config", "hide_empty_groups")}, `[`+idOf("Owner")+`,`+idOf("Stage")+`, true]`)
		iaSame(t, iaAt(board, "config", "card_properties"), `[`+idOf("Tags")+`]`)
		calendar := iaAt(coverage.detail, "views", 3)
		// A calendar keeps its date property and its week range.
		iaSame(t, []any{iaAt(calendar, "type"), iaAt(calendar, "config", "date_property_id"),
			iaAt(calendar, "config", "calendar_mode")}, `["calendar", `+idOf("Due")+`, "week"]`)
		iaSame(t, iaAt(all, "sorts"), `[{"property_id": `+idOf("Estimate")+`, "direction": "desc"}]`)
		iaSame(t, iaAt(all, "filter"), `{"op": "and", "children": [
			{"property_id": `+idOf("Stage")+`, "operator": "is", "value": [`+stageIdea+`]},
			{"property_id": `+idOf("Done")+`, "operator": "is", "value": true},
			{"property_id": `+idOf("State")+`, "operator": "is",
			 "value": [`+iaText(iaAt(coverage.option("State", "In progress"), "id"))+`]}]}`)
		iaSame(t, iaAt(all, "columns", 0), `{"property_id": `+idOf("Name")+`, "width": 320, "hidden": false}`)
		iaSame(t, iaAt(all, "columns", 1, "width"), `32`, "widths are clamped")
		iaSame(t, iaAt(all, "columns", 2, "hidden"), `true`)
		iaSame(t, iaAt(all, "wrap_cells"), `true`)
		// A two-level OR maps intact.
		iaSame(t, iaAt(coverage.detail, "views", 2, "config", "filter"), `{"op": "or", "children": [
			{"property_id": `+idOf("Done")+`, "operator": "is", "value": true},
			{"op": "and", "children": [
				{"property_id": `+idOf("Estimate")+`, "operator": ">", "value": 2.0},
				{"property_id": `+idOf("Stage")+`, "operator": "is", "value": [`+stageIdea+`]}]}]}`)

		_, rowPage := h.page(h.owner, one)
		iaSame(t, iaAt(rowPage, "content", 0, "type"), `"paragraph"`)
		iaExpect(t, strings.Contains(iaText(iaAt(rowPage, "content", 0)), "Row body"), "row page %s",
			iaText(iaAt(rowPage, "content")))

		home := h.orbitID(importID, iaHome)
		inlineID := h.orbitID(importID, iaInlineDB)
		_, homePage := h.page(h.owner, home)
		var blocks []string
		for _, block := range iaList(iaAt(homePage, "content")) {
			blocks = append(blocks, iaAt(block, "type").(string))
		}
		// Only the inline database shows its views; the full-page one is a page link.
		iaStrings(t, blocks, "paragraph", "database", "page", "paragraph")
		iaSame(t, iaAt(homePage, "content", 1, "props"), `{"databaseId": `+iaQuote(inlineID)+`, "linkId": ""}`)
		multi := h.orbitID(importID, iaMultiA)
		iaSame(t, iaAt(homePage, "content", 2, "props"), `{"pageId": `+iaQuote(multi)+`}`,
			"a database with several data sources links to the first")
		_, inlinePage := h.page(h.owner, inlineID)
		iaSame(t, iaAt(inlinePage, "parent_id"), iaQuote(home))
		inline := h.imported(importID, iaInlineDB)
		iaStrings(t, inline.views(), "Table") // no views from Notion: a default table
		inlineRow := h.orbitID(importID, "c2000000-0000-4000-8000-000000000001")
		iaSame(t, inline.value(inlineRow, "Count"), `7.0`)

		alpha, beta := h.imported(importID, iaMultiA), h.imported(importID, iaMultiB)
		iaSame(t, iaAt(alpha.detail, "database", "title"), `"Alpha source"`)
		iaSame(t, iaAt(beta.detail, "database", "title"), `"Beta source"`)
		iaStrings(t, alpha.views(), "Only A")
		iaStrings(t, beta.views(), "Table")
		iaSame(t, iaAt(alpha.detail, "rows", 0, "title"), `"From A"`)
		iaSame(t, iaAt(beta.detail, "rows", 0, "title"), `"From B"`)
		partner, partnerOf := alpha.property("Partner"), beta.property("Partner of")
		alphaID, betaID := h.orbitID(importID, iaMultiA), h.orbitID(importID, iaMultiB)
		for _, pair := range []struct {
			property any
			target   string
		}{{partner, betaID}, {partnerOf, alphaID}} {
			iaSame(t, iaAt(pair.property, "type"), `"relation"`)
			iaSame(t, iaAt(pair.property, "config", "database_id"), iaQuote(pair.target))
		}
		// A dual property becomes one two-way pair.
		iaSame(t, iaAt(partner, "config", "synced_property_id"), iaText(iaAt(partnerOf, "id")))
		iaSame(t, iaAt(partnerOf, "config", "synced_property_id"), iaText(iaAt(partner, "id")))
		iaExpect(t, iaText(iaAt(partner, "config", "primary")) != iaText(iaAt(partnerOf, "config", "primary")),
			"one side is primary: %s %s", iaText(iaAt(partner, "config")), iaText(iaAt(partnerOf, "config")))
		fromA := h.orbitID(importID, "c3000000-0000-4000-8000-000000000001")
		fromB := h.orbitID(importID, "c3000000-0000-4000-8000-000000000002")
		iaSame(t, alpha.value(fromA, "Partner"), `[`+iaQuote(fromB)+`]`)
		iaSame(t, beta.value(fromB, "Partner of"), `[`+iaQuote(fromA)+`]`)
		// Every link was inside: no titles property.
		iaStrings(t, alpha.names(), "Name", "Partner")
		iaStrings(t, beta.names(), "Name", "Partner of")
	})
}

func TestImportADatabaseImportResumesItsRowsAfterACrash(t *testing.T) {
	eachImportBackend(t, true, func(t *testing.T, h *importHarness) {
		importID := h.scanned(h.owner)
		h.start(h.owner, importID, obj{"selection": obj{"notion_ids": []string{iaCoverageDB}}})
		h.interruptedImport(importID, "query:"+iaCoverageDS, false)
		coverage := h.imported(importID, iaCoverageDB)
		iaSame(t, iaAt(coverage.detail, "rows"), `[]`, "stopped after the database")

		h.runImport(importID)
		view := h.detail(h.owner, importID)
		iaSame(t, iaAt(view, "status"), `"completed"`, iaText(view))
		iaSame(t, iaAt(view, "report", "databases_imported"), `1`, "counted once")
		coverage = h.imported(importID, iaCoverageDB)
		iaExpect(t, len(coverage.names()) == 24, "the schema is not created twice: %q", coverage.names())
		iaExpect(t, len(iaList(iaAt(coverage.detail, "rows"))) == 3, "rows %s", iaText(iaAt(coverage.detail, "rows")))
		one := h.orbitID(importID, iaCoverageRows[0])
		iaSame(t, coverage.value(one, "Stage"), iaText(iaAt(coverage.option("Stage", "Idea"), "id")),
			"the resumed rows find the options of the first attempt")
		iaSame(t, coverage.value(one, "Owner"), `[`+iaQuote(h.ownerID.String())+`]`)
		iaExpect(t, h.fake.hitsOf("query:"+iaCoverageDS) == 2, "queries %d", h.fake.hitsOf("query:"+iaCoverageDS))
	})
}
