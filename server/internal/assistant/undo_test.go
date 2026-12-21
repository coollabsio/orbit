package assistant

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/coollabsio/orbit/server/internal/assistant/model"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// receipt is the data of the receipt part of a call in the conversation's last answer.
func (h *harness) receipt(callID string) map[string]any {
	h.t.Helper()
	for _, raw := range dataParts(h.answer(), "receipt") {
		var data map[string]any
		if json.Unmarshal(raw, &data) == nil && data["toolCallId"] == callID {
			return data
		}
	}
	h.t.Fatalf("no receipt of %s", callID)
	return nil
}

// createTaskRun runs a model turn that creates a task; it returns the run and the task.
func createTaskRun(h *harness, title string) (runID id.ID, taskID string) {
	h.t.Helper()
	project, status := createProject(h.t, h.store, h.box, h.f.ws, h.f.owner, "Engineering", "ENG")
	input, _ := json.Marshal(map[string]any{"project_id": project, "status_id": status, "title": title})
	h.fake.Steps = []model.FakeStep{{Calls: []model.ToolCall{fakeCall("c1", "create_task", string(input))}}, {Text: "Created."}}
	run := h.start("Add a task", nil)
	tool := toolParts(h.answer())["c1"]
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(tool.Output, &created); err != nil || created.ID == "" {
		h.t.Fatalf("create output = %s", tool.Output)
	}
	return run, created.ID
}

func TestUndoCreateTaskTrashesIt(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		runID, taskID := createTaskRun(h, "Write docs")
		if receipt := h.receipt("c1"); receipt["undo"] != true || receipt["undone"] == true {
			t.Fatalf("receipt = %v", receipt)
		}
		if err := h.runner.Undo(h.ctx, h.f.ws, h.f.owner, runID, "c1"); err != nil {
			t.Fatal(err)
		}
		if h.taskExists(taskID) {
			t.Error("the undone task still exists")
		}
		if receipt := h.receipt("c1"); receipt["undone"] != true {
			t.Errorf("receipt after undo = %v", receipt)
		}
	})
}

func TestUndoCreateDocTrashesIt(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		h.fake.Steps = []model.FakeStep{{Calls: []model.ToolCall{fakeCall("c1", "create_doc",
			`{"title":"Notes","markdown":"Hello","private":true}`)}}, {Text: "Created."}}
		run := h.start("Write notes", nil)
		var doc struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(toolParts(h.answer())["c1"].Output, &doc); err != nil || doc.ID == "" {
			t.Fatalf("create_doc output = %s", toolParts(h.answer())["c1"].Output)
		}
		if err := h.runner.Undo(h.ctx, h.f.ws, h.f.owner, run, "c1"); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{"page_id": doc.ID})
		if _, isError, err := h.box.Call(h.ctx, principalOf(t, h.store, h.f.ws, h.f.owner), "get_doc", raw); err == nil && !isError {
			t.Error("the undone doc can still be read")
		}
	})
}

func TestUndoUpdateTaskRestoresFields(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		taskID, version := h.task("Old title")
		input, _ := json.Marshal(map[string]any{"task_id": taskID, "expected_version": version, "title": "New title",
			"priority": "high"})
		h.fake.Steps = []model.FakeStep{{Calls: []model.ToolCall{fakeCall("c1", "update_task", string(input))}}, {Text: "Updated."}}
		run := h.start("Rename it", nil)
		if _, err := h.runner.Continue(h.ctx, h.conv, h.respond(true)); err != nil {
			t.Fatal(err)
		}
		h.runner.Wait()
		p := principalOf(t, h.store, h.f.ws, h.f.owner)
		if task := callTool(t, h.box, p, "get_task", map[string]any{"task_id": taskID}); task["title"] != "New title" {
			t.Fatalf("task = %v", task)
		}
		if err := h.runner.Undo(h.ctx, h.f.ws, h.f.owner, run, "c1"); err != nil {
			t.Fatal(err)
		}
		task := callTool(t, h.box, p, "get_task", map[string]any{"task_id": taskID})
		if task["title"] != "Old title" || task["priority"] != "none" {
			t.Errorf("task after undo = %v", task)
		}
	})
}

func TestUndoRefusedAfterChange(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		runID, taskID := createTaskRun(h, "Write docs")
		p := principalOf(t, h.store, h.f.ws, h.f.owner)
		task := callTool(t, h.box, p, "get_task", map[string]any{"task_id": taskID})
		callTool(t, h.box, p, "update_task", map[string]any{"task_id": taskID, "expected_version": task["version"],
			"title": "Write the docs"})
		err := h.runner.Undo(h.ctx, h.f.ws, h.f.owner, runID, "c1")
		if !errors.Is(err, ErrUndoChanged) {
			t.Fatalf("Undo = %v", err)
		}
		if !h.taskExists(taskID) {
			t.Error("a refused undo deleted the task")
		}
		if receipt := h.receipt("c1"); receipt["undone"] == true {
			t.Errorf("receipt = %v", receipt)
		}
	})
}

func TestUndoUsedOnce(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		runID, _ := createTaskRun(h, "Write docs")
		if err := h.runner.Undo(h.ctx, h.f.ws, h.f.owner, runID, "c1"); err != nil {
			t.Fatal(err)
		}
		if err := h.runner.Undo(h.ctx, h.f.ws, h.f.owner, runID, "c1"); !errors.Is(err, ErrUndoUsed) {
			t.Fatalf("second Undo = %v", err)
		}
	})
}

func TestUndoOnlyByTheOwner(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		runID, taskID := createTaskRun(h, "Write docs")
		if err := h.runner.Undo(h.ctx, h.f.ws, h.f.member, runID, "c1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Undo by another member = %v", err)
		}
		if err := h.runner.Undo(h.ctx, h.f.ws, h.f.owner, runID, "c9"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Undo of an unknown call = %v", err)
		}
		if !h.taskExists(taskID) {
			t.Error("a refused undo deleted the task")
		}
	})
}

func TestReadToolHasNoUndo(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		h.fake.Steps = []model.FakeStep{{Calls: []model.ToolCall{fakeCall("c1", "list_projects", `{}`)}}, {Text: "None."}}
		run := h.start("Projects?", nil)
		if err := h.runner.Undo(h.ctx, h.f.ws, h.f.owner, run, "c1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Undo of a read = %v", err)
		}
	})
}

func TestUndoRoute(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		runID, taskID := createTaskRun(h, "Write docs")
		router := routes(database, h.runner)
		path := "/api/v1/workspaces/" + h.f.ws.String() + "/assistant/runs/" + runID.String() + "/calls/c1/undo"
		other := testdb.Session(t, database, h.f.member)
		if response := send(t, router, other, "POST", path, ""); response.Code != http.StatusNotFound {
			t.Fatalf("another member: %d %s", response.Code, response.Body)
		}
		owner := testdb.Session(t, database, h.f.owner)
		if response := send(t, router, owner, "POST", path, ""); response.Code != http.StatusNoContent {
			t.Fatalf("undo: %d %s", response.Code, response.Body)
		}
		if h.taskExists(taskID) {
			t.Error("the task still exists")
		}
		response := send(t, router, owner, "POST", path, "")
		if response.Code != http.StatusConflict || problemCode(t, response) != "assistant_undo_used" {
			t.Fatalf("second undo: %d %s", response.Code, response.Body)
		}
	})
}

func TestUndoWithADisabledCredentialIsUnavailable(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		runID, _ := createTaskRun(h, "Write docs")
		if _, err := database.Pool().ExecContext(h.ctx, "UPDATE assistant_credentials SET disabled_at = 1 WHERE user_id = $1",
			h.f.owner); err != nil {
			t.Fatal(err)
		}
		router := routes(database, h.runner)
		path := "/api/v1/workspaces/" + h.f.ws.String() + "/assistant/runs/" + runID.String() + "/calls/c1/undo"
		response := send(t, router, testdb.Session(t, database, h.f.owner), "POST", path, "")
		if response.Code != http.StatusForbidden || problemCode(t, response) != "assistant_unavailable" {
			t.Fatalf("undo: %d %s", response.Code, response.Body)
		}
	})
}

func TestUndoRefusedOnceTheTaskHasSubIssues(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		runID, taskID := createTaskRun(h, "Write docs")
		// a member adds a sub-issue: trashing the task would trash it too, and adding one leaves the version as it is
		p := principalOf(t, h.store, h.f.ws, h.f.member)
		task := callTool(t, h.box, p, "get_task", map[string]any{"task_id": taskID})
		sub := callTool(t, h.box, p, "create_task", map[string]any{"project_id": task["project_id"],
			"status_id": task["status_id"], "title": "Write the API page", "parent_task_id": taskID})
		if err := h.runner.Undo(h.ctx, h.f.ws, h.f.owner, runID, "c1"); !errors.Is(err, ErrUndoChanged) {
			t.Fatalf("Undo = %v", err)
		}
		if !h.taskExists(taskID) || !h.taskExists(sub["id"].(string)) {
			t.Error("a refused undo trashed the task or its sub-issue")
		}
	})
}
