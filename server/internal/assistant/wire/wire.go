// Package wire is the assistant's side of the AI SDK UI message stream protocol (SSE, header
// x-vercel-ai-ui-message-stream: v1) that @ai-sdk/react's useChat reads on web and mobile. The types alias
// github.com/grafana/ai-sdk, so only this package and assistant/model know that library.
package wire

import (
	"encoding/json"
	"net/http"

	aisdk "github.com/grafana/ai-sdk"
)

// Message is a UIMessage: {"id","role","parts"}.
type Message = aisdk.UIMessage

// Chunk is one UI message stream chunk.
type Chunk = aisdk.UIMessageChunk

// ChunkType is the type of a chunk, such as "text-delta" or "data-title".
type ChunkType = aisdk.ChunkType

// The chunk types the assistant writes itself.
const (
	ChunkStart                = aisdk.ChunkStart
	ChunkFinish               = aisdk.ChunkFinish
	ChunkStartStep            = aisdk.ChunkStartStep
	ChunkFinishStep           = aisdk.ChunkFinishStep
	ChunkTextStart            = aisdk.ChunkTextStart
	ChunkTextDelta            = aisdk.ChunkTextDelta
	ChunkReasoningDelta       = aisdk.ChunkReasoningDelta
	ChunkToolInputDelta       = aisdk.ChunkToolInputDelta
	ChunkTextEnd              = aisdk.ChunkTextEnd
	ChunkToolInputStart       = aisdk.ChunkToolInputStart
	ChunkToolInputAvailable   = aisdk.ChunkToolInputAvailable
	ChunkToolInputError       = aisdk.ChunkToolInputError
	ChunkToolApprovalRequest  = aisdk.ChunkToolApprovalRequest
	ChunkToolOutputAvailable  = aisdk.ChunkToolOutputAvailable
	ChunkToolOutputError      = aisdk.ChunkToolOutputError
	ChunkToolOutputDenied     = aisdk.ChunkToolOutputDenied
	ChunkToolApprovalResponse = aisdk.ChunkToolApprovalResponse
	ChunkError                = aisdk.ChunkError
	ChunkData                 = aisdk.ChunkData
)

// Start opens the assistant message messageID.
func Start(messageID string) Chunk { return aisdk.StartChunk(messageID) }

// Finish closes the message.
func Finish(reason string) Chunk { return aisdk.FinishChunk(reason) }

// Data is a data-<name> chunk carrying v as JSON; transient chunks are not kept in the message.
func Data(name string, v any, transient bool) Chunk {
	encoded, err := json.Marshal(v)
	if err != nil {
		encoded = []byte("null")
	}
	return aisdk.DataChunk(name, encoded, transient)
}

// WriteSSE writes chunks as the UI message stream (headers, one SSE frame per chunk flushed at once, then
// "data: [DONE]") until chunks closes.
func WriteSSE(w http.ResponseWriter, chunks <-chan Chunk) error {
	return aisdk.PipeUIMessageStreamToResponse(w, chunks)
}

// Assemble builds the message the chunks describe, as the client's readUIMessageStream does.
func Assemble(chunks []Chunk) (Message, error) {
	stream := make(chan Chunk, len(chunks))
	for _, c := range chunks {
		stream <- c
	}
	close(stream)
	return aisdk.AssembleUIMessage(stream)
}

// The message parts the assistant reads and writes.
type (
	Part          = aisdk.Part
	TextPart      = aisdk.TextPart
	ToolPart      = aisdk.DynamicToolUIPart
	DataPart      = aisdk.DataPart
	StepStartPart = aisdk.StepStartPart
	FilePart      = aisdk.FilePart
	ToolApproval  = aisdk.ToolApproval
	ToolState     = aisdk.ToolInvocationState
)

// The states of a tool part.
const (
	ToolInputAvailable    = aisdk.ToolStateInputAvailable
	ToolApprovalRequested = aisdk.ToolStateApprovalRequested
	ToolApprovalResponded = aisdk.ToolStateApprovalResponded
	ToolOutputAvailable   = aisdk.ToolStateOutputAvailable
	ToolOutputError       = aisdk.ToolStateOutputError
	ToolOutputDenied      = aisdk.ToolStateOutputDenied
)

// Roles of a message.
const (
	RoleUser      = aisdk.RoleUser
	RoleAssistant = aisdk.RoleAssistant
)

// Continue builds the message that chunks add to message, as a client that already shows message does.
func Continue(message Message, chunks []Chunk) (Message, error) {
	stream := make(chan Chunk, len(chunks))
	for _, c := range chunks {
		stream <- c
	}
	close(stream)
	return aisdk.AssembleUIMessage(stream, aisdk.WithUIMessageReaderInitialMessage(message))
}
