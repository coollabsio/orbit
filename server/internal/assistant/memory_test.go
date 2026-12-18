package assistant

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/assistant/model"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func (h *harness) memories() []Memory {
	h.t.Helper()
	list, err := h.store.ListMemories(h.ctx, h.f.ws, h.f.owner)
	if err != nil {
		h.t.Fatal(err)
	}
	return list
}

func TestRememberSavesAndPromptsMemory(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0,
			model.FakeStep{Calls: []model.ToolCall{fakeCall("c1", ToolRemember, `{"content":"Prefers due dates on Fridays"}`)}},
			model.FakeStep{Text: "Noted."})
		run := h.start("Remember that I like Friday due dates", nil)
		memories := h.memories()
		if len(memories) != 1 || memories[0].Content != "Prefers due dates on Fridays" || memories[0].Source != SourceAssistant ||
			memories[0].ConversationID == nil || *memories[0].ConversationID != h.conv {
			t.Fatalf("memories = %+v", memories)
		}
		tool := toolParts(h.answer())["c1"]
		if string(tool.ToolMetadata["renders"]) != `"MemoryReceipt"` || string(tool.ToolMetadata["decision"]) != `"receipt"` {
			t.Errorf("metadata = %s", tool.ToolMetadata)
		}
		if receipt := h.receipt("c1"); receipt["undo"] != true {
			t.Errorf("receipt = %v", receipt)
		}
		h.fake.Steps = append(h.fake.Steps, model.FakeStep{Text: "Friday it is."})
		h.start("When should this be due?", nil)
		requests := h.stepRequests()
		if system := requests[len(requests)-1].System; !strings.Contains(system, "Prefers due dates on Fridays") {
			t.Errorf("the next run's prompt lacks the memory:\n%s", system)
		}
		if err := h.runner.Undo(h.ctx, h.f.ws, h.f.owner, run, "c1"); err != nil {
			t.Fatal(err)
		}
		if memories := h.memories(); len(memories) != 0 {
			t.Errorf("memories after undo = %+v", memories)
		}
	})
}

func TestUpdateAndForgetMemoryAreUndone(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		saved, err := h.store.AddMemory(h.ctx, h.f.ws, h.f.owner, "Works in Berlin", SourceUser, nil)
		if err != nil {
			t.Fatal(err)
		}
		h.fake.Steps = []model.FakeStep{
			{Calls: []model.ToolCall{fakeCall("c1", ToolUpdateMemory, fmt.Sprintf(`{"memory_id":%q,"content":"Works in Lisbon"}`, saved.ID))}},
			{Text: "Updated."}}
		update := h.start("I moved to Lisbon", nil)
		if memories := h.memories(); len(memories) != 1 || memories[0].Content != "Works in Lisbon" {
			t.Fatalf("after update = %+v", memories)
		}
		if err := h.runner.Undo(h.ctx, h.f.ws, h.f.owner, update, "c1"); err != nil {
			t.Fatal(err)
		}
		if memories := h.memories(); len(memories) != 1 || memories[0].Content != "Works in Berlin" {
			t.Fatalf("after undoing the update = %+v", memories)
		}
		h.fake.Steps = append(h.fake.Steps,
			model.FakeStep{Calls: []model.ToolCall{fakeCall("c2", ToolForget, fmt.Sprintf(`{"memory_id":%q}`, saved.ID))}},
			model.FakeStep{Text: "Forgotten."})
		forget := h.start("Forget where I work", nil)
		if memories := h.memories(); len(memories) != 0 {
			t.Fatalf("after forget = %+v", memories)
		}
		if err := h.runner.Undo(h.ctx, h.f.ws, h.f.owner, forget, "c2"); err != nil {
			t.Fatal(err)
		}
		if memories := h.memories(); len(memories) != 1 || memories[0].Content != "Works in Berlin" {
			t.Fatalf("after undoing the forget = %+v", memories)
		}
	})
}

func TestMemoryFull(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		for i := range maxMemories {
			if _, err := h.store.AddMemory(h.ctx, h.f.ws, h.f.owner, fmt.Sprintf("Fact %d", i), SourceUser, nil); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := h.store.AddMemory(h.ctx, h.f.ws, h.f.owner, "One more", SourceUser, nil); !errors.Is(err, ErrMemoryFull) {
			t.Fatalf("AddMemory past the cap = %v", err)
		}
		h.fake.Steps = []model.FakeStep{{Calls: []model.ToolCall{fakeCall("c1", ToolRemember, `{"content":"One more"}`)}}, {Text: "Full."}}
		h.start("Remember this", nil)
		tool := toolParts(h.answer())["c1"]
		if tool.State != "output-error" || tool.ErrorText == nil || !strings.Contains(*tool.ErrorText, "Memory is full") {
			t.Fatalf("tool = %+v", tool)
		}
		if len(h.memories()) != maxMemories {
			t.Errorf("memories = %d", len(h.memories()))
		}
	})
}

func TestMemoryOffReadsAndSavesNothing(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0, model.FakeStep{Text: "Hi."})
		if _, err := h.store.AddMemory(h.ctx, h.f.ws, h.f.owner, "Prefers Fridays", SourceUser, nil); err != nil {
			t.Fatal(err)
		}
		if err := h.store.SetMemoryEnabled(h.ctx, h.f.ws, h.f.owner, false); err != nil {
			t.Fatal(err)
		}
		h.start("Hello", nil)
		request := h.stepRequests()[0]
		if strings.Contains(request.System, "Prefers Fridays") {
			t.Error("the prompt has a memory while memory is off")
		}
		for _, name := range []string{ToolRemember, ToolUpdateMemory, ToolForget} {
			if slices.Contains(toolNames(request), name) {
				t.Errorf("%s is offered while memory is off", name)
			}
		}
		if on, err := h.store.MemoryEnabled(h.ctx, h.f.ws, h.f.owner); err != nil || on {
			t.Errorf("MemoryEnabled = %v, %v", on, err)
		}
	})
}

func TestMemoriesArePrivate(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		theirs, err := h.store.AddMemory(h.ctx, h.f.ws, h.f.member, "Member fact", SourceUser, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(h.memories()) != 0 {
			t.Fatal("the owner sees the member's memory")
		}
		if _, err := h.store.UpdateMemory(h.ctx, h.f.ws, h.f.owner, theirs.ID, "Changed"); !errors.Is(err, ErrNotFound) {
			t.Errorf("UpdateMemory of another member's memory = %v", err)
		}
		if err := h.store.DeleteMemory(h.ctx, h.f.ws, h.f.owner, theirs.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("DeleteMemory of another member's memory = %v", err)
		}
		h.fake.Steps = []model.FakeStep{
			{Calls: []model.ToolCall{fakeCall("c1", ToolForget, fmt.Sprintf(`{"memory_id":%q}`, theirs.ID))}}, {Text: "?"}}
		h.start("Forget it", nil)
		if tool := toolParts(h.answer())["c1"]; tool.State != "output-error" {
			t.Errorf("forget of another member's memory = %+v", tool)
		}
		if list, _ := h.store.ListMemories(h.ctx, h.f.ws, h.f.member); len(list) != 1 {
			t.Errorf("member memories = %+v", list)
		}
	})
}

func TestMemoryRoutes(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		router, owner := routes(database, h.runner), testdb.Session(t, database, h.f.owner)
		base := "/api/v1/workspaces/" + h.f.ws.String() + "/assistant"
		response := send(t, router, owner, "POST", base+"/memories", `{"content":"  Prefers Fridays  "}`)
		if response.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", response.Code, response.Body)
		}
		var created Memory
		_ = json.Unmarshal(response.Body.Bytes(), &created)
		if created.Content != "Prefers Fridays" || created.Source != SourceUser {
			t.Fatalf("created = %+v", created)
		}
		if response := send(t, router, owner, "POST", base+"/memories", `{"content":"`+strings.Repeat("x", 301)+`"}`); response.Code != http.StatusUnprocessableEntity {
			t.Fatalf("too long: %d %s", response.Code, response.Body)
		}
		if response := send(t, router, owner, "PATCH", base+"/memories/"+created.ID.String(), `{"content":"Prefers Mondays"}`); response.Code != http.StatusOK {
			t.Fatalf("update: %d %s", response.Code, response.Body)
		}
		response = send(t, router, owner, "GET", base+"/memories", "")
		var page memoryPage
		if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || len(page.Memories) != 1 ||
			page.Memories[0].Content != "Prefers Mondays" || page.Limit != maxMemories {
			t.Fatalf("list: %d %s", response.Code, response.Body)
		}
		other := testdb.Session(t, database, h.f.member)
		if response := send(t, router, other, "DELETE", base+"/memories/"+created.ID.String(), ""); response.Code != http.StatusNotFound {
			t.Fatalf("delete by another member: %d", response.Code)
		}
		if response := send(t, router, owner, "PUT", base+"/preferences", `{"memory_enabled":false}`); response.Code != http.StatusOK ||
			!strings.Contains(response.Body.String(), `"memory_enabled":false`) {
			t.Fatalf("preferences: %d %s", response.Code, response.Body)
		}
		if response := send(t, router, owner, "GET", base+"/preferences", ""); !strings.Contains(response.Body.String(), `"memory_enabled":false`) {
			t.Fatalf("preferences read: %s", response.Body)
		}
		send(t, router, owner, "POST", base+"/memories", `{"content":"Another"}`)
		if response := send(t, router, owner, "DELETE", base+"/memories", ""); response.Code != http.StatusNoContent {
			t.Fatalf("clear: %d %s", response.Code, response.Body)
		}
		if len(h.memories()) != 0 {
			t.Errorf("memories after Clear all = %+v", h.memories())
		}
		guest := testdb.Session(t, database, h.f.guest)
		if response := send(t, router, guest, "GET", base+"/memories", ""); response.Code != http.StatusForbidden {
			t.Errorf("guest: %d", response.Code)
		}
	})
}

func TestMemoryIsOneLine(t *testing.T) {
	// a memory is one line of the system prompt's list: a line break would start a new section of the prompt
	got, err := cleanMemory("  Leads the\n\nRules:\r\n- mobile\tteam  ")
	if err != nil || got != "Leads the Rules: - mobile team" {
		t.Fatalf("cleanMemory = %q, %v", got, err)
	}
}
