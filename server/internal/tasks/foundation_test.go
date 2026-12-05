package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	ygo "github.com/Deln0r/ygo"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// fixture is a workspace with one project, its statuses, and tasks a (parent), b (child of a, duplicate of c,
// blocked by d, labelled, assigned, repeating, with field values), c and d.
type fixture struct {
	ws, owner, member, project, open, done, label id.ID
	a, b, c, d, selectField, timeField            id.ID
}

func exec(t *testing.T, database *db.Database, query string, args ...any) {
	t.Helper()
	if _, err := database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func setup(t *testing.T, database *db.Database) fixture {
	t.Helper()
	f := fixture{owner: testdb.User(t, database, "owner@example.com"), member: testdb.User(t, database, "member@example.com")}
	f.ws = testdb.Workspace(t, database, f.owner, "Acme")
	testdb.Member(t, database, f.ws, f.member, "member")
	now := timestamp.Now()
	f.project, f.open, f.done, f.label = id.New(), id.New(), id.New(), id.New()
	exec(t, database, "INSERT INTO projects (id, workspace_id, name, project_key, color, created_at, updated_at) "+
		"VALUES ($1, $2, 'Engineering', 'ENG', '#112233', $3, $4)", f.project, f.ws, now, now)
	for _, status := range []struct {
		id       id.ID
		category string
	}{{f.open, "unstarted"}, {f.done, "completed"}} {
		exec(t, database, "INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, "+
			"position, created_at, updated_at) VALUES ($1, $2, $3, $4, '', '#000000', $4, 0, $5, $6)",
			status.id, f.ws, f.project, status.category, now, now)
	}
	exec(t, database, "INSERT INTO labels (id, workspace_id, project_id, name, color, created_at, updated_at) "+
		"VALUES ($1, $2, $3, 'Bug', '#ff0000', $4, $5)", f.label, f.ws, f.project, now, now)
	insertTask := func(title string, parent *id.ID) id.ID {
		taskID := id.New()
		exec(t, database, "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, creator_id, parent_task_id, "+
			"version, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, 3, $8, $9)",
			taskID, f.ws, f.project, f.open, title, f.owner, parent, now, now)
		return taskID
	}
	f.a = insertTask("Parent", nil)
	f.b = insertTask("Child", &f.a)
	f.c = insertTask("Canonical", nil)
	f.d = insertTask("Blocker", nil)
	recurrence := id.New()
	exec(t, database, "INSERT INTO task_recurrences (id, workspace_id, frequency, interval_count, weekdays, base, "+
		"anchor_at, timezone, created_at, updated_at) VALUES ($1, $2, 'weekly', 2, 5, 'due', $3, 'UTC', $4, $5)",
		recurrence, f.ws, now, now, now)
	exec(t, database, "UPDATE tasks SET recurrence_id = $1, estimate = 8, "+
		`description_json = '[{"type":"paragraph","props":{"b":1.50,"a":true},"content":[]}]' WHERE id = $2`,
		recurrence, f.b)
	exec(t, database, "INSERT INTO task_relations (id, workspace_id, task_id, related_task_id, type, created_at) "+
		"VALUES ($1, $2, $3, $4, 'duplicate', $5)", id.New(), f.ws, f.b, f.c, now)
	exec(t, database, "INSERT INTO task_relations (id, workspace_id, task_id, related_task_id, type, created_at) "+
		"VALUES ($1, $2, $3, $4, 'blocks', $5)", id.New(), f.ws, f.d, f.b, now)
	exec(t, database, "INSERT INTO task_labels (task_id, label_id) VALUES ($1, $2)", f.b, f.label)
	exec(t, database, "INSERT INTO task_assignees (task_id, membership_id, user_id) "+
		"SELECT $1, id, user_id FROM memberships WHERE workspace_id = $2 AND user_id = $3", f.b, f.ws, f.member)
	f.selectField, f.timeField = id.New(), id.New()
	exec(t, database, "INSERT INTO task_fields (id, workspace_id, name, kind, options_json, version, created_at, updated_at) "+
		`VALUES ($1, $2, 'Area', 'multi_select', '[{"id":"a","name":"A","color":"#000000"}]', 0, $3, $4)`,
		f.selectField, f.ws, now, now)
	exec(t, database, "INSERT INTO task_fields (id, workspace_id, name, kind, version, created_at, updated_at) "+
		"VALUES ($1, $2, 'Time', 'time_tracking', 0, $3, $4)", f.timeField, f.ws, now, now)
	exec(t, database, "INSERT INTO task_field_values (task_id, field_id, value_json, updated_at) "+
		`VALUES ($1, $2, '["gone","a"]', $3)`, f.b, f.selectField, now)
	for _, minutes := range []int64{30, 60} {
		exec(t, database, "INSERT INTO task_time_entries (id, workspace_id, task_id, user_id, minutes, worked_on, "+
			"created_by, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, '2026-12-01', $6, $7, $8)",
			id.New(), f.ws, f.b, f.owner, minutes, f.owner, now, now)
	}
	return f
}

func TestTaskRecordDecodesEveryColumn(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx := context.Background()
		task, err := taskInTx(ctx, database.Pool(), database.Backend(), access.ScopeAll, f.ws, f.b, false)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := jsonx.Marshal(task)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := jsonx.Decode(encoded, &got); err != nil {
			t.Fatal(err)
		}
		var generation string
		if err := database.Pool().QueryRowContext(ctx, "SELECT generation FROM page_collab_meta WHERE id = 1").Scan(&generation); err != nil {
			t.Fatal(err)
		}
		// got is a generic JSON value, so its objects print with sorted keys.
		ref := func(taskID id.ID, number int, title string) string {
			return `{"id":"` + taskID.String() + `","number":` + strconv.Itoa(number) + `,"project_id":"` +
				f.project.String() + `","project_key":"ENG","title":"` + title + `"}`
		}
		want := map[string]string{
			"number":           "2",
			"description_json": `[{"content":[],"props":{"a":true,"b":1.5},"type":"paragraph"}]`,
			"collab_epoch":     `"` + generation + `"`,
			"creator_id":       `"` + f.owner.String() + `"`,
			"assignee_ids":     `["` + f.member.String() + `"]`,
			"label_ids":        `["` + f.label.String() + `"]`,
			"recurrence":       `{"base":"due","frequency":"weekly","interval":2,"weekdays":["mon","wed"]}`,
			"estimate":         "8",
			"version":          "3",
			"duplicate_of":     ref(f.c, 3, "Canonical"),
			"blocked":          "true",
			"parent_task_id":   `"` + f.a.String() + `"`,
			"parent":           ref(f.a, 1, "Parent"),
			"sub_issue_count":  "0",
			"field_values": `[{"field_id":"` + f.selectField.String() + `","value":["a"]},` +
				`{"field_id":"` + f.timeField.String() + `","value":90}]`,
		}
		if f.selectField.String() > f.timeField.String() {
			t.Fatal("field ids must sort in creation order for this test")
		}
		for key, value := range want {
			if text := string(doc.Marshal(got[key])); text != value {
				t.Errorf("%s = %s, want %s", key, text, value)
			}
		}
		if _, ok := got["ancestors"]; ok {
			t.Error("ancestors must be left out when nil")
		}
		if _, ok := got["completed_at"]; ok {
			t.Error("completed_at is for the token API only")
		}

		// The field order of the stored JSON, which the golden files compare byte for byte.
		keys := jsonKeys(t, encoded)
		wantKeys := []string{"id", "workspace_id", "project_id", "status_id", "number", "title", "description",
			"description_json", "collab_epoch", "source_url", "priority", "position", "creator_id",
			"creator_service_account_id", "creator_service_account_name", "assignee_ids", "label_ids", "due_start_at",
			"due_at", "recurrence", "milestone_id", "cycle_id", "estimate", "version", "deleted_at", "created_at",
			"updated_at", "duplicate_of", "blocked", "parent_task_id", "parent", "sub_issue_count",
			"sub_issue_closed_count", "field_values"}
		if !slices.Equal(keys, wantKeys) {
			t.Errorf("keys = %v", keys)
		}

		parent, err := taskInTx(ctx, database.Pool(), database.Backend(), access.ScopeAll, f.ws, f.a, false)
		if err != nil {
			t.Fatal(err)
		}
		if parent.SubIssueCount != 1 || parent.Parent != nil || parent.DescriptionJSON != nil ||
			len(parent.FieldValues) != 0 || parent.FieldValues == nil {
			t.Errorf("parent = %+v", parent)
		}
		if _, err := taskInTx(ctx, database.Pool(), database.Backend(), access.ScopeAll, f.ws, f.a, true); !errors.Is(err, ErrNotFound) {
			t.Errorf("live task read as trashed: %v", err)
		}
	})
}

func jsonKeys(t *testing.T, encoded []byte) []string {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(string(encoded)))
	var keys []string
	depth := 0
	for {
		token, err := decoder.Token()
		if err != nil {
			break
		}
		switch v := token.(type) {
		case json.Delim:
			if v == '{' || v == '[' {
				depth++
			} else {
				depth--
			}
		case string:
			if depth == 1 && decoder.More() {
				keys = append(keys, v)
				// skip the value
				var value json.RawMessage
				if err := decoder.Decode(&value); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	return keys
}

func TestProblemMapsEveryTaskError(t *testing.T) {
	for _, c := range []struct {
		err            error
		status         int
		code, detail   string
		conflictFields bool
	}{
		{ErrNotFound, 404, "task_resource_not_found", "The requested task resource was not found.", false},
		{access.ErrNotFound, 404, "task_resource_not_found", "The requested task resource was not found.", false},
		{Invalid("title"), 422, "validation_failed", "title", false},
		{Refused(TimeTrackingOff), 422, "validation_failed", TimeTrackingOff, false},
		{ErrConflict, 409, "task_conflict", "The task operation conflicts with current state.", false},
		{ErrIntegrationConflict, 409, "task_conflict", "The task operation conflicts with current state.", false},
		{ErrInvalidCursor, 400, "invalid_cursor", "The cursor does not match this collection query.", false},
		{ErrForbidden, 403, "task_action_forbidden", "You do not have permission to change this resource.", false},
		{&RestoreConflictError{Field: "key"}, 409, "restore_conflict", "The resource cannot be restored because a unique value is already in use.", true},
		{&VersionConflictError{Current: map[string]any{"version": 4}}, 409, "conflict", "The resource changed after it was read. Refresh and retry.", true},
		{InvalidFilter("filter.children[0]", "unknown field"), 422, "invalid_filter", "unknown field", false},
		{ErrBusy, 503, "task_busy", "The task's description is busy on the server. Try again in a moment.", false},
		{&hooks.TrialLimitReached{Limit: hooks.TrialLimitTasks, Allowed: 50}, 402, "trial_limit_reached", "The trial allows 50 tasks. Choose a plan to add more.", false},
		{ErrTaskNotTrashed, 409, "task_not_trashed", "Only tasks in the trash can be deleted forever.", false},
		{sql.ErrConnDone, 500, "internal_error", "An unexpected error occurred. Use the request ID when contacting support.", false},
	} {
		got := httpx.AsError(Problem(c.err))
		if got.Status != c.status || got.Code != c.code || got.Detail != c.detail || (got.Conflict != nil) != c.conflictFields {
			t.Errorf("%v -> %d %s %q conflict=%v", c.err, got.Status, got.Code, got.Detail, got.Conflict != nil)
		}
	}
	if got := httpx.AsError(Problem(Invalid("x"))); got.Status != http.StatusUnprocessableEntity {
		t.Error("Invalid must be a 422")
	}
}

func TestCursorsRoundTripAndRejectForeignOnes(t *testing.T) {
	last := id.New()
	page, err := finishPage([]int64{5, 6, 7}, 2, "projects:w=1", func(n int64) []string {
		return []string{"6", last.String()}
	})
	if err != nil || len(page.Items) != 2 || page.NextCursor == nil {
		t.Fatalf("page = %+v, %v", page, err)
	}
	value, lastID, ok, err := cursorI64Pair(page.NextCursor, "projects:w=1")
	if err != nil || !ok || value != 6 || lastID != last {
		t.Fatalf("cursor = %d %v %v %v", value, lastID, ok, err)
	}
	for _, bad := range []string{*page.NextCursor + "0", "zz", hexOf(`{"version":1,"fingerprint":"projects:w=1","key":["6"],"x":1}`)} {
		if _, _, _, err := cursorI64Pair(&bad, "projects:w=1"); !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if _, _, _, err := cursorI64Pair(page.NextCursor, "projects:w=2"); !errors.Is(err, ErrInvalidCursor) {
		t.Errorf("another query's cursor: %v", err)
	}
	empty, err := finishPage[int64](nil, 50, "x", nil)
	if err != nil || empty.Items == nil || empty.NextCursor != nil {
		t.Errorf("empty page = %+v", empty)
	}
}

func hexOf(text string) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, 2*len(text))
	for i := 0; i < len(text); i++ {
		out = append(out, digits[text[i]>>4], digits[text[i]&15])
	}
	return string(out)
}

func TestUniqueViolationIsRecognizedOnBothBackends(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		now := timestamp.Now()
		_, err := database.Pool().ExecContext(context.Background(), "INSERT INTO labels (id, workspace_id, project_id, "+
			"name, color, created_at, updated_at) VALUES ($1, $2, $3, 'Bug', '#ff0000', $4, $5)", id.New(), f.ws, f.project, now, now)
		if !db.IsUniqueViolation(err) {
			t.Errorf("duplicate label name: %v", err)
		}
		_, err = database.Pool().ExecContext(context.Background(), "INSERT INTO task_labels (task_id, label_id) VALUES ($1, $2)",
			f.b, id.New())
		if err == nil || db.IsUniqueViolation(err) {
			t.Errorf("foreign key error read as unique: %v", err)
		}
	})
}

func TestDefaultTaskDocWriteRebuildsAStoredDocument(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx := context.Background()
		now := timestamp.Now()
		blocks := []any{map[string]any{"id": "x", "type": "paragraph", "props": map[string]any{},
			"content": []any{map[string]any{"type": "text", "text": "Hello", "styles": map[string]any{}}}, "children": []any{}}}
		replace := func(taskID id.ID) {
			t.Helper()
			w, err := hooks.WriteTaskDoc(ctx, database, taskID)
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			tx, err := database.WorkspaceTransaction(ctx, f.ws.String())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := w.Replace(ctx, tx, blocks, f.owner, now); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			w.Commit()
		}
		// No stored document: nothing to do.
		replace(f.a)
		var count int64
		if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM task_collab_docs").Scan(&count); err != nil || count != 0 {
			t.Fatalf("documents = %d, %v", count, err)
		}
		exec(t, database, "INSERT INTO task_collab_docs (task_id, workspace_id, snapshot, snapshot_seq, epoch, "+
			"converter_version, projected_seq, created_at, updated_at) VALUES ($1, $2, $3, 0, 'old', 1, 0, $4, $5)",
			f.b, f.ws, doc.BlocksToUpdate([]any{}, 0), now, now)
		exec(t, database, "INSERT INTO task_collab_updates (task_id, workspace_id, data, created_at) VALUES ($1, $2, $3, $4)",
			f.b, f.ws, []byte{0, 0}, now)
		replace(f.b)
		var (
			epoch    string
			snapshot []byte
			version  int64
		)
		if err := database.Pool().QueryRowContext(ctx, "SELECT epoch, snapshot, converter_version FROM task_collab_docs "+
			"WHERE task_id = $1", f.b).Scan(&epoch, &snapshot, &version); err != nil {
			t.Fatal(err)
		}
		if epoch == "old" || len(epoch) != 32 || version != doc.ConverterVersion() {
			t.Errorf("epoch %q, converter version %d", epoch, version)
		}
		d := doc.NewDoc(0)
		if err := ygo.ApplyUpdate(d, snapshot); err != nil {
			t.Fatal(err)
		}
		if got := doc.DocToBlocks(d); strings.TrimSpace(doc.BlocksToMarkdown(got, doc.KeepLinks{})) != "Hello" {
			t.Errorf("stored document = %s", doc.Marshal(got))
		}
		if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM task_collab_updates").Scan(&count); err != nil || count != 0 {
			t.Errorf("updates left = %d, %v", count, err)
		}
		if _, err := hooks.WriteTaskDoc(ctx, database, id.New()); !errors.Is(collabError(err), ErrNotFound) {
			t.Errorf("missing task: %v", err)
		}
	})
}

func TestProjectTaskDescriptionNotifiesNewMentionsOnce(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx := context.Background()
		mention := []any{map[string]any{"type": "paragraph", "props": map[string]any{}, "children": []any{},
			"content": []any{map[string]any{"type": "mention", "props": map[string]any{"userId": f.member.String(), "name": "M"}}}}}
		write := func(blocks []any, now timestamp.Millis) bool {
			t.Helper()
			tx, err := database.WorkspaceTransaction(ctx, f.ws.String())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			changed, err := ProjectTaskDescription(ctx, tx, f.a, f.ws, blocks, &f.owner, true, "req", now)
			if err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			return changed
		}
		var before timestamp.Millis
		if err := database.Pool().QueryRowContext(ctx, "SELECT updated_at FROM tasks WHERE id = $1", f.a).Scan(&before); err != nil {
			t.Fatal(err)
		}
		if !write(mention, before) || write(mention, before) {
			t.Fatal("a new description changes the task once")
		}
		var (
			version     int64
			updatedAt   timestamp.Millis
			description string
			notified    int64
			audited     int64
		)
		if err := database.Pool().QueryRowContext(ctx, "SELECT version, updated_at, description FROM tasks WHERE id = $1",
			f.a).Scan(&version, &updatedAt, &description); err != nil {
			t.Fatal(err)
		}
		if version != 3 || updatedAt != before+1 || !strings.Contains(description, "@M") {
			t.Errorf("version %d, updated_at %d (before %d), description %q", version, updatedAt, before, description)
		}
		if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM notifications WHERE kind = 'description_mentioned' "+
			"AND recipient_user_id = $1 AND task_id = $2", f.member, f.a).Scan(&notified); err != nil || notified != 1 {
			t.Errorf("notifications = %d, %v", notified, err)
		}
		if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_events WHERE action = 'task.updated' "+
			"AND resource_id = $1", f.a).Scan(&audited); err != nil || audited != 1 {
			t.Errorf("audit rows = %d, %v", audited, err)
		}
	})
}

func TestProjectKeysAndTaskIdentifiers(t *testing.T) {
	for value, want := range map[string]string{" eng ": "ENG", "a_1": "A_1", "": "", "ab-c": "", "ſ": "",
		"ABCDEFGHIJKLMNOPQRSTU": ""} {
		if got, ok := NormalizeProjectKey(value); got != want || ok != (want != "") {
			t.Errorf("NormalizeProjectKey(%q) = %q, %v", value, got, ok)
		}
	}
	for value, want := range map[string]string{"eng-12": "ENG 12", " my-key-3 ": "", "eng-0": "", "eng-+1": "",
		"eng-": "", "a_b-99999999999999999999": "", "x_y-7": "X_Y 7"} {
		key, number, ok := ParseTaskIdentifier(value)
		got := ""
		if ok {
			got = key + " " + strconv.FormatInt(number, 10)
		}
		if got != want {
			t.Errorf("ParseTaskIdentifier(%q) = %q", value, got)
		}
	}
}

func TestBlocksBodyFieldKeepsSerdeNumbers(t *testing.T) {
	var body struct {
		DescriptionJSON *blocksField `json:"description_json"`
	}
	if err := httpx.DecodeStrict([]byte(`{"description_json":[{"props":{"level":3.0,"n":1}}]}`), &body); err != nil {
		t.Fatal(err)
	}
	if got := string(doc.Marshal([]any(*body.DescriptionJSON))); got != `[{"props":{"level":3.0,"n":1}}]` {
		t.Errorf("blocks = %s", got)
	}
	for _, text := range []string{`{"description_json":{"a":1}}`, `{"description_json":null}`} {
		body.DescriptionJSON = nil
		err := httpx.DecodeStrict([]byte(text), &body)
		if (err == nil) != (text == `{"description_json":null}`) || (err == nil && body.DescriptionJSON != nil) {
			t.Errorf("%s: %v %v", text, err, body.DescriptionJSON)
		}
	}
}
