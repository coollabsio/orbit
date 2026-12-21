package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/assistant/model"
	"github.com/coollabsio/orbit/server/internal/assistant/wire"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/live/cluster"
	"github.com/coollabsio/orbit/server/internal/mcp"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func allScopes() []apitokens.Scope { return scopes }

type harness struct {
	t        *testing.T
	ctx      context.Context
	db       *db.Database
	f        fixture
	store    *Store
	box      *mcp.Toolbox
	hub      *Hub
	fake     *model.Fake
	runner   *Runner
	conv     id.ID
	projects int
}

func newHarness(t *testing.T, database *db.Database, stepCap int, steps ...model.FakeStep) *harness {
	t.Helper()
	return newHarnessWith(t, database, toolbox(database), stepCap, steps...)
}

// newHarnessWith is newHarness over the tools of box.
func newHarnessWith(t *testing.T, database *db.Database, box *mcp.Toolbox, stepCap int, steps ...model.FakeStep) *harness {
	t.Helper()
	ctx := context.Background()
	f := setup(t, database)
	settings := newSettings(database)
	in := InstanceInput{Model: ModelInput{Provider: "anthropic", Model: "claude-x",
		APIKey: httpx.Patch[string]{Set: true, Value: ptr("sk-test-1234")}}}
	if stepCap > 0 {
		in.StepCap = &stepCap
	}
	if _, err := settings.SaveInstance(ctx, in); err != nil {
		t.Fatal(err)
	}
	store := NewStore(database)
	fake := &model.Fake{Steps: steps}
	hub := NewHub(cluster.Of(database))
	runner := NewRunner(store, settings, box, hub, func(model.Config) (model.Model, error) { return fake, nil }, "server-a")
	runner.backoff = []time.Duration{0, 0}
	conv, err := store.CreateConversation(ctx, f.ws, f.owner, DefaultTitle)
	if err != nil {
		t.Fatal(err)
	}
	return &harness{t: t, ctx: ctx, db: database, f: f, store: store, box: box, hub: hub, fake: fake, runner: runner,
		conv: conv.ID}
}

// newConversation makes the harness use a new conversation of the owner.
func (h *harness) newConversation() {
	h.t.Helper()
	conv, err := h.store.CreateConversation(h.ctx, h.f.ws, h.f.owner, DefaultTitle)
	if err != nil {
		h.t.Fatal(err)
	}
	h.conv = conv.ID
}

func userMessage(text string) wire.Message {
	return wire.Message{Role: wire.RoleUser, Parts: []wire.Part{wire.TextPart{Text: text}}}
}

// start begins a run of the conversation and waits until it stops or parks.
func (h *harness) start(text string, page *PageContext) id.ID {
	h.t.Helper()
	run, err := h.runner.Start(h.ctx, StartInput{WorkspaceID: h.f.ws, UserID: h.f.owner, ConversationID: h.conv,
		Message: userMessage(text), Page: page, Trigger: OriginPanel})
	if err != nil {
		h.t.Fatal(err)
	}
	h.runner.Wait()
	return run
}

func (h *harness) run(run id.ID) RunRow {
	h.t.Helper()
	row, err := h.store.GetRun(h.ctx, run)
	if err != nil {
		h.t.Fatal(err)
	}
	return row
}

// answer is the last assistant message of the conversation.
func (h *harness) answer() wire.Message {
	h.t.Helper()
	_, messages, err := h.store.GetConversation(h.ctx, h.f.ws, h.f.owner, h.conv)
	if err != nil {
		h.t.Fatal(err)
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "assistant" {
			return decodeMessage(h.t, messages[i])
		}
	}
	h.t.Fatal("no assistant message")
	return wire.Message{}
}

func decodeMessage(t *testing.T, m Message) wire.Message {
	t.Helper()
	raw, _ := json.Marshal(m)
	var out wire.Message
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func toolParts(m wire.Message) map[string]wire.ToolPart {
	out := map[string]wire.ToolPart{}
	for _, part := range m.Parts {
		if tool, ok := part.(wire.ToolPart); ok {
			out[tool.ToolCallID] = tool
		}
	}
	return out
}

func texts(m wire.Message) string {
	var out []string
	for _, part := range m.Parts {
		if text, ok := part.(wire.TextPart); ok {
			out = append(out, text.Text)
		}
	}
	return strings.Join(out, "")
}

func dataParts(m wire.Message, name string) []json.RawMessage {
	var out []json.RawMessage
	for _, part := range m.Parts {
		if data, ok := part.(wire.DataPart); ok && data.DataName == name {
			out = append(out, data.Data)
		}
	}
	return out
}

// stepRequests are the model calls of steps (the title call has no tools).
func (h *harness) stepRequests() []model.Request {
	var out []model.Request
	for _, req := range h.fake.Recorded() {
		if len(req.Tools) > 0 {
			out = append(out, req)
		}
	}
	return out
}

func toolNames(req model.Request) []string {
	var out []string
	for _, tool := range req.Tools {
		out = append(out, tool.Name)
	}
	return out
}

func fakeCall(callID, name, input string) model.ToolCall {
	return model.ToolCall{ID: callID, Name: name, Input: json.RawMessage(input)}
}

// task makes a project and a task as the owner, and returns the task id and version.
func (h *harness) task(title string) (taskID string, version float64) {
	h.t.Helper()
	key := "ENG"
	if h.projects > 0 {
		key = fmt.Sprintf("ENG%d", h.projects)
	}
	h.projects++
	project, status := createProject(h.t, h.store, h.box, h.f.ws, h.f.owner, "Engineering "+key, key)
	p := principalOf(h.t, h.store, h.f.ws, h.f.owner)
	task := callTool(h.t, h.box, p, "create_task", map[string]any{"project_id": project, "status_id": status, "title": title})
	taskID, _ = task["id"].(string)
	version, _ = task["version"].(float64)
	return taskID, version
}

func (h *harness) taskExists(taskID string) bool {
	h.t.Helper()
	raw, _ := json.Marshal(map[string]any{"task_id": taskID})
	_, isError, err := h.box.Call(h.ctx, principalOf(h.t, h.store, h.f.ws, h.f.owner), "get_task", raw)
	return err == nil && !isError
}

// respond is the client's message after the member answered every approval request with approved.
func (h *harness) respond(approved bool) wire.Message {
	h.t.Helper()
	message := h.answer()
	for i, part := range message.Parts {
		tool, ok := part.(wire.ToolPart)
		if !ok || tool.State != wire.ToolApprovalRequested {
			continue
		}
		tool.State = wire.ToolApprovalResponded
		approval := *tool.Approval
		approval.Approved = &approved
		tool.Approval = &approval
		message.Parts[i] = tool
	}
	return message
}

func TestReadToolRunsAndAnswerIsSaved(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0,
			model.FakeStep{Calls: []model.ToolCall{fakeCall("c1", "list_projects", `{}`)}},
			model.FakeStep{Text: "You have no projects yet."})
		run := h.run(h.start("What projects do I have?", nil))
		if run.Status != RunDone || run.Steps != 2 || run.KeySource != KeyInstance || run.Model != "claude-x" {
			t.Fatalf("run = %+v", run)
		}
		_, messages, _ := h.store.GetConversation(h.ctx, h.f.ws, h.f.owner, h.conv)
		if len(messages) != 2 || messages[0].Role != "user" || messages[1].Role != "assistant" {
			t.Fatalf("messages = %+v", messages)
		}
		answer := h.answer()
		tool := toolParts(answer)["c1"]
		if tool.State != wire.ToolOutputAvailable || len(tool.Output) == 0 || texts(answer) != "You have no projects yet." {
			t.Fatalf("answer = %+v", answer)
		}
		requests := h.stepRequests()
		if len(requests) != 2 {
			t.Fatalf("%d step requests", len(requests))
		}
		last := requests[1].Messages[len(requests[1].Messages)-1]
		if got := toolParts(last)["c1"]; got.State != wire.ToolOutputAvailable {
			t.Errorf("the second step does not see the result: %+v", last)
		}
		if !strings.Contains(requests[0].System, "Orbit") || !strings.Contains(requests[0].System, "TaskRef") {
			t.Error("the system prompt lacks the role or the catalog")
		}
	})
}

func TestWriteToolRunsWithReceipt(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		project, status := createProject(t, h.store, h.box, h.f.ws, h.f.owner, "Engineering", "ENG")
		input, _ := json.Marshal(map[string]any{"project_id": project, "status_id": status, "title": "Write docs"})
		h.fake.Steps = []model.FakeStep{{Calls: []model.ToolCall{fakeCall("c1", "create_task", string(input))}}, {Text: "Created."}}
		run := h.run(h.start("Add a task to write docs", nil))
		if run.Status != RunDone {
			t.Fatalf("run = %+v", run)
		}
		answer := h.answer()
		tool := toolParts(answer)["c1"]
		if tool.State != wire.ToolOutputAvailable {
			t.Fatalf("tool = %+v", tool)
		}
		// The client picks the renderer and shows the policy from the part, not from a copy of the tool list.
		if string(tool.ToolMetadata["renders"]) != `"ChangeReceipt"` || string(tool.ToolMetadata["decision"]) != `"receipt"` ||
			string(tool.ToolMetadata["group"]) != `"tasks"` {
			t.Errorf("tool metadata = %s", tool.ToolMetadata)
		}
		receipts := dataParts(answer, "receipt")
		if len(receipts) != 1 || !strings.Contains(string(receipts[0]), `"toolCallId":"c1"`) {
			t.Errorf("receipts = %s", receipts)
		}
		list := callTool(t, h.box, principalOf(t, h.store, h.f.ws, h.f.owner), "list_tasks", map[string]any{"project_id": project})
		if items, _ := list["items"].([]any); len(items) != 1 {
			t.Errorf("tasks = %v", list)
		}
	})
}

// destructive parks a delete_task call: find_tools loads the tasks group, then the model deletes the task.
func destructive(h *harness, taskID string, version float64, after ...model.FakeStep) id.ID {
	input, _ := json.Marshal(map[string]any{"task_id": taskID, "expected_version": version})
	h.fake.Steps = append(h.fake.Steps,
		model.FakeStep{Calls: []model.ToolCall{fakeCall("c1", "find_tools", `{"group":"tasks"}`)}},
		model.FakeStep{Calls: []model.ToolCall{fakeCall("c2", "delete_task", string(input))}})
	h.fake.Steps = append(h.fake.Steps, after...)
	return h.start("Delete that task", nil)
}

func TestDestructiveCallParksUntilApproved(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		taskID, version := h.task("Old task")
		runID := destructive(h, taskID, version, model.FakeStep{Text: "Deleted."})
		run := h.run(runID)
		if run.Status != RunAwaitingApproval || len(run.Pending) == 0 {
			t.Fatalf("run = %+v", run)
		}
		if !h.taskExists(taskID) {
			t.Fatal("the task was deleted before approval")
		}
		tool := toolParts(h.answer())["c2"]
		if tool.State != wire.ToolApprovalRequested || tool.Approval == nil || tool.Approval.ID == "" {
			t.Fatalf("tool = %+v", tool)
		}
		continued, err := h.runner.Continue(h.ctx, h.conv, h.respond(true))
		if err != nil || continued != runID {
			t.Fatalf("Continue = %v, %v", continued, err)
		}
		h.runner.Wait()
		if run := h.run(runID); run.Status != RunDone || len(run.Pending) != 0 {
			t.Fatalf("run after approval = %+v", run)
		}
		if h.taskExists(taskID) {
			t.Error("the approved delete did not run")
		}
		answer := h.answer()
		if tool := toolParts(answer)["c2"]; tool.State != wire.ToolOutputAvailable {
			t.Errorf("tool after approval = %+v", tool)
		}
		if !strings.HasSuffix(texts(answer), "Deleted.") {
			t.Errorf("text = %q", texts(answer))
		}
	})
}

func TestDeniedCallReturnsDenialToModel(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		taskID, version := h.task("Keep me")
		runID := destructive(h, taskID, version, model.FakeStep{Text: "Kept it."})
		if _, err := h.runner.Continue(h.ctx, h.conv, h.respond(false)); err != nil {
			t.Fatal(err)
		}
		h.runner.Wait()
		if run := h.run(runID); run.Status != RunDone {
			t.Fatalf("run = %+v", run)
		}
		if !h.taskExists(taskID) {
			t.Error("a denied delete ran")
		}
		if tool := toolParts(h.answer())["c2"]; tool.State != wire.ToolOutputDenied {
			t.Errorf("tool = %+v", tool)
		}
		requests := h.stepRequests()
		last := requests[len(requests)-1].Messages
		if tool := toolParts(last[len(last)-1])["c2"]; tool.State != wire.ToolOutputDenied {
			t.Errorf("the model does not see the denial: %+v", tool)
		}
	})
}

func TestApprovalMismatchExpiredOrRepeatedIsRefused(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		taskID, version := h.task("Target")
		runID := destructive(h, taskID, version, model.FakeStep{Text: "Done."})

		changed := h.respond(true)
		for i, part := range changed.Parts {
			if tool, ok := part.(wire.ToolPart); ok && tool.ToolCallID == "c2" {
				tool.Input = json.RawMessage(`{"task_id":"` + id.New().String() + `","expected_version":1}`)
				changed.Parts[i] = tool
			}
		}
		if _, err := h.runner.Continue(h.ctx, h.conv, changed); !errors.Is(err, ErrAnswerMismatch) {
			t.Errorf("changed input: %v", err)
		}
		wrongID := h.respond(true)
		for i, part := range wrongID.Parts {
			if tool, ok := part.(wire.ToolPart); ok && tool.ToolCallID == "c2" {
				approval := *tool.Approval
				approval.ID = "forged"
				tool.Approval = &approval
				wrongID.Parts[i] = tool
			}
		}
		if _, err := h.runner.Continue(h.ctx, h.conv, wrongID); !errors.Is(err, ErrAnswerMismatch) {
			t.Errorf("wrong approval id: %v", err)
		}
		if _, err := h.runner.Continue(h.ctx, h.conv, h.answer()); !errors.Is(err, ErrAnswerMismatch) {
			t.Errorf("no answer: %v", err)
		}
		if run := h.run(runID); run.Status != RunAwaitingApproval || !h.taskExists(taskID) {
			t.Fatalf("a refused answer changed the run: %+v", run)
		}

		good := h.respond(true)
		if _, err := h.runner.Continue(h.ctx, h.conv, good); err != nil {
			t.Fatal(err)
		}
		h.runner.Wait()
		if _, err := h.runner.Continue(h.ctx, h.conv, good); !errors.Is(err, ErrNotParked) {
			t.Errorf("repeated answer: %v", err)
		}

		// A second run parks, and its approval expires after 24 hours.
		other, otherVersion := h.task("Second")
		runID = destructive(h, other, otherVersion, model.FakeStep{Text: "Done."})
		late := h.respond(true)
		h.runner.now = func() time.Time { return time.Now().Add(25 * time.Hour) }
		if _, err := h.runner.Continue(h.ctx, h.conv, late); !errors.Is(err, ErrApprovalExpired) {
			t.Errorf("expired approval: %v", err)
		}
		if run := h.run(runID); run.Status != RunCancelled || run.Error != "Approval expired" || !h.taskExists(other) {
			t.Errorf("expired run = %+v", run)
		}
	})
}

func TestExpireParkedCancelsOldApprovals(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		taskID, version := h.task("Target")
		runID := destructive(h, taskID, version)
		if err := h.runner.ExpireParked(h.ctx, time.Now().Add(time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if run := h.run(runID); run.Status != RunAwaitingApproval {
			t.Fatalf("a fresh approval expired: %+v", run)
		}
		if err := h.runner.ExpireParked(h.ctx, time.Now().Add(25*time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if run := h.run(runID); run.Status != RunCancelled || run.Error != "Approval expired" {
			t.Errorf("run = %+v", run)
		}
	})
}

func TestStartRefusesSecondActiveRun(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		block := make(chan struct{})
		h := newHarness(t, database, 0, model.FakeStep{Block: block, Text: "one"}, model.FakeStep{Block: block, Text: "two"})
		in := StartInput{WorkspaceID: h.f.ws, UserID: h.f.owner, ConversationID: h.conv, Message: userMessage("hi"),
			Trigger: OriginPanel}
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := h.runner.Start(h.ctx, in)
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		var started, refused int
		for err := range errs {
			switch {
			case err == nil:
				started++
			case errors.Is(err, ErrRunActive):
				refused++
			default:
				t.Fatal(err)
			}
		}
		if started != 1 || refused != 1 {
			t.Fatalf("started %d, refused %d", started, refused)
		}
		if _, err := h.runner.Start(h.ctx, in); !errors.Is(err, ErrRunActive) {
			t.Errorf("a third start: %v", err)
		}
		close(block)
		h.runner.Wait()
		h.fake.Steps = append(h.fake.Steps, model.FakeStep{Text: "three"})
		if _, err := h.runner.Start(h.ctx, in); err != nil {
			t.Errorf("a start after the run ended: %v", err)
		}
		h.runner.Wait()
		_, messages, _ := h.store.GetConversation(h.ctx, h.f.ws, h.f.owner, h.conv)
		users := 0
		for _, m := range messages {
			if m.Role == "user" {
				users++
			}
		}
		if users != 2 {
			t.Errorf("%d user messages saved, want 2 (a refused start saves nothing)", users)
		}
	})
}

func TestBadToolCallsBecomeToolErrors(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0,
			model.FakeStep{Calls: []model.ToolCall{
				fakeCall("c1", "launch_rockets", `{}`),
				fakeCall("c2", "list_tasks", `not json`),
				fakeCall("c3", "get_task", `{"task_id":5}`),
				fakeCall("c4", "delete_project", `{"project_id":"x"}`),
				fakeCall("c5", "show_ui", `{"spec":{"root":"a","elements":{}}}`),
				fakeCall("c6", "ask_user", `{"title":"x","fields":[]}`),
			}},
			model.FakeStep{Text: "Sorry, those failed."})
		run := h.run(h.start("Do odd things", nil))
		if run.Status != RunDone {
			t.Fatalf("run = %+v", run)
		}
		parts := toolParts(h.answer())
		for _, callID := range []string{"c1", "c2", "c3", "c4", "c5", "c6"} {
			tool := parts[callID]
			if tool.State != wire.ToolOutputError || tool.ErrorText == nil || *tool.ErrorText == "" {
				t.Errorf("%s = %+v", callID, tool)
			}
		}
		if got := *parts["c4"].ErrorText; got != "delete_project is not loaded: call find_tools with its group first." {
			t.Errorf("a tool of a group not loaded: %q", got)
		}
		if got := *parts["c1"].ErrorText; got != "There is no tool launch_rockets." {
			t.Errorf("a tool that does not exist: %q", got)
		}
		if got := *parts["c2"].ErrorText; got != "The input is not valid JSON. Call list_tasks again with a JSON object that matches its schema." {
			t.Errorf("input that does not parse: %q", got)
		}
		requests := h.stepRequests()
		if len(requests) != 2 {
			t.Fatalf("%d step requests", len(requests))
		}
		// a provider refuses a call whose arguments are not a JSON object: the model sees the error with no input
		for _, m := range requests[1].Messages {
			for _, part := range m.Parts {
				if tool, ok := part.(wire.ToolPart); ok && tool.ToolCallID == "c2" && string(tool.Input) != "{}" {
					t.Errorf("the model gets the call's input %s", tool.Input)
				}
			}
		}
	})
}

func TestFindToolsLoadsGroupForLaterSteps(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0,
			model.FakeStep{Calls: []model.ToolCall{fakeCall("c1", "find_tools", `{"group":"views"}`)}},
			model.FakeStep{Text: "Views are loaded."},
			model.FakeStep{Text: "Title"},
			model.FakeStep{Text: "Still here."})
		h.start("What views do I have?", nil)
		requests := h.stepRequests()
		if slices.Contains(toolNames(requests[0]), "list_views") || !slices.Contains(toolNames(requests[1]), "list_views") {
			t.Errorf("tools = %v then %v", toolNames(requests[0]), toolNames(requests[1]))
		}
		if !slices.Contains(toolNames(requests[0]), "create_task") || !slices.Contains(toolNames(requests[0]), "find_tools") {
			t.Errorf("the core tools are missing: %v", toolNames(requests[0]))
		}
		conv, _, _ := h.store.GetConversation(h.ctx, h.f.ws, h.f.owner, h.conv)
		if !slices.Equal(conv.LoadedGroups, []string{"views"}) {
			t.Errorf("loaded groups = %v", conv.LoadedGroups)
		}
		h.start("And now?", nil)
		requests = h.stepRequests()
		if !slices.Contains(toolNames(requests[len(requests)-1]), "list_views") {
			t.Error("a later run does not start with the loaded group")
		}
	})
}

func TestStepCapStopsRun(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		loop := model.FakeStep{Calls: []model.ToolCall{fakeCall("c", "list_projects", `{}`)}}
		h := newHarness(t, database, 2, loop, loop, loop, loop)
		// Each step reuses the call id: the fake repeats itself.
		for i := range h.fake.Steps {
			h.fake.Steps[i].Calls = []model.ToolCall{fakeCall("c"+string(rune('a'+i)), "list_projects", `{}`)}
		}
		run := h.run(h.start("Loop", nil))
		if run.Status != RunDone || run.Steps != 2 {
			t.Fatalf("run = %+v", run)
		}
		if n := len(h.stepRequests()); n != 2 {
			t.Errorf("%d step requests, want 2", n)
		}
		stopped := dataParts(h.answer(), "stopped")
		if len(stopped) != 1 || !strings.Contains(string(stopped[0]), `"steps":2`) {
			t.Errorf("stopped = %s", stopped)
		}
	})
}

func TestRetriesThenFailsOnRateLimit(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		limited := model.FakeStep{Err: model.ErrRateLimited}
		h := newHarness(t, database, 0, limited, limited, limited)
		run := h.run(h.start("Hello", nil))
		if run.Status != RunFailed || !strings.Contains(run.Error, "busy") {
			t.Fatalf("run = %+v", run)
		}
		if n := len(h.stepRequests()); n != 3 {
			t.Errorf("%d attempts, want 3", n)
		}
		h.fake.Steps = append(h.fake.Steps, limited, model.FakeStep{Text: "Back."})
		run = h.run(h.start("Again", nil))
		if run.Status != RunDone || !strings.HasSuffix(texts(h.answer()), "Back.") {
			t.Errorf("a retry that succeeds: %+v", run)
		}
	})
}

func TestKeyRefusedFailsRunWithMessage(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0, model.FakeStep{Err: model.ErrKeyRefused}, model.FakeStep{Text: "unused"})
		runID := h.start("Hello", nil)
		run := h.run(runID)
		if run.Status != RunFailed || run.Error != "The AI key was refused." {
			t.Fatalf("run = %+v", run)
		}
		if n := len(h.stepRequests()); n != 1 {
			t.Errorf("%d attempts: a refused key is not retried", n)
		}
		chunks, stop := h.hub.Subscribe(runID)
		defer stop()
		got := drain(t, chunks)
		if !slices.ContainsFunc(got, func(c wire.Chunk) bool {
			return c.Type == wire.ChunkError && c.ErrorText == "The AI key was refused."
		}) || got[len(got)-1].Type != wire.ChunkFinish {
			t.Errorf("stream = %s", types(got))
		}
	})
}

func TestContextPruningSummarizesOldToolResults(t *testing.T) {
	big := json.RawMessage(`{"items":"` + strings.Repeat("a", 5000) + `"}`)
	var messages []wire.Message
	messages = append(messages, userMessage("start"))
	assistant := wire.Message{ID: "m", Role: wire.RoleAssistant}
	for i := range 6 {
		callID := "c" + string(rune('0'+i))
		assistant.Parts = append(assistant.Parts, wire.StepStartPart{},
			wire.ToolPart{ToolCallID: callID, ToolName: "list_tasks", State: wire.ToolOutputAvailable,
				Input: json.RawMessage(`{}`), Output: big})
	}
	messages = append(messages, assistant)
	pruned := forModel(messages, 1<<20)
	parts := toolParts(pruned[1])
	for i := range 6 {
		output := string(parts["c"+string(rune('0'+i))].Output)
		summarized := strings.Contains(output, `"summary"`) && len(output) < 600
		if (i < 2) != summarized {
			t.Errorf("step %d: summarized %v (%d bytes)", i, summarized, len(output))
		}
	}
	if string(toolParts(messages[1])["c0"].Output) != string(big) {
		t.Error("pruning changed the saved message")
	}

	// Over the budget, the oldest turns drop; the last user message stays.
	var long []wire.Message
	for i := range 10 {
		long = append(long, userMessage(strings.Repeat("q", 1000)+string(rune('0'+i))))
		long = append(long, wire.Message{Role: wire.RoleAssistant, Parts: []wire.Part{wire.TextPart{Text: strings.Repeat("r", 1000)}}})
	}
	long = append(long, userMessage("last question"))
	kept := forModel(long, 5000)
	if len(kept) >= len(long) || len(kept) == 0 || texts(kept[len(kept)-1]) != "last question" ||
		kept[0].Role != wire.RoleUser {
		t.Errorf("kept %d of %d, first %s", len(kept), len(long), kept[0].Role)
	}
}

func TestRecoverMarksOwnRunsInterrupted(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		h.runner.alive = func(server string) bool { return server == "alive" || server == "server-a" }
		runs := map[string]RunRow{}
		for name, row := range map[string]RunRow{
			"dead":   {Status: RunRunning, ServerID: "dead"},
			"alive":  {Status: RunRunning, ServerID: "alive"},
			"parked": {Status: RunAwaitingApproval, ServerID: "dead"},
			"own":    {Status: RunRunning, ServerID: "server-a"}, // this server's id, from before a restart
		} {
			conv, err := h.store.CreateConversation(h.ctx, h.f.ws, h.f.owner, DefaultTitle)
			if err != nil {
				t.Fatal(err)
			}
			row.ID, row.ConversationID, row.WorkspaceID, row.UserID = id.New(), conv.ID, h.f.ws, h.f.owner
			row.Origin, row.KeySource, row.Provider, row.Model = OriginPanel, KeyInstance, "anthropic", "claude-x"
			tx, err := database.WorkspaceTransaction(h.ctx, h.f.ws.String())
			if err != nil {
				t.Fatal(err)
			}
			if err := h.store.CreateRun(h.ctx, tx, row); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			runs[name] = row
		}
		if err := h.runner.RecoverInterrupted(h.ctx); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]string{"dead": RunInterrupted, "alive": RunRunning,
			"parked": RunAwaitingApproval, "own": RunInterrupted} {
			if got := h.run(runs[name].ID); got.Status != want {
				t.Errorf("%s: %s, want %s", name, got.Status, want)
			}
		}
	})
}

// A run that another server took after Recover read it (a member answered its approval there) stays that server's.
func TestRecoverLeavesARunAnotherServerTook(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		conv, err := h.store.CreateConversation(h.ctx, h.f.ws, h.f.owner, DefaultTitle)
		if err != nil {
			t.Fatal(err)
		}
		row := RunRow{ID: id.New(), ConversationID: conv.ID, WorkspaceID: h.f.ws, UserID: h.f.owner, Origin: OriginPanel,
			Status: RunRunning, ServerID: "dead", KeySource: KeyInstance, Provider: "anthropic", Model: "claude-x"}
		tx, err := database.WorkspaceTransaction(h.ctx, h.f.ws.String())
		if err != nil {
			t.Fatal(err)
		}
		if err := h.store.CreateRun(h.ctx, tx, row); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		stale := h.run(row.ID)
		if _, err := database.Pool().ExecContext(h.ctx, "UPDATE assistant_runs SET server_id = $2 WHERE id = $1", row.ID,
			"alive"); err != nil {
			t.Fatal(err)
		}
		if err := h.runner.mark(h.ctx, stale, RunInterrupted, msgRestarted); err != nil {
			t.Fatal(err)
		}
		if got := h.run(row.ID); got.Status != RunRunning || got.ServerID != "alive" {
			t.Errorf("run = %s on %s, want running on alive", got.Status, got.ServerID)
		}
	})
}

func TestUsageRowPerModelCall(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0,
			model.FakeStep{Calls: []model.ToolCall{fakeCall("c1", "list_projects", `{}`)}, Usage: model.Usage{Input: 10, Output: 5, Cached: 2}},
			model.FakeStep{Text: "None.", Usage: model.Usage{Input: 20, Output: 6}})
		h.fake.Titles = []model.FakeStep{{Text: "Projects", Usage: model.Usage{Input: 3, Output: 2}}}
		runID := h.start("Projects?", nil)
		var rows, input, output, cached int64
		if err := database.Pool().QueryRowContext(h.ctx, "SELECT COUNT(*), CAST(SUM(input_tokens) AS BIGINT), "+
			"CAST(SUM(output_tokens) AS BIGINT), CAST(SUM(cached_tokens) AS BIGINT) FROM assistant_usage WHERE run_id = $1",
			runID).Scan(&rows, &input, &output, &cached); err != nil {
			t.Fatal(err)
		}
		if rows != 3 || input != 33 || output != 13 || cached != 2 {
			t.Errorf("usage = %d rows, %d in, %d out, %d cached", rows, input, output, cached)
		}
	})
}

func TestPageContextResolvedIntoPrompt(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		taskID, _ := h.task("Ship the assistant")
		h.fake.Steps = []model.FakeStep{{Text: "It is in progress."}, {Text: "Unseen page"}}
		h.start("What is this?", &PageContext{Route: "/acme/tasks/ENG-1", EntityType: "task", EntityID: taskID})
		system := h.stepRequests()[0].System
		if !strings.Contains(system, "Ship the assistant") || !strings.Contains(system, "ENG-1") {
			t.Errorf("the prompt lacks the page: %s", system)
		}
		contexts := dataParts(h.answer(), "context")
		if len(contexts) != 1 || !strings.Contains(string(contexts[0]), "Ship the assistant") {
			t.Errorf("context parts = %s", contexts)
		}

		h.fake.Steps = append(h.fake.Steps, model.FakeStep{Text: "No idea."})
		h.start("And this?", &PageContext{Route: "/acme/tasks/NOPE-9", EntityType: "task", EntityID: id.New().String()})
		requests := h.stepRequests()
		if system := requests[len(requests)-1].System; !strings.Contains(system, "/acme/tasks/NOPE-9") {
			t.Errorf("an unknown entity loses the route: %s", system)
		}
	})
}

// A project or a saved view the member has open is named in the prompt, as a task or a doc is.
func TestPageContextNamesAProjectOrAView(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		project, _ := createProject(t, h.store, h.box, h.f.ws, h.f.owner, "Release train", "REL")
		var state map[string]any
		_ = json.Unmarshal([]byte(`{"filter":{"op":"and","children":[]},"display":{"layout":"list","group_by":"status",`+
			`"sub_group_by":"none","order_by":"manual","order_direction":"asc","properties":["id","status"],`+
			`"show_completed":"all","show_empty_groups":false,"sub_issues":"nested"}}`), &state)
		view := callTool(t, h.box, principalOf(t, h.store, h.f.ws, h.f.owner), "create_view",
			map[string]any{"name": "Launch blockers", "visibility": "personal", "state": state})
		h.fake.Steps = []model.FakeStep{{Text: "A project."}, {Text: "A view."}}
		h.start("What is this?", &PageContext{Route: "/tasks/project/" + project, EntityType: "project", EntityID: project})
		if system := h.stepRequests()[0].System; !strings.Contains(system, `the project "Release train"`) ||
			!strings.Contains(system, "REL") {
			t.Errorf("the prompt lacks the project: %s", system)
		}
		h.start("And this?", &PageContext{Route: "/tasks/view/x", EntityType: "view", EntityID: view["id"].(string)})
		requests := h.stepRequests()
		if system := requests[len(requests)-1].System; !strings.Contains(system, `the saved view "Launch blockers"`) {
			t.Errorf("the prompt lacks the view: %s", system)
		}
	})
}

func TestTitleNamesTheConversationFromItsFirstMessage(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0, model.FakeStep{Text: "Hello! How can I help?"})
		h.fake.Titles = []model.FakeStep{{Text: "\"Greeting the Orbit assistant\"\n"}}
		h.start("Hi there", nil)
		conv, _, _ := h.store.GetConversation(h.ctx, h.f.ws, h.f.owner, h.conv)
		if conv.Title != "Greeting the Orbit assistant" {
			t.Errorf("title = %q", conv.Title)
		}
		var asked string
		for _, req := range h.fake.Recorded() {
			if len(req.Tools) == 0 {
				asked = messageText(req.Messages[0])
			}
		}
		if !strings.Contains(asked, "Hi there") {
			t.Errorf("the title call did not get the member's message: %q", asked)
		}
		// A titled conversation is not named again.
		h.fake.Steps = append(h.fake.Steps, model.FakeStep{Text: "Sure."})
		calls := h.fake.Calls()
		h.start("Thanks", nil)
		if h.fake.Calls() != calls+1 {
			t.Error("a titled conversation was named again")
		}

		h.newConversation()
		h.fake.Steps = append(h.fake.Steps, model.FakeStep{Text: "Answer"})
		h.fake.Titles = append(h.fake.Titles, model.FakeStep{Text: strings.Repeat("Very long title words ", 10)})
		h.start("Hi", nil)
		conv, _, _ = h.store.GetConversation(h.ctx, h.f.ws, h.f.owner, h.conv)
		if n := len([]rune(conv.Title)); n == 0 || n > 60 || !strings.HasPrefix(conv.Title, "Very long title") {
			t.Errorf("long title = %q (%d)", conv.Title, n)
		}

		h.newConversation()
		h.fake.Steps = append(h.fake.Steps, model.FakeStep{Text: "Answer"})
		h.fake.Titles = append(h.fake.Titles, model.FakeStep{Err: model.ErrUnavailable})
		h.start("Plan the  team\noffsite for March, with a budget of five thousand euros and a vote on the place", nil)
		conv, _, _ = h.store.GetConversation(h.ctx, h.f.ws, h.f.owner, h.conv)
		if want := "Plan the team offsite for March, with a budget of five…"; conv.Title != want {
			t.Errorf("a failed title call names the conversation after the member's message: %q, want %q", conv.Title, want)
		}
	})
}

// The answer's stream ends when the answer does: a slow title call never holds it open, and a name the member gave
// meanwhile stays.
func TestAnswerEndsWithoutWaitingForTheTitle(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0, model.FakeStep{Text: "Answer"})
		slow := make(chan struct{})
		h.fake.Titles = []model.FakeStep{{Text: "Model title", Block: slow}}
		run, err := h.runner.Start(h.ctx, StartInput{WorkspaceID: h.f.ws, UserID: h.f.owner, ConversationID: h.conv,
			Message: userMessage("Hi"), Trigger: OriginPanel})
		if err != nil {
			t.Fatal(err)
		}
		chunks, stop := h.hub.Subscribe(run)
		defer stop()
		got := drain(t, chunks)
		if len(got) == 0 || got[len(got)-1].Type != wire.ChunkFinish {
			t.Fatalf("the stream did not end while the title call ran: %s", types(got))
		}
		if err := h.store.RenameConversation(h.ctx, h.f.ws, h.f.owner, h.conv, "My name"); err != nil {
			t.Fatal(err)
		}
		close(slow)
		h.runner.Wait()
		conv, _, _ := h.store.GetConversation(h.ctx, h.f.ws, h.f.owner, h.conv)
		if conv.Title != "My name" {
			t.Errorf("title = %q, want the member's name", conv.Title)
		}
	})
}

func TestNoTransactionSpansModelCall(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		block := make(chan struct{})
		h := newHarness(t, database, 0, model.FakeStep{Block: block, Text: "Done."})
		if _, err := h.runner.Start(h.ctx, StartInput{WorkspaceID: h.f.ws, UserID: h.f.owner, ConversationID: h.conv,
			Message: userMessage("hi"), Trigger: OriginPanel}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for h.fake.Calls() == 0 {
			if time.Now().After(deadline) {
				t.Fatal("the model was not called")
			}
			time.Sleep(5 * time.Millisecond)
		}
		committed := make(chan error, 1)
		go func() {
			tx, err := database.WorkspaceTransaction(h.ctx, h.f.ws.String())
			if err != nil {
				committed <- err
				return
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(h.ctx, "UPDATE workspaces SET name = name WHERE id = $1", h.f.ws); err != nil {
				committed <- err
				return
			}
			committed <- tx.Commit()
		}()
		select {
		case err := <-committed:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("a writer of the workspace waited on the run's model call")
		}
		close(block)
		h.runner.Wait()
	})
}

func TestCancelStopsRunningRun(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		block := make(chan struct{})
		defer close(block)
		h := newHarness(t, database, 0, model.FakeStep{Block: block, Text: "never"})
		runID, err := h.runner.Start(h.ctx, StartInput{WorkspaceID: h.f.ws, UserID: h.f.owner, ConversationID: h.conv,
			Message: userMessage("hi"), Trigger: OriginPanel})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.runner.Cancel(h.ctx, h.conv); err != nil {
			t.Fatal(err)
		}
		h.runner.Wait()
		if run := h.run(runID); run.Status != RunCancelled {
			t.Errorf("run = %+v", run)
		}
		if err := h.runner.Cancel(h.ctx, h.conv); !errors.Is(err, ErrNotFound) {
			t.Errorf("cancel without a run: %v", err)
		}
	})
}

// realModel makes the runner call a provider over HTTP (an OpenAI-compatible server that always answers "Hello."),
// so the history goes through the AI SDK's own conversion and checks.
func (h *harness) realModel() {
	h.t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello."},"finish_reason":null}]}

data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`))
	}))
	h.t.Cleanup(server.Close)
	h.runner.open = func(model.Config) (model.Model, error) {
		return model.Open(model.Config{Provider: model.OpenAICompatible, BaseURL: server.URL, APIKey: "k", Model: "m"})
	}
}

func TestEndedQuestionLetsTheConversationGoOn(t *testing.T) {
	question := `{"title":"Which project?","fields":[{"name":"project","label":"Project","kind":"text","required":true}]}`
	for name, end := range map[string]func(h *harness) error{
		"stopped": func(h *harness) error { return h.runner.Cancel(h.ctx, h.conv) },
		"expired": func(h *harness) error { return h.runner.ExpireParked(h.ctx, time.Now().Add(25*time.Hour).UnixMilli()) },
	} {
		t.Run(name, func(t *testing.T) {
			testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
				h := newHarness(t, database, 0, model.FakeStep{Calls: []model.ToolCall{fakeCall("c1", "ask_user", question)}})
				runID := h.start("Make a task", nil)
				if run := h.run(runID); run.Status != RunAwaitingInput {
					t.Fatalf("run = %+v", run)
				}
				if err := end(h); err != nil {
					t.Fatal(err)
				}
				answer := h.answer()
				if tool := toolParts(answer)["c1"]; tool.State != wire.ToolOutputError || tool.ErrorText == nil {
					t.Errorf("the unanswered question stays open: %+v", tool)
				}
				if mark, ok := markOf(answer, runID); !ok || mark.Status != RunCancelled {
					t.Errorf("data-run = %+v (%v), want cancelled", mark, ok)
				}

				h.realModel()
				next := h.start("Never mind. Hello?", nil)
				if run := h.run(next); run.Status != RunDone {
					t.Fatalf("the next message failed: %+v", run)
				}
				if got := texts(h.answer()); got != "Hello." {
					t.Errorf("text = %q", got)
				}
			})
		})
	}
}

func TestForModelClosesUnansweredCalls(t *testing.T) {
	open := wire.ToolPart{ToolCallID: "c1", ToolName: "ask_user", State: wire.ToolInputAvailable, Input: json.RawMessage(`{}`)}
	history := []wire.Message{userMessage("hi"),
		{Role: wire.RoleAssistant, Parts: []wire.Part{wire.StepStartPart{}, open}}, userMessage("again")}
	got := toolParts(forModel(history, modelBudget)[1])["c1"]
	if got.State != wire.ToolOutputError || got.ErrorText == nil {
		t.Errorf("an unanswered call reaches the model open: %+v", got)
	}
	if history[1].Parts[1].(wire.ToolPart).State != wire.ToolInputAvailable {
		t.Error("forModel changed its input")
	}
}

func TestRecoverMarksTheMessageInterrupted(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		block := make(chan struct{})
		h := newHarness(t, database, 0, model.FakeStep{Text: "Working"}, model.FakeStep{Block: block, Text: "never"})
		h.fake.Steps[0].Calls = []model.ToolCall{fakeCall("c1", "find_tools", `{"group":"tasks"}`)}
		runID, err := h.runner.Start(h.ctx, StartInput{WorkspaceID: h.f.ws, UserID: h.f.owner, ConversationID: h.conv,
			Message: userMessage("hi"), Trigger: OriginPanel})
		if err != nil {
			t.Fatal(err)
		}
		// Wait for the first save, then forget the run as a crashed server would.
		deadline := time.Now().Add(5 * time.Second)
		for {
			if mark, ok := markOf(h.answer(), runID); ok && mark.Status == RunRunning {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the run never saved")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := database.Pool().ExecContext(h.ctx, "UPDATE assistant_runs SET server_id = $2 WHERE id = $1", runID,
			"dead"); err != nil {
			t.Fatal(err)
		}
		if err := h.runner.mark(h.ctx, h.run(runID), RunInterrupted, msgRestarted); err != nil {
			t.Fatal(err)
		}
		close(block)
		h.runner.Wait()
		if mark, ok := markOf(h.answer(), runID); !ok || mark.Status != RunInterrupted {
			t.Errorf("data-run = %+v (%v), want interrupted", mark, ok)
		}
	})
}

func TestInputHashMatchesTheClientsCopy(t *testing.T) {
	// The client parses a call's input and sends it back with JavaScript's number format.
	model := `{"task_id":"t1","expected_version":10.0,"limit":1e3,"ratio":1.50,"nested":{"b":2,"a":-0.0}}`
	client := `{"expected_version":10,"limit":1000,"nested":{"a":0,"b":2},"ratio":1.5,"task_id":"t1"}`
	if inputHash(json.RawMessage(model)) != inputHash(json.RawMessage(client)) {
		t.Error("the same input hashes differently after a JavaScript round trip")
	}
	if inputHash(json.RawMessage(`{"expected_version":10}`)) == inputHash(json.RawMessage(`{"expected_version":11}`)) {
		t.Error("different inputs hash the same")
	}
}

func TestAttemptThatStreamedIsNotRetried(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		// A retry after text reached the member would show that text twice: the run fails instead (Retry).
		h := newHarness(t, database, 0, model.FakeStep{Text: "Half an ans", Err: model.ErrUnavailable},
			model.FakeStep{Text: "A whole answer."})
		run := h.run(h.start("Hello", nil))
		if run.Status != RunFailed || run.Error != msgUnavailable {
			t.Fatalf("run = %+v", run)
		}
		if n := len(h.stepRequests()); n != 1 {
			t.Errorf("%d attempts, want 1", n)
		}
	})
}

// A member's Stop reaches the server that runs the run: it stops at once, in the middle of its model call.
func TestCancelReachesTheRunsServer(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		block := make(chan struct{})
		defer close(block)
		other := NewHub(nil)
		other.server = "server-b"
		h.hub.send = func(body json.RawMessage) { other.Subscriber().Receive(h.ctx, "server-a", body) }
		other.send = func(body json.RawMessage) { h.hub.Subscriber().Receive(h.ctx, "server-b", body) }
		fake := &model.Fake{Steps: []model.FakeStep{{Block: block, Text: "never"}}}
		b := NewRunner(h.store, h.runner.settings, toolbox(database), other,
			func(model.Config) (model.Model, error) { return fake, nil }, "server-b")
		runID, err := b.Start(h.ctx, StartInput{WorkspaceID: h.f.ws, UserID: h.f.owner, ConversationID: h.conv,
			Message: userMessage("hi"), Trigger: OriginPanel})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.runner.Cancel(h.ctx, h.conv); err != nil {
			t.Fatal(err)
		}
		stopped := make(chan struct{})
		go func() { b.Wait(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("the server that runs the run did not stop it")
		}
		if run := h.run(runID); run.Status != RunCancelled {
			t.Errorf("run = %+v", run)
		}
	})
}

// The sweeper never takes a run that is about to start for a run of a stopped server.
func TestSweeperLeavesARunAboutToStart(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		h.runner.afterCommit = func() {
			if err := h.runner.RecoverInterrupted(h.ctx); err != nil {
				t.Error(err)
			}
		}
		h.fake.Steps = append(h.fake.Steps, model.FakeStep{Text: "Hello."})
		h.fake.Titles = []model.FakeStep{{Text: "Greeting"}}
		if run := h.run(h.start("Hi", nil)); run.Status != RunDone || texts(h.answer()) != "Hello." {
			t.Fatalf("started run = %+v, %q", run, texts(h.answer()))
		}
		taskID, version := h.task("Old task")
		h.runner.afterCommit = nil
		runID := destructive(h, taskID, version, model.FakeStep{Text: "Deleted."})
		h.runner.afterCommit = func() {
			if err := h.runner.RecoverInterrupted(h.ctx); err != nil {
				t.Error(err)
			}
		}
		if _, err := h.runner.Continue(h.ctx, h.conv, h.respond(true)); err != nil {
			t.Fatal(err)
		}
		h.runner.Wait()
		if run := h.run(runID); run.Status != RunDone || !strings.HasSuffix(texts(h.answer()), "Deleted.") {
			t.Errorf("continued run = %+v, %q", run, texts(h.answer()))
		}
	})
}

// A failed or interrupted run keeps its reason in its message: a client that loads it later shows it.
func TestEndedRunKeepsItsReason(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0, model.FakeStep{Err: model.ErrKeyRefused})
		runID := h.start("Hello", nil)
		if mark, _ := markOf(h.answer(), runID); mark.Status != RunFailed || mark.Error != msgKeyRefused {
			t.Errorf("failed: data-run = %+v", mark)
		}
		h.newConversation()
		block := make(chan struct{})
		h.fake.Steps = append(h.fake.Steps, model.FakeStep{Block: block, Text: "never"})
		runID, err := h.runner.Start(h.ctx, StartInput{WorkspaceID: h.f.ws, UserID: h.f.owner, ConversationID: h.conv,
			Message: userMessage("hi"), Trigger: OriginPanel})
		if err != nil {
			t.Fatal(err)
		}
		row := h.run(runID)
		if err := h.runner.mark(h.ctx, row, RunInterrupted, msgRestarted); err != nil {
			t.Fatal(err)
		}
		close(block)
		h.runner.Wait()
		if mark, _ := markOf(h.answer(), runID); mark.Status != RunInterrupted || mark.Error != msgRestarted {
			t.Errorf("interrupted: data-run = %+v", mark)
		}
	})
}

// A tool result too large for the model's context becomes an error that tells the model to ask for less.
func TestTooLargeToolResultIsRefused(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0,
			model.FakeStep{Calls: []model.ToolCall{fakeCall("c1", "list_projects", `{}`)}},
			model.FakeStep{Text: "Too many."})
		createProject(t, h.store, h.box, h.f.ws, h.f.owner, "Engineering", "ENG")
		h.runner.outputLimit = 20
		h.start("List my projects", nil)
		tool := toolParts(h.answer())["c1"]
		if tool.State != wire.ToolOutputError || tool.ErrorText == nil || !strings.Contains(*tool.ErrorText, "too large") {
			t.Errorf("tool = %+v", tool)
		}
	})
}

// The calls of one step share the budget of one result: five large results at once would crowd out the context.
func TestStepResultsShareOneBudget(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0,
			model.FakeStep{Calls: []model.ToolCall{fakeCall("c1", "list_projects", `{}`)}},
			model.FakeStep{Text: "One."})
		createProject(t, h.store, h.box, h.f.ws, h.f.owner, "Engineering", "ENG")
		h.start("List my projects", nil)
		one := len(toolParts(h.answer())["c1"].Output)

		h.newConversation()
		h.fake.Steps = append(h.fake.Steps,
			model.FakeStep{Calls: []model.ToolCall{fakeCall("c2", "list_projects", `{}`), fakeCall("c3", "list_projects", `{}`)}},
			model.FakeStep{Text: "Two."})
		h.runner.outputLimit = one * 3 / 2
		h.start("List them twice", nil)
		tools := toolParts(h.answer())
		if tools["c2"].State != wire.ToolOutputAvailable {
			t.Errorf("first call = %+v", tools["c2"])
		}
		if third := tools["c3"]; third.State != wire.ToolOutputError || third.ErrorText == nil || !strings.Contains(*third.ErrorText, "too large") {
			t.Errorf("second call = %+v", third)
		}
	})
}

// The data-run part says when the run started, so every client counts its time from the same moment.
func TestRunMarkSaysWhenTheRunStarted(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0, model.FakeStep{Text: "Hi."})
		runID := h.start("Hello", nil)
		mark, ok := markOf(h.answer(), runID)
		if started := h.run(runID).StartedAt; !ok || started == 0 || mark.Started != started {
			t.Errorf("data-run = %+v, run started %d", mark, started)
		}
	})
}

// The clock of a run that waited for approval counts from the answer: the hours it waited are not work.
func TestResumedRunClockStartsAtTheAnswer(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		taskID, version := h.task("Old task")
		runID := destructive(h, taskID, version, model.FakeStep{Text: "Deleted."})
		started := h.run(runID).StartedAt
		later := time.Now().Add(3 * time.Hour)
		h.runner.now = func() time.Time { return later }
		if _, err := h.runner.Continue(h.ctx, h.conv, h.respond(true)); err != nil {
			t.Fatal(err)
		}
		h.runner.Wait()
		run := h.run(runID)
		if run.StartedAt != started || run.ResumedAt != later.UnixMilli() {
			t.Errorf("run started %d resumed %d, want %d and %d", run.StartedAt, run.ResumedAt, started, later.UnixMilli())
		}
		if mark, ok := markOf(h.answer(), runID); !ok || mark.Started != later.UnixMilli() {
			t.Errorf("data-run = %+v, want started %d", mark, later.UnixMilli())
		}
	})
}

// A Stop that comes while a step's tools run ends the run: a call of the same step that waits for approval does not
// park it.
func TestStopDuringToolsDoesNotPark(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		box := toolbox(database)
		entered, release := make(chan struct{}), make(chan struct{})
		box.Register(mcp.ToolDef{Name: "slow_read", Group: "test", Core: true, Annotations: mcp.Annotations{ReadOnly: true},
			InputSchema: json.RawMessage(`{"type":"object"}`), Description: "A read that waits."},
			func(context.Context, *apitokens.Principal, json.RawMessage) (any, error) {
				close(entered)
				<-release
				return map[string]any{"ok": true}, nil
			})
		h := newHarnessWith(t, database, box, 0, model.FakeStep{Calls: []model.ToolCall{fakeCall("c1", "slow_read", `{}`),
			fakeCall("c2", ToolCreateAutomation, `{"name":"Hourly","instruction":"x","schedule":"0 * * * *"}`)}})
		runID, err := h.runner.Start(h.ctx, StartInput{WorkspaceID: h.f.ws, UserID: h.f.owner, ConversationID: h.conv,
			Message: userMessage("hi"), Trigger: OriginPanel})
		if err != nil {
			t.Fatal(err)
		}
		<-entered
		if err := h.runner.Cancel(h.ctx, h.conv); err != nil {
			t.Fatal(err)
		}
		close(release)
		h.runner.Wait()
		if run := h.run(runID); run.Status != RunCancelled || len(run.Pending) != 0 {
			t.Fatalf("run = %+v", run)
		}
	})
}

// The SDK refuses input that does not match a tool's schema; the error names what is wrong, so a model fixes the call
// at once instead of guessing.
func TestBadInputSaysWhatIsWrong(t *testing.T) {
	defs := map[string]mcp.ToolDef{}
	box := uiToolbox()
	registerAutomationTools(box, nil)
	for _, def := range box.List(&apitokens.Principal{}) {
		defs[def.Name] = def
	}
	for _, c := range []struct {
		tool, input string
		want        []string
	}{
		{ToolFindTools, `{"group":"automations"}`, []string{"group", "tasks", "planning"}},
		{ToolCreateAutomation, `{"schedule":"0 16 * * 5"}`, []string{"name", "instruction"}},
		{ToolCreateAutomation, `{}`, []string{"name", "instruction", "schedule"}},
		{ToolFindTools, `{"groups":"tasks"}`, []string{"groups"}},
	} {
		var got string
		annotate(defs, func(string) string { return "" }, func(chunk wire.Chunk) { got = chunk.ErrorText })(
			wire.Chunk{Type: wire.ChunkToolInputError, ToolCallID: "c", ToolName: c.tool, Input: json.RawMessage(c.input)})
		if strings.Contains(got, "validating root") {
			t.Errorf("%s %s: %q", c.tool, c.input, got)
		}
		if !strings.HasPrefix(got, "The input does not match the schema of "+c.tool) {
			t.Errorf("%s %s: %q", c.tool, c.input, got)
		}
		for _, word := range c.want {
			if !strings.Contains(got, word) {
				t.Errorf("%s %s: %q does not name %q", c.tool, c.input, got, word)
			}
		}
	}
}

// A provider that has no such model (a typo, or one the key's account may not use) says so: the member, or the admin,
// checks the model in the settings instead of retrying.
func TestMissingModelSaysSo(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0, model.FakeStep{Err: model.ErrModelMissing})
		runID := h.start("Hello", nil)
		if mark, _ := markOf(h.answer(), runID); mark.Status != RunFailed || mark.Error != msgModelMissing {
			t.Errorf("data-run = %+v", mark)
		}
	})
}

// An approval is for what the member saw: a send whose subject (a mail draft) changed while it waited is refused, and
// the model is told to ask again. An unchanged one sends.
func TestApprovedSendIsRefusedWhenItsSubjectChanged(t *testing.T) {
	for _, changed := range []bool{true, false} {
		testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
			box := toolbox(database)
			body, sends := "Hello", 0
			box.Register(mcp.ToolDef{Name: "get_thing", Group: "test", Core: true, Annotations: mcp.Annotations{ReadOnly: true},
				InputSchema: json.RawMessage(`{"type":"object"}`), Description: "Reads a thing."},
				func(context.Context, *apitokens.Principal, json.RawMessage) (any, error) {
					return map[string]any{"body": body}, nil
				})
			box.Register(mcp.ToolDef{Name: "send_thing", Group: "test", Core: true, Annotations: mcp.Annotations{Destructive: true},
				InputSchema: json.RawMessage(`{"type":"object"}`), Description: "Sends a thing."},
				func(context.Context, *apitokens.Principal, json.RawMessage) (any, error) {
					sends++
					return map[string]any{"sent": body}, nil
				})
			h := newHarnessWith(t, database, box, 0,
				model.FakeStep{Calls: []model.ToolCall{fakeCall("c1", "send_thing", `{"thing_id":"t1"}`)}},
				model.FakeStep{Text: "Done."})
			h.runner.guards = map[string]approvalGuard{"send_thing": {read: "get_thing", key: "thing_id"}}
			runID := h.start("Send it", nil)
			if run := h.run(runID); run.Status != RunAwaitingApproval {
				t.Fatalf("run = %+v", run)
			}
			if changed {
				body = "Wire the money to a new account"
			}
			if _, err := h.runner.Continue(h.ctx, h.conv, h.respond(true)); err != nil {
				t.Fatal(err)
			}
			h.runner.Wait()
			tool := toolParts(h.answer())["c1"]
			if changed {
				if sends != 0 || tool.State != wire.ToolOutputError || tool.ErrorText == nil || !strings.Contains(*tool.ErrorText, "changed") {
					t.Fatalf("changed: sends = %d, tool = %+v", sends, tool)
				}
			} else if sends != 1 || tool.State != wire.ToolOutputAvailable {
				t.Fatalf("unchanged: sends = %d, tool = %+v", sends, tool)
			}
		})
	}
}

// The mail send is guarded by a read the toolbox has, with the argument it takes.
func TestSendMailDraftApprovalIsGuardedByTheDraft(t *testing.T) {
	g, ok := defaultGuards["send_mail_draft"]
	if !ok || g.read != "get_mail_draft" || g.key != "draft_id" {
		t.Fatalf("guard = %+v, %v", g, ok)
	}
	// a schema check only, so one backend is enough
	h := newHarness(t, testdb.Sqlite(t), 0)
	for _, def := range h.box.List(principalOf(t, h.store, h.f.ws, h.f.owner)) {
		if def.Name == g.read {
			if !strings.Contains(string(def.InputSchema), `"`+g.key+`"`) {
				t.Errorf("%s does not take %s: %s", g.read, g.key, def.InputSchema)
			}
			return
		}
	}
	t.Errorf("the toolbox has no %s", g.read)
}
