package assistant

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/assistant/model"
	"github.com/coollabsio/orbit/server/internal/live/cluster"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// dueAutomation is an automation of the owner whose run is due a minute ago.
func (h *harness) dueAutomation(instruction string) Automation {
	h.t.Helper()
	a, err := h.store.CreateAutomation(h.ctx, h.f.ws, h.f.owner, AutomationInput{Name: ptr("Weekly summary"),
		Instruction: ptr(instruction), Schedule: ptr("0 9 * * 1"), Timezone: ptr("UTC")}, time.Now())
	if err != nil {
		h.t.Fatal(err)
	}
	h.makeDue(a.ID)
	return a
}

func (h *harness) makeDue(automation id.ID) {
	h.t.Helper()
	if _, err := h.db.Pool().ExecContext(h.ctx, "UPDATE assistant_automations SET next_run_at = $1 WHERE id = $2",
		time.Now().Add(-time.Minute).UnixMilli(), automation); err != nil {
		h.t.Fatal(err)
	}
}

// runDue runs the due automations as the sweeper does and waits for their runs.
func (h *harness) runDue() {
	h.t.Helper()
	if err := h.runner.RunDueAutomations(h.ctx); err != nil {
		h.t.Fatal(err)
	}
	h.runner.Wait()
}

type notice struct {
	Conversation   id.ID
	Notice, Title  string
	Detail         *string
	Actor, Kind    string
	RecipientIsMe  bool
	WorkspaceMatch bool
}

// automationConversation is a conversation of the automation, as its runs make.
func (h *harness) automationConversation(automation id.ID) id.ID {
	h.t.Helper()
	conv, err := h.store.createAutomationConversation(h.ctx, h.f.ws, h.f.owner, automation, "Run")
	if err != nil {
		h.t.Fatal(err)
	}
	return conv
}

func (h *harness) notices() []notice {
	h.t.Helper()
	rows, err := h.db.Pool().QueryContext(h.ctx, "SELECT assistant_conversation_id, assistant_notice, assistant_title, "+
		"assistant_detail, actor_user_id, kind, recipient_user_id, workspace_id FROM notifications WHERE kind = 'assistant' "+
		"ORDER BY created_at, id")
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var out []notice
	for rows.Next() {
		var (
			n               notice
			recipient, work id.ID
		)
		if err := rows.Scan(&n.Conversation, &n.Notice, &n.Title, &n.Detail, &n.Actor, &n.Kind, &recipient, &work); err != nil {
			h.t.Fatal(err)
		}
		n.RecipientIsMe, n.WorkspaceMatch = recipient == h.f.owner, work == h.f.ws
		out = append(out, n)
	}
	return out
}

func (h *harness) automationConversations(automation id.ID) []Conversation {
	h.t.Helper()
	rows, err := h.db.Pool().QueryContext(h.ctx, "SELECT "+conversationColumns+" FROM assistant_conversations "+
		"WHERE automation_id = $1 ORDER BY created_at", automation)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var out []Conversation
	for rows.Next() {
		c, err := scanConversation(rows)
		if err != nil {
			h.t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func TestDueAutomationRunsOnce(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0, model.FakeStep{Text: "Here is your week."})
		a := h.dueAutomation("Summarize my week")
		other := NewRunner(h.store, h.runner.settings, toolbox(database), NewHub(cluster.Of(database)),
			func(model.Config) (model.Model, error) { return h.fake, nil }, "server-b")
		h.runDue()
		if err := other.RunDueAutomations(h.ctx); err != nil {
			t.Fatal(err)
		}
		other.Wait()
		convs := h.automationConversations(a.ID)
		if len(convs) != 1 || convs[0].AutomationID == nil || *convs[0].AutomationID != a.ID ||
			!strings.HasPrefix(convs[0].Title, "Weekly summary — ") {
			t.Fatalf("conversations = %+v", convs)
		}
		h.conv = convs[0].ID
		_, messages, err := h.store.GetConversation(h.ctx, h.f.ws, h.f.owner, h.conv)
		if err != nil || len(messages) != 2 || texts(decodeMessage(t, messages[0])) != "Summarize my week" {
			t.Fatalf("messages = %+v, %v", messages, err)
		}
		runs, err := h.store.AutomationRuns(h.ctx, h.f.ws, h.f.owner, a.ID)
		if err != nil || len(runs) != 1 || runs[0].Status != RunDone {
			t.Fatalf("runs = %+v, %v", runs, err)
		}
		var origin string
		if err := database.Pool().QueryRowContext(h.ctx, "SELECT origin FROM assistant_runs WHERE conversation_id = $1",
			h.conv).Scan(&origin); err != nil || origin != OriginAutomation {
			t.Fatalf("origin = %q, %v", origin, err)
		}
		after, err := h.store.GetAutomation(h.ctx, h.f.ws, h.f.owner, a.ID)
		if err != nil || after.NextRunAt == nil || *after.NextRunAt <= time.Now().UnixMilli() || after.LastRunAt == nil {
			t.Fatalf("after = %+v, %v", after, err)
		}
	})
}

func TestAutomationAnswerGoesToTheInbox(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0, model.FakeStep{Text: "You finished " + strings.Repeat("a lot ", 80)})
		a := h.dueAutomation("Summarize my week")
		if _, err := database.Pool().ExecContext(h.ctx, "UPDATE assistant_automations SET failures = 2 WHERE id = $1", a.ID); err != nil {
			t.Fatal(err)
		}
		h.runDue()
		notices := h.notices()
		if len(notices) != 1 || notices[0].Notice != "answered" || notices[0].Title != "Weekly summary" ||
			notices[0].Detail == nil || !strings.HasPrefix(*notices[0].Detail, "You finished a lot") ||
			len([]rune(*notices[0].Detail)) > 300 || !notices[0].RecipientIsMe || !notices[0].WorkspaceMatch ||
			notices[0].Actor != h.f.owner.String() {
			t.Fatalf("notices = %+v", notices)
		}
		if convs := h.automationConversations(a.ID); notices[0].Conversation != convs[0].ID {
			t.Fatalf("notice conversation %s, want %s", notices[0].Conversation, convs[0].ID)
		}
		if after, _ := h.store.GetAutomation(h.ctx, h.f.ws, h.f.owner, a.ID); after.Failures != 0 {
			t.Fatalf("failures after a done run = %d", after.Failures)
		}
	})
}

// The inbox and a push show plain text: an answer's Markdown reads as its words.
func TestAutomationNoticeIsPlainText(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0, model.FakeStep{Text: "## Summary\n\n**4 tasks** done, see [ENG-12](/tasks/t1) and `ENG_14`:\n\n- one_two\n1. three\n> *quoted*"})
		h.dueAutomation("Summarize my week")
		h.runDue()
		notices := h.notices()
		want := "Summary 4 tasks done, see ENG-12 and ENG_14: one_two three quoted"
		if len(notices) != 1 || notices[0].Detail == nil || *notices[0].Detail != want {
			t.Fatalf("notices = %+v, want detail %q", notices, want)
		}
	})
}

// The lines the model writes between its tool calls narrate the work; the inbox gets only what it answered.
func TestAutomationNoticeLeavesOutTheWork(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0,
			model.FakeStep{Text: "I'll start by finding your tasks.", Calls: []model.ToolCall{fakeCall("c1", "list_projects", `{}`)}},
			model.FakeStep{Text: "You finished 2 tasks this week."})
		h.dueAutomation("Summarize my week")
		h.runDue()
		notices := h.notices()
		if len(notices) != 1 || notices[0].Detail == nil || *notices[0].Detail != "You finished 2 tasks this week." {
			t.Fatalf("notices = %+v", notices)
		}
	})
}

// A run stopped at the step limit has no answer: its notice says so, not the narration of its work.
func TestAutomationStoppedAtTheStepLimitSaysSo(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 2,
			model.FakeStep{Text: "I'll start by finding your tasks.", Calls: []model.ToolCall{fakeCall("c1", "list_projects", `{}`)}},
			model.FakeStep{Text: "Let me look again.", Calls: []model.ToolCall{fakeCall("c2", "list_projects", `{}`)}},
			model.FakeStep{Text: "Never reached."})
		h.dueAutomation("Summarize my week")
		h.runDue()
		notices := h.notices()
		want := "Stopped after 2 steps before answering. Open it in the assistant to continue."
		if len(notices) != 1 || notices[0].Detail == nil || *notices[0].Detail != want {
			t.Fatalf("notices = %+v, want detail %q", notices, want)
		}
	})
}

func TestAutomationThatChangedSomethingSendsNoAnswer(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0,
			model.FakeStep{Calls: []model.ToolCall{fakeCall("c1", ToolRemember, `{"content":"Likes Monday summaries"}`)}},
			model.FakeStep{Text: "Saved."})
		h.dueAutomation("Remember that I like Monday summaries")
		h.runDue()
		if notices := h.notices(); len(notices) != 0 {
			t.Fatalf("notices = %+v", notices)
		}
	})
}

func TestAutomationApprovalNotifies(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		taskID, version := h.task("Old task")
		input, _ := json.Marshal(map[string]any{"task_id": taskID, "expected_version": version})
		h.fake.Steps = []model.FakeStep{
			{Calls: []model.ToolCall{fakeCall("c1", "find_tools", `{"group":"tasks"}`)}},
			{Calls: []model.ToolCall{fakeCall("c2", "delete_task", string(input))}},
			{Text: "Deleted."}}
		a := h.dueAutomation("Delete my old task")
		h.runDue()
		notices := h.notices()
		if len(notices) != 1 || notices[0].Notice != "approval" || notices[0].Detail == nil ||
			*notices[0].Detail != "Waiting for your approval to delete task." {
			t.Fatalf("notices = %+v", notices)
		}
		if runs, _ := h.store.AutomationRuns(h.ctx, h.f.ws, h.f.owner, a.ID); len(runs) != 1 || runs[0].Status != RunAwaitingApproval {
			t.Fatalf("runs = %+v", runs)
		}
		if _, err := h.runner.AnswerApprovals(h.ctx, h.f.ws, h.f.owner, notices[0].Conversation, true); err != nil {
			t.Fatal(err)
		}
		h.runner.Wait()
		if notices := h.notices(); len(notices) != 1 {
			t.Fatalf("a run that changed something sent its answer too: %+v", notices)
		}
	})
}

// A server that stops in the middle of a run is not the automation's fault: the run counts as no failure.
func TestInterruptedAutomationRunIsNoFailure(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		a := h.dueAutomation("Summarize my week")
		for range automationFailureLimit {
			h.runner.automationSettled(RunRow{Origin: OriginAutomation, Status: RunInterrupted, WorkspaceID: h.f.ws,
				UserID: h.f.owner, ConversationID: h.automationConversation(a.ID)})
		}
		after, _ := h.store.GetAutomation(h.ctx, h.f.ws, h.f.owner, a.ID)
		if after.Failures != 0 || !after.Enabled {
			t.Fatalf("after interrupted runs: %+v", after)
		}
	})
}

func TestThreeFailuresTurnItOff(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		a := h.dueAutomation("Summarize my week")
		for i := range automationFailureLimit {
			h.fake.Steps = append(h.fake.Steps, model.FakeStep{Err: model.ErrKeyRefused})
			h.makeDue(a.ID)
			h.runDue()
			after, err := h.store.GetAutomation(h.ctx, h.f.ws, h.f.owner, a.ID)
			if err != nil || after.Failures != int64(i+1) {
				t.Fatalf("after failure %d: %+v, %v", i+1, after, err)
			}
		}
		after, _ := h.store.GetAutomation(h.ctx, h.f.ws, h.f.owner, a.ID)
		if after.Enabled || after.NextRunAt != nil {
			t.Fatalf("still on after three failures: %+v", after)
		}
		notices := h.notices()
		if len(notices) != 1 || notices[0].Notice != "turned_off" || notices[0].Detail == nil ||
			*notices[0].Detail != msgKeyRefused {
			t.Fatalf("notices = %+v", notices)
		}
		h.makeDue(a.ID)
		h.runDue()
		if convs := h.automationConversations(a.ID); len(convs) != automationFailureLimit {
			t.Fatalf("an automation that is off ran: %d conversations", len(convs))
		}
	})
}

// A member who paused an automation turned it off themselves: a run of it that fails (Run now, or one in flight)
// still counts, but no notice says it was turned off.
func TestFailureOfAPausedAutomationSendsNoTurnedOffNotice(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0, model.FakeStep{Err: model.ErrKeyRefused})
		a := h.dueAutomation("Summarize my week")
		off := false
		if _, err := h.store.UpdateAutomation(h.ctx, h.f.ws, h.f.owner, a.ID, AutomationInput{Enabled: &off}, time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := database.Pool().ExecContext(h.ctx, "UPDATE assistant_automations SET failures = $1 WHERE id = $2",
			automationFailureLimit-1, a.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := h.runner.RunAutomation(h.ctx, h.f.ws, h.f.owner, a.ID); err != nil {
			t.Fatal(err)
		}
		h.runner.Wait()
		after, _ := h.store.GetAutomation(h.ctx, h.f.ws, h.f.owner, a.ID)
		if after.Failures != automationFailureLimit || after.Enabled {
			t.Fatalf("after the failed run: %+v", after)
		}
		if notices := h.notices(); len(notices) != 0 {
			t.Fatalf("a paused automation sent %+v", notices)
		}
	})
}

func TestAutomationSkipsWhenAssistantOff(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0, model.FakeStep{Text: "Hi."})
		a := h.dueAutomation("Summarize my week")
		if _, err := h.runner.settings.SaveWorkspace(h.ctx, h.f.ws, WorkspaceInput{Enabled: false}); err != nil {
			t.Fatal(err)
		}
		h.runDue()
		if convs := h.automationConversations(a.ID); len(convs) != 0 {
			t.Fatalf("ran while the assistant is off: %+v", convs)
		}
		after, _ := h.store.GetAutomation(h.ctx, h.f.ws, h.f.owner, a.ID)
		if after.Failures != 0 || !after.Enabled || after.NextRunAt == nil || *after.NextRunAt <= time.Now().UnixMilli() {
			t.Fatalf("after a skip = %+v", after)
		}
	})
}

func TestRunNowStartsARun(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0, model.FakeStep{Text: "Done now."})
		router, owner := routes(database, h.runner), testdb.Session(t, database, h.f.owner)
		created := send(t, router, owner, "POST", automationBase(h),
			`{"name":"Standup","instruction":"List my tasks due today","schedule":"0 9 * * 1-5","timezone":"UTC"}`)
		a := decodeAutomation(t, created.Body.Bytes())
		response := send(t, router, owner, "POST", fmt.Sprintf("%s/%s/run", automationBase(h), a.ID), "")
		if response.Code != http.StatusCreated {
			t.Fatalf("run now: %d %s", response.Code, response.Body)
		}
		var started struct {
			ConversationID id.ID `json:"conversation_id"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &started); err != nil {
			t.Fatal(err)
		}
		h.runner.Wait()
		runs := send(t, router, owner, "GET", fmt.Sprintf("%s/%s/runs", automationBase(h), a.ID), "")
		if runs.Code != http.StatusOK || !strings.Contains(runs.Body.String(), started.ConversationID.String()) ||
			!strings.Contains(runs.Body.String(), `"status":"done"`) {
			t.Fatalf("runs: %d %s", runs.Code, runs.Body)
		}
		after, _ := h.store.GetAutomation(h.ctx, h.f.ws, h.f.owner, a.ID)
		if after.NextRunAt == nil || *after.NextRunAt != *a.NextRunAt {
			t.Fatalf("run now moved the schedule: %+v", after)
		}
		if _, err := h.runner.settings.SaveWorkspace(h.ctx, h.f.ws, WorkspaceInput{Enabled: false}); err != nil {
			t.Fatal(err)
		}
		response = send(t, router, owner, "POST", fmt.Sprintf("%s/%s/run", automationBase(h), a.ID), "")
		if response.Code != http.StatusConflict {
			t.Fatalf("run now while off: %d %s", response.Code, response.Body)
		}
	})
}

// Two servers that both read an automation as due: only the first claim starts it.
func TestAutomationClaimIsOnce(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		h.dueAutomation("Summarize my week")
		now := time.Now()
		due, err := h.store.dueAutomations(h.ctx, now.UnixMilli())
		if err != nil || len(due) != 1 {
			t.Fatalf("due = %+v, %v", due, err)
		}
		next := due[0].nextAfter(now)
		for i, want := range []bool{true, false} {
			_, claimed, err := h.store.claimAutomation(h.ctx, due[0], next, now.UnixMilli())
			if err != nil || claimed != want {
				t.Fatalf("claim %d = %v, %v", i, claimed, err)
			}
		}
	})
}

// An edit of the name or instruction between the sweep's read and its claim keeps the schedule, so the claim still
// wins: the run starts with the automation as it is now, not as the sweep read it.
func TestClaimRunsTheCurrentInstruction(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		a := h.dueAutomation("Summarize my week")
		now := time.Now()
		due, err := h.store.dueAutomations(h.ctx, now.UnixMilli())
		if err != nil || len(due) != 1 {
			t.Fatalf("due = %+v, %v", due, err)
		}
		edited := "List what is due today"
		if _, err := h.store.UpdateAutomation(h.ctx, h.f.ws, h.f.owner, a.ID, AutomationInput{Instruction: &edited}, now); err != nil {
			t.Fatal(err)
		}
		claimedRow, claimed, err := h.store.claimAutomation(h.ctx, due[0], due[0].nextAfter(now), now.UnixMilli())
		if err != nil || !claimed || claimedRow.Instruction != edited {
			t.Fatalf("claim = %v %+v, %v", claimed, claimedRow, err)
		}
	})
}
