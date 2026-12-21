package wire

import (
	"encoding/json"
	"strconv"
)

// Replay is the chunks that rebuild message from nothing: a start chunk with the message's id, then each part.
// A resumed client (useChat with resume, which reads the stream as a replay) starts the message again from them,
// and the live chunks of the run follow. It holds no finish chunk.
func Replay(message Message) []Chunk {
	dynamic := true
	out := []Chunk{Start(message.ID)}
	for i, part := range message.Parts {
		switch p := part.(type) {
		case TextPart:
			textID := "replay-" + strconv.Itoa(i)
			out = append(out, Chunk{Type: ChunkTextStart, ID: textID}, Chunk{Type: ChunkTextDelta, ID: textID, Delta: p.Text},
				Chunk{Type: ChunkTextEnd, ID: textID})
		case StepStartPart:
			out = append(out, Chunk{Type: ChunkStartStep})
		case DataPart:
			out = append(out, Chunk{Type: ChunkData, DataName: p.DataName, ID: p.ID, Data: p.Data})
		case ToolPart:
			out = append(out, replayTool(p, &dynamic)...)
		}
	}
	return out
}

func replayTool(p ToolPart, dynamic *bool) []Chunk {
	errorText := func() string {
		if p.ErrorText == nil {
			return ""
		}
		return *p.ErrorText
	}
	var metadata json.RawMessage
	if p.ToolMetadata != nil {
		metadata, _ = json.Marshal(p.ToolMetadata)
	}
	if p.State == ToolOutputError && p.Input == nil {
		// The model's input did not parse: the call never had an input.
		return []Chunk{{Type: ChunkToolInputError, ToolCallID: p.ToolCallID, ToolName: p.ToolName, Dynamic: dynamic,
			ErrorText: errorText(), ToolMetadata: metadata}}
	}
	out := []Chunk{{Type: ChunkToolInputAvailable, ToolCallID: p.ToolCallID, ToolName: p.ToolName, Input: p.Input,
		Dynamic: dynamic, ToolMetadata: metadata}}
	if p.Approval != nil && p.Approval.ID != "" {
		out = append(out, Chunk{Type: ChunkToolApprovalRequest, ToolCallID: p.ToolCallID, ApprovalID: p.Approval.ID})
		if p.Approval.Approved != nil {
			out = append(out, Chunk{Type: ChunkToolApprovalResponse, ApprovalID: p.Approval.ID, Approved: *p.Approval.Approved})
		}
	}
	switch p.State {
	case ToolOutputAvailable:
		out = append(out, Chunk{Type: ChunkToolOutputAvailable, ToolCallID: p.ToolCallID, Output: p.Output, Dynamic: dynamic})
	case ToolOutputError:
		out = append(out, Chunk{Type: ChunkToolOutputError, ToolCallID: p.ToolCallID, ErrorText: errorText(), Dynamic: dynamic})
	case ToolOutputDenied:
		out = append(out, Chunk{Type: ChunkToolOutputDenied, ToolCallID: p.ToolCallID, Dynamic: dynamic})
	}
	return out
}
