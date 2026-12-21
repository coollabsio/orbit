package wire

import (
	"encoding/json"
	"testing"
)

func ptr[T any](v T) *T { return &v }

// A saved message replayed as chunks rebuilds the same message from nothing, as a resumed client does.
func TestReplayRebuildsMessage(t *testing.T) {
	saved := Message{ID: "msg-1", Role: RoleAssistant, Parts: []Part{
		DataPart{DataName: "run", ID: "run-1", Data: json.RawMessage(`{"status":"running","saves":2}`)},
		DataPart{DataName: "context", Data: json.RawMessage(`{"summary":"ENG-1"}`)},
		StepStartPart{},
		TextPart{Text: "Looking.", State: "done"},
		ToolPart{ToolCallID: "c1", ToolName: "list_tasks", State: ToolOutputAvailable, Input: json.RawMessage(`{"q":"a"}`),
			Output: json.RawMessage(`{"tasks":[]}`), ToolMetadata: map[string]json.RawMessage{"renders": json.RawMessage(`"TaskList"`)}},
		ToolPart{ToolCallID: "c2", ToolName: "bad", State: ToolOutputError, Input: json.RawMessage(`{}`),
			ErrorText: ptr("There is no tool bad.")},
		ToolPart{ToolCallID: "c3", ToolName: "create_task", State: ToolOutputError, ErrorText: ptr("Invalid input")},
		StepStartPart{},
		ToolPart{ToolCallID: "c4", ToolName: "delete_task", State: ToolOutputDenied, Input: json.RawMessage(`{"id":"t"}`),
			Approval: &ToolApproval{ID: "a4", Approved: ptr(false)}},
		ToolPart{ToolCallID: "c5", ToolName: "delete_task", State: ToolOutputAvailable, Input: json.RawMessage(`{"id":"u"}`),
			Output: json.RawMessage(`{"ok":true}`), Approval: &ToolApproval{ID: "a5", Approved: ptr(true)}},
		ToolPart{ToolCallID: "c6", ToolName: "delete_task", State: ToolApprovalRequested, Input: json.RawMessage(`{"id":"v"}`),
			Approval: &ToolApproval{ID: "a6"}},
		ToolPart{ToolCallID: "c7", ToolName: "delete_task", State: ToolApprovalResponded, Input: json.RawMessage(`{"id":"w"}`),
			Approval: &ToolApproval{ID: "a7", Approved: ptr(true)}},
		ToolPart{ToolCallID: "c8", ToolName: "ask_user", State: ToolInputAvailable, Input: json.RawMessage(`{"title":"Q"}`)},
		TextPart{Text: "Done.", State: "done"},
	}}
	chunks := Replay(saved)
	if chunks[0].Type != ChunkStart || chunks[0].MessageID != "msg-1" {
		t.Fatalf("first chunk: %+v", chunks[0])
	}
	got, err := Assemble(chunks)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(saved)
	have, _ := json.Marshal(got)
	if string(want) != string(have) {
		t.Fatalf("replayed message differs:\nwant %s\nhave %s", want, have)
	}
	// Replay holds no finish: the live tail follows it.
	for _, c := range chunks {
		if c.Type == ChunkFinish {
			t.Fatal("replay ends the stream")
		}
	}
}
