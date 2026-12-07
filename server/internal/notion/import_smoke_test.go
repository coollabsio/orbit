package notion

// A smoke test of the import service against a fake Notion API: create (users/me), the notion.scan job, and the
// ready tree.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func TestImportScanBuildsTheReadyTree(t *testing.T) {
	var (
		root, child, nested = uuidN(1), uuidN(2), uuidN(3)
		row, toggle         = uuidN(4), uuidN(5)
	)
	base := serveNotion(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/users/me":
			fmt.Fprint(w, `{"object":"user","id":"u1","type":"bot","name":"Importer","bot":{"workspace_name":"Acme"}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/search":
			title := func(text string) string {
				return fmt.Sprintf(`{"title":{"id":"title","type":"title","title":[{"plain_text":%q}]}}`, text)
			}
			fmt.Fprintf(w, `{"object":"list","next_cursor":null,"has_more":false,"results":[
				{"object":"page","id":%q,"created_time":"2024-01-03T00:00:00.000Z","parent":{"type":"block_id","block_id":%q},"properties":%s},
				{"object":"page","id":%q,"created_time":"2024-01-02T00:00:00.000Z","parent":{"type":"page_id","page_id":%q},"properties":%s},
				{"object":"page","id":%q,"created_time":"2024-01-01T00:00:00.000Z","icon":{"type":"emoji","emoji":"📘"},"parent":{"type":"workspace","workspace":true},"properties":%s},
				{"object":"data_source","id":%q,"title":[{"plain_text":"Tasks"}],"properties":{},
				 "parent":{"type":"database_id","database_id":%q},"database_parent":{"type":"page_id","page_id":%q}},
				{"object":"page","id":%q,"created_time":"2024-01-04T00:00:00.000Z","parent":{"type":"data_source_id","data_source_id":%q,"database_id":%q},"properties":%s},
				{"object":"page","id":%q,"in_trash":true,"parent":{"type":"workspace","workspace":true}}]}`,
				nested, toggle, title("Nested"), child, root, title("Child"), root, title("Root"), dsID, dbID, root,
				row, dsID, dbID, title("Row"), uuidN(9))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/blocks/"+toggle:
			fmt.Fprintf(w, `{"object":"block","id":%q,"type":"toggle","toggle":{},"parent":{"type":"page_id","page_id":%q}}`,
				toggle, child)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			writeError(w, http.StatusNotFound, "object_not_found", "no")
		}
	}))
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		owner := testdb.User(t, database, "owner@example.com")
		workspace := testdb.Workspace(t, database, owner, "Acme")
		service := NewNotionImportService(database, pagefiles.NewStore(database, nil),
			NotionImportSettings{Client: testConfig(base), AppKey: &[32]byte{1, 2, 3}, MaxFileBytes: 1 << 20})

		created, err := service.Create(ctx, workspace, owner, "  ntn_test_token\n")
		if err != nil {
			t.Fatal(err)
		}
		if created.Status != StatusScanning || created.NotionWorkspaceName == nil ||
			*created.NotionWorkspaceName != "Acme" {
			t.Fatalf("created %+v", created)
		}
		var payload string
		if err := database.Pool().QueryRowContext(ctx, "SELECT payload_json FROM jobs WHERE kind = 'notion.scan'").
			Scan(&payload); err != nil {
			t.Fatal(err)
		}
		if payload != `{"import_id":"`+created.ID.String()+`"}` {
			t.Fatalf("payload %s", payload)
		}
		if _, err := service.Create(ctx, workspace, owner, "ntn_other"); err != ErrInProgress {
			t.Fatalf("second active import: %v", err)
		}

		if err := service.RunScan(ctx, created.ID, JobRun{}); err != nil {
			t.Fatal(err)
		}
		ready, err := service.Get(ctx, workspace, owner, created.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		if ready.Status != StatusReady || ready.Tree == nil {
			t.Fatalf("ready %+v", ready)
		}
		var got []string
		for _, node := range ready.Tree.Nodes {
			parent := "-"
			if node.ParentID != nil {
				parent = *node.ParentID
			}
			got = append(got, fmt.Sprintf("%s %s %s %d", node.NotionID, node.Kind, parent, node.ChildCount))
		}
		// Parents first, siblings by creation time (a database has none, so it comes first); the database takes
		// its database id, the page in a toggle goes under the toggle's page, the trashed page is left out.
		want := []string{root + " page - 2", dbID + " database " + root + " 1", row + " page " + dbID + " 0",
			child + " page " + root + " 1", nested + " page " + child + " 0"}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("tree\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		encoded, err := jsonx.Marshal(ready.Tree.Nodes[0])
		if err != nil {
			t.Fatal(err)
		}
		if string(encoded) != `{"notion_id":"`+root+`","kind":"page","title":"Root","icon":"📘","parent_id":null,"child_count":2}` {
			t.Fatalf("node JSON %s", encoded)
		}
		light, err := service.Get(ctx, workspace, owner, created.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		if light.Tree != nil || light.Report != nil || light.Destination != nil || light.RootPageIDs == nil {
			t.Fatalf("detail without tree %+v", light)
		}
	})
}
