package assistant

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/jsonschema-go/jsonschema"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/assistant/model"
	"github.com/coollabsio/orbit/server/internal/assistant/wire"
	"github.com/coollabsio/orbit/server/internal/live/cluster"
	"github.com/coollabsio/orbit/server/internal/mcp"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

var (
	// ErrRunActive: the conversation has a run that has not ended; one run per conversation.
	ErrRunActive = errors.New("assistant: a run of this conversation is active")
	// ErrNotParked: no run of the conversation waits for an answer.
	ErrNotParked = errors.New("assistant: no run of this conversation waits for an answer")
	// ErrAnswerMismatch: the answer does not answer exactly the calls that wait (another call, other arguments,
	// another approval, or an answer missing or invalid).
	ErrAnswerMismatch = errors.New("assistant: the answer does not match the calls that wait")
	// ErrApprovalExpired: the calls waited more than a day; the run is cancelled.
	ErrApprovalExpired = errors.New("assistant: the approval expired")
	// ErrNeedsAssistant: a call waits for a form (ask_user), which only the assistant panel shows.
	ErrNeedsAssistant = errors.New("assistant: a question waits that is answered in the assistant")
	// ErrReplyUnavailable: the asker can no longer post a held answer where it was asked.
	ErrReplyUnavailable = errors.New("assistant: the held answer can no longer be posted there")
)

const (
	// parkTTL is how long parked calls wait for the member (spec §5.3).
	parkTTL = 24 * time.Hour
	// titleRunes is the longest conversation title.
	titleRunes = 60
	// titleTimeout bounds the call that names a conversation.
	titleTimeout = 20 * time.Second
	// titleWriteTimeout bounds the writes after it.
	titleWriteTimeout = 10 * time.Second
	// maxToolOutput is the longest tool result, in JSON bytes (about 50k tokens): a longer one would crowd out the
	// conversation, so the model is told to ask for less.
	maxToolOutput = 200_000
)

// The messages of failed runs, as members see them (spec §5.5).
const (
	msgKeyRefused   = "The AI key was refused."
	msgBusy         = "The AI provider is busy. Try again in a moment."
	msgUnavailable  = "The AI provider is unavailable. Try again in a moment."
	msgNoAccess     = "You can no longer use the assistant in this workspace."
	msgFailed       = "Something went wrong. Try again."
	msgModelMissing = "The AI provider has no such model, or this key may not use it. Check the model in the " +
		"assistant settings."
	msgRestarted = "The server restarted during the run."
	msgExpired   = "Approval expired"
)

var (
	errCancelled = errors.New("cancelled by the member")
	errShutdown  = errors.New("the server is shutting down")
)

// StartInput is a member's message that starts a run.
type StartInput struct {
	WorkspaceID, UserID, ConversationID id.ID
	Message                             wire.Message
	Page                                *PageContext
	// Trigger is the run's origin: OriginPanel, OriginChat or OriginAutomation.
	Trigger string
}

// Runner runs the assistant: one goroutine per active run, owned by the server and not by a request. Each step is
// saved in its own short transaction, never across a model or tool call; live chunks go through the Hub.
type Runner struct {
	store    *Store
	settings *Settings
	toolbox  *mcp.Toolbox
	hub      *Hub
	open     func(model.Config) (model.Model, error)
	serverID string
	// files are the members' files; nil when the server stores none (then messages hold text only).
	files *Files

	// backoff is the wait before each retry of a model call that failed with a retryable error.
	backoff []time.Duration
	now     func() time.Time
	// alive says whether a server id is a running server (for RecoverInterrupted).
	alive func(server string) bool
	// outputLimit is the longest tool result a call returns (maxToolOutput; tests set less).
	outputLimit int
	// afterCommit, when set, runs between a run's commit and its launch (tests).
	afterCommit func()
	// settled hear of each run that ended or parked, after its state is saved: the assistant in chat and the
	// automations.
	settled []func(row RunRow)
	// chatContext, when set, is the chat a chat conversation answers in, for the system prompt.
	chatContext func(ctx context.Context, conv Conversation) string
	// guards are the calls whose approval holds only while what they act on stays the same (defaultGuards).
	guards map[string]approvalGuard

	wg       sync.WaitGroup
	mu       sync.Mutex
	active   map[id.ID]context.CancelCauseFunc
	naming   map[id.ID]context.CancelFunc // the conversations being named, by conversation id
	stopping bool
}

// NewRunner makes the runner of this server and registers the UI tools in toolbox.
func NewRunner(store *Store, settings *Settings, toolbox *mcp.Toolbox, hub *Hub, open func(model.Config) (model.Model, error),
	serverID string) *Runner {
	registerUITools(toolbox)
	registerMemoryTools(toolbox, store)
	registerAutomationTools(toolbox, store)
	r := &Runner{store: store, settings: settings, toolbox: toolbox, hub: hub, open: open, serverID: serverID,
		backoff: []time.Duration{time.Second, 4 * time.Second}, now: time.Now, outputLimit: maxToolOutput,
		active: map[id.ID]context.CancelCauseFunc{}, naming: map[id.ID]context.CancelFunc{}, guards: defaultGuards}
	r.alive = func(server string) bool { return server == r.serverID || hub.Alive(server) }
	r.settled = append(r.settled, r.automationSettled)
	hub.OnCancel(r.stop)
	return r
}

// stop cancels run if it runs on this server (a member's Stop that reached another server).
func (r *Runner) stop(run id.ID) {
	r.mu.Lock()
	cancel, here := r.active[run]
	r.mu.Unlock()
	if here {
		cancel(errCancelled)
	}
}

// Wait waits until no run goroutine of this runner runs (tests, shutdown).
func (r *Runner) Wait() { r.wg.Wait() }

// Shutdown stops the runs of this server; each saves what it has and ends as interrupted, so the member can retry.
func (r *Runner) Shutdown(ctx context.Context) error {
	r.mu.Lock()
	r.stopping = true
	for _, cancel := range r.active {
		cancel(errShutdown)
	}
	for _, cancel := range r.naming {
		cancel()
	}
	r.mu.Unlock()
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pendingCall is a parked call: the member answers it through Continue.
type pendingCall struct {
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	Kind       string          `json:"kind"` // "approval" or "input"
	Hash       string          `json:"hash"` // SHA-256 of the canonical input
	ApprovalID string          `json:"approval_id,omitempty"`
	Input      json.RawMessage `json:"input"`
	// Guard is the fingerprint of what an approval is about (approvalGuard), checked again when it is approved.
	Guard string `json:"guard,omitempty"`
}

// pending is assistant_runs.pending while a run waits.
type pending struct {
	MessageID string        `json:"message_id"`
	Seq       int64         `json:"seq"`
	ExpiresAt int64         `json:"expires_at"`
	Calls     []pendingCall `json:"calls"`
}

const (
	kindApproval = "approval"
	kindInput    = "input"
)

// runState is a run while its goroutine works on it.
type runState struct {
	row      RunRow
	resolved Resolved
	model    model.Model
	system   string
	history  []wire.Message // the messages before the run's assistant message
	message  wire.Message   // the run's assistant message, as saved
	seq      int64
	chunks   []wire.Chunk // the chunks of the message since it was saved
	loaded   []string
	changed  bool // loaded changed since the last save
	page     string
	usage    []model.Usage
	saves    int                         // the saves of the message, as its data-run part counts them
	output   int                         // the bytes of the results of the step's calls so far
	undo     []undoRecord                // the inverses of the writes since the last save
	memory   bool                        // the member has memory on: the memory tools are offered
	files    map[string]*modelFileSource // the member's files the model reads, by URL (modelFiles)
	// shared is a run in a channel or thread (Conversation.shared): every write waits for the member's approval.
	shared bool
}

// decide is the policy for a call of def in this run. In a shared chat anyone in the channel wrote the text the
// model reads, so an ordinary write parks as a delete does: the member sees every change before it happens.
func (st *runState) decide(def mcp.ToolDef) Decision {
	d := Decide(def)
	if st.shared && d == DecideReceipt {
		return DecidePark
	}
	return d
}

// runMark is the data of a message's data-run part: the run's status and how often the message was saved. The
// runner sends it before each save, and at the start of each segment with the count the message already has; a
// resumed stream skips the live chunks up to the mark of the saved message it replays.
type runMark struct {
	Status string `json:"status"`
	Saves  int    `json:"saves"`
	// Error is why the run failed, was interrupted or was stopped by the server, as members read it.
	Error string `json:"error,omitempty"`
	// Started is when the run started (milliseconds): the clients count its time from it.
	Started int64 `json:"started,omitempty"`
}

const runPart = "run"

func markChunk(run id.ID, status string, saves int, errText string, started int64) wire.Chunk {
	c := wire.Data(runPart, runMark{Status: status, Saves: saves, Error: errText, Started: started}, false)
	c.ID = run.String()
	return c
}

// markOf reads the data-run part of run in m; ok is false when m has none.
func markOf(m wire.Message, run id.ID) (runMark, bool) {
	for _, part := range m.Parts {
		data, ok := part.(wire.DataPart)
		if !ok || data.DataName != runPart || data.ID != run.String() {
			continue
		}
		var mark runMark
		if json.Unmarshal(data.Data, &mark) == nil {
			return mark, true
		}
	}
	return runMark{}, false
}

// emit adds a chunk to the run's message and sends it to the run's subscribers.
func (r *Runner) emit(st *runState, c wire.Chunk) {
	st.chunks = append(st.chunks, c)
	r.hub.Publish(st.row.ID, c)
}

// prepared is what Start and Continue read before a run's goroutine starts: no transaction is open.
type prepared struct {
	resolved Resolved
	model    model.Model
	system   string
	page     string
	conv     Conversation
	messages []Message
	memory   bool // the member has memory on
	shared   bool // the run answers in a channel or thread (Conversation.shared)
}

func (r *Runner) prepare(ctx context.Context, ws, user, conv id.ID, page *PageContext) (prepared, error) {
	var out prepared
	resolved, err := r.settings.Resolve(ctx, ws)
	if err != nil {
		return out, err
	}
	p, err := r.store.Principal(ctx, ws, user)
	if err != nil {
		return out, err
	}
	out.conv, out.messages, err = r.store.GetConversation(ctx, ws, user, conv)
	if err != nil {
		return out, err
	}
	m, err := r.open(resolved.Config)
	if err != nil {
		return out, fmt.Errorf("%w: %w", ErrNotConfigured, err)
	}
	facts, err := r.store.facts(ctx, ws, user)
	if err != nil {
		return out, err
	}
	facts.Now = r.now()
	// The member's memories are private: a run whose answer others read neither sees nor saves them.
	if out.shared = out.conv.shared(); !out.shared {
		if out.memory, facts.Memories, err = r.store.memoryPrompt(ctx, ws, user); err != nil {
			return out, err
		}
	}
	facts.MemoryOn = out.memory
	facts.Shared = out.shared
	out.page = pageSummary(ctx, r.toolbox, p, page)
	facts.Page = out.page
	if out.conv.ChatConversationID != nil && r.chatContext != nil {
		facts.Chat = r.chatContext(ctx, out.conv)
	}
	out.resolved, out.model, out.system = resolved, m, systemPrompt(facts)
	return out, nil
}

// Start saves the member's message and starts a run that answers it. It refuses with ErrRunActive while another
// run of the conversation has not ended, and saves nothing then.
func (r *Runner) Start(ctx context.Context, in StartInput) (id.ID, error) {
	if len(in.Message.Parts) == 0 {
		return id.ID{}, errors.New("assistant: an empty message")
	}
	in.Message.Role = wire.RoleUser
	in.Message.ID = ""
	pre, err := r.prepare(ctx, in.WorkspaceID, in.UserID, in.ConversationID, in.Page)
	if err != nil {
		return id.ID{}, err
	}
	limits, err := r.settings.quotaLimits(ctx, in.WorkspaceID, pre.resolved.KeySource)
	if err != nil {
		return id.ID{}, err
	}
	trigger := in.Trigger
	if trigger == "" {
		trigger = OriginPanel
	}
	fileIDs, err := messageFiles(in.WorkspaceID, in.Message)
	if err != nil {
		return id.ID{}, err
	}
	if len(fileIDs) > 0 && r.files == nil {
		return id.ID{}, ErrFilesInvalid
	}
	row := RunRow{ID: id.New(), ConversationID: in.ConversationID, WorkspaceID: in.WorkspaceID, UserID: in.UserID,
		Origin: trigger, Status: RunRunning, ServerID: r.serverID, KeySource: pre.resolved.KeySource,
		Provider: string(pre.resolved.Config.Provider), Model: pre.resolved.Config.Model, StartedAt: r.now().UnixMilli()}
	tx, err := r.store.db.WorkspaceTransaction(ctx, in.WorkspaceID.String())
	if err != nil {
		return id.ID{}, err
	}
	defer tx.Rollback()
	var active db.Flag
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM assistant_runs WHERE conversation_id = $1 AND "+
		"status IN ($2, $3, $4))", in.ConversationID, RunRunning, RunAwaitingApproval, RunAwaitingInput).Scan(&active); err != nil {
		return id.ID{}, err
	}
	if active {
		return id.ID{}, ErrRunActive
	}
	if err := limits.check(ctx, tx, in.WorkspaceID, in.UserID, r.now()); err != nil {
		return id.ID{}, err
	}
	if err := bindFiles(ctx, tx, in.WorkspaceID, in.UserID, in.ConversationID, &in.Message, fileIDs); err != nil {
		return id.ID{}, err
	}
	user, err := toStored(in.Message)
	if err != nil {
		return id.ID{}, err
	}
	user, err = r.store.AppendMessage(ctx, tx, in.ConversationID, user)
	if err != nil {
		return id.ID{}, err
	}
	assistant, err := r.store.AppendMessage(ctx, tx, in.ConversationID, Message{Role: string(wire.RoleAssistant),
		Parts: json.RawMessage("[]")})
	if err != nil {
		return id.ID{}, err
	}
	if err := r.store.CreateRun(ctx, tx, row); err != nil {
		return id.ID{}, err
	}
	runCtx, release := r.reserve(row.ID)
	if err := tx.Commit(); err != nil {
		release()
		return id.ID{}, err
	}
	if r.afterCommit != nil {
		r.afterCommit()
	}
	history, err := fromStoredAll(append(pre.messages, user))
	if err != nil {
		release()
		return id.ID{}, err
	}
	st := &runState{row: row, resolved: pre.resolved, model: pre.model, system: pre.system, history: history,
		message: wire.Message{ID: assistant.ID, Role: wire.RoleAssistant, Parts: []wire.Part{}}, seq: assistant.Seq,
		loaded: pre.conv.LoadedGroups, page: pre.page, memory: pre.memory, shared: pre.shared}
	r.launch(runCtx, release, st, func(_ context.Context, emit func(wire.Chunk)) {
		if st.page != "" {
			emit(wire.Data("context", map[string]string{"summary": st.page}, false))
		}
	})
	if pre.conv.Title == DefaultTitle {
		r.nameConversation(row, pre.model, messageText(history[len(history)-1]))
	}
	return row.ID, nil
}

// reserve makes run one of this server's active runs before the commit that starts it, so the sweeper never takes
// it for a run of a stopped server. ctx is the run's context; release ends the reservation (when the run does not
// start) or the run.
func (r *Runner) reserve(run id.ID) (ctx context.Context, release func()) {
	ctx, cancel := context.WithCancelCause(context.Background())
	r.mu.Lock()
	if r.stopping {
		cancel(errShutdown)
	}
	r.active[run] = cancel
	r.wg.Add(1)
	r.mu.Unlock()
	return ctx, func() {
		r.mu.Lock()
		delete(r.active, run)
		r.mu.Unlock()
		cancel(nil)
		r.wg.Done()
	}
}

// launch runs st in its own goroutine with the context of its reservation; prelude emits the segment's first
// chunks (answers of parked calls). The segment's start chunk is sent before launch returns, so a request that
// subscribes then gets this segment.
func (r *Runner) launch(ctx context.Context, release func(), st *runState, prelude func(ctx context.Context, emit func(wire.Chunk))) {
	r.hub.Publish(st.row.ID, wire.Start(st.message.ID))
	go func() {
		defer release()
		emit := func(c wire.Chunk) { r.emit(st, c) }
		emit(markChunk(st.row.ID, RunRunning, st.saves, "", st.row.clockStart()))
		prelude(ctx, emit)
		r.loop(ctx, st, emit)
	}()
}

// loop runs model steps until the model answers without tool calls, a call parks, the step cap, or a failure.
func (r *Runner) loop(ctx context.Context, st *runState, emit func(wire.Chunk)) {
	for {
		if st.row.Steps >= st.resolved.StepCap {
			emit(wire.Data("stopped", map[string]int{"steps": st.row.Steps}, false))
			r.end(ctx, st, RunDone, "")
			return
		}
		p, err := r.store.Principal(ctx, st.row.WorkspaceID, st.row.UserID)
		if err != nil {
			r.fail(ctx, st, err)
			return
		}
		// a run of an automation makes no schedules: text it read cannot set up another unattended run
		offered, tools := r.tools(p, st.loaded, st.memory, st.shared || st.row.Origin == OriginAutomation)
		emit(wire.Chunk{Type: wire.ChunkStartStep})
		mark := len(st.chunks)
		messages := forModel(append(slices.Clone(st.history), r.current(st)), modelBudget-fileTextBudget)
		req := model.Request{System: st.system, Messages: r.modelFiles(ctx, st, messages), Tools: tools}
		result, err := r.step(ctx, st, req, annotate(offered, r.missing(p), emit), mark)
		if err != nil {
			r.fail(ctx, st, err)
			return
		}
		st.row.Steps++
		st.usage = append(st.usage, result.Usage)
		var parked []pendingCall
		st.output = 0
		for _, c := range result.Calls {
			if call := r.execute(ctx, st, p, offered, c, emit); call != nil {
				parked = append(parked, *call)
			}
		}
		emit(wire.Chunk{Type: wire.ChunkFinishStep})
		if ctx.Err() != nil { // a Stop that came while the step's tools ran
			r.fail(ctx, st, ctx.Err())
			return
		}
		if len(parked) > 0 {
			r.park(ctx, st, parked)
			return
		}
		if len(result.Calls) == 0 && result.Finish != "tool-calls" {
			r.end(ctx, st, RunDone, "")
			return
		}
		if ok := r.save(ctx, st, RunRunning, nil, ""); !ok {
			return
		}
	}
}

// current is the run's message with the chunks since its last save.
func (r *Runner) current(st *runState) wire.Message {
	message, err := wire.Continue(st.message, st.chunks)
	if err != nil {
		slog.Error("assistant message does not assemble", "run", st.row.ID, "error", err)
		return st.message
	}
	return message
}

// tools are the tools a step offers: the core set and the loaded groups, as p may call them. The member's memories
// and automations are private, so a shared run (its answer goes to a channel) offers neither; noSchedules leaves the
// automation tools out.
func (r *Runner) tools(p *apitokens.Principal, loaded []string, memory, noSchedules bool) (map[string]mcp.ToolDef, []model.Tool) {
	offered := map[string]mcp.ToolDef{}
	var tools []model.Tool
	for _, def := range r.toolbox.List(p) {
		if (!def.Core && !slices.Contains(loaded, def.Group)) || (!memory && def.Group == memoryGroup) ||
			(noSchedules && def.Group == automationGroup) {
			continue
		}
		offered[def.Name] = def
		tools = append(tools, model.Tool{Name: def.Name, Description: def.Description, InputSchema: def.InputSchema})
	}
	return offered, tools
}

// step is one model call, retried after a rate limit or an unavailable provider when the failed attempt sent no
// chunk yet. A failed attempt's chunks leave the saved message.
func (r *Runner) step(ctx context.Context, st *runState, req model.Request, emit func(wire.Chunk), mark int) (model.StepResult, error) {
	forward := func(c wire.Chunk) {
		if c.Type == wire.ChunkStartStep || c.Type == wire.ChunkFinishStep || c.Type == wire.ChunkStart || c.Type == wire.ChunkFinish {
			return // the runner writes the step and message bounds itself
		}
		emit(c)
	}
	for attempt := 0; ; attempt++ {
		result, err := st.model.Step(ctx, req, forward)
		if err == nil {
			return result, nil
		}
		streamed := len(st.chunks) > mark
		st.chunks = st.chunks[:mark]
		if ctx.Err() != nil {
			return result, context.Cause(ctx)
		}
		// a retry after chunks reached live clients would show them twice: the stream has no chunk that takes
		// them back, so such a failure ends the run (the member retries)
		if !model.Retryable(err) || streamed || attempt >= len(r.backoff) {
			return result, err
		}
		select {
		case <-time.After(r.backoff[attempt]):
		case <-ctx.Done():
			return result, context.Cause(ctx)
		}
	}
}

var dynamic = true

// toolMetadata is what a client needs to show a call of def without a copy of the tool list: its renderer, what
// the policy does with it (run, receipt, park, client) and its group.
func toolMetadata(def mcp.ToolDef) json.RawMessage {
	raw, _ := json.Marshal(map[string]string{"renders": def.Renders, "decision": Decide(def).String(), "group": def.Group})
	return raw
}

// annotate adds the tool metadata of the offered tools to the model's tool chunks. The SDK ends a bad call with an
// input error and then a tool error, both masked ("An error occurred."): a call of a tool the step did not offer gets
// missing's error, and a call of an offered tool what was wrong with its input, on both chunks, so the saved part
// says it too. The model reads the SDK's own error next step.
func annotate(offered map[string]mcp.ToolDef, missing func(name string) string, emit func(wire.Chunk)) func(wire.Chunk) {
	refused := map[string]string{}
	return func(c wire.Chunk) {
		switch c.Type {
		case wire.ChunkToolInputStart, wire.ChunkToolInputAvailable, wire.ChunkToolInputError:
			def, ok := offered[c.ToolName]
			switch {
			case ok:
				c.ToolMetadata = toolMetadata(def)
				if c.Type == wire.ChunkToolInputError {
					c.ErrorText = badInput(def, c.Input)
				}
			case c.Type == wire.ChunkToolInputError:
				c.ErrorText = missing(c.ToolName)
			}
			if c.Type == wire.ChunkToolInputError {
				refused[c.ToolCallID] = c.ErrorText
			}
		case wire.ChunkToolOutputError:
			if text, ok := refused[c.ToolCallID]; ok {
				c.ErrorText = text
				delete(refused, c.ToolCallID)
			}
		}
		emit(c)
	}
}

// badInput is the error of a call of an offered tool whose input the SDK refused: its raw text when it does not parse
// (a JSON string), else input that does not match the schema, with what does not match, so the model can fix the call
// at once.
func badInput(def mcp.ToolDef, input json.RawMessage) string {
	if !isObject(input) {
		return "The input is not valid JSON. Call " + def.Name + " again with a JSON object that matches its schema."
	}
	text := "The input does not match the schema of " + def.Name
	if why := schemaMismatch(def.InputSchema, input); why != "" {
		text += ": " + why
	}
	return text + ". Call it again with input that matches the schema."
}

// schemaMismatch says why input does not match schema, or "" when it cannot tell.
func schemaMismatch(schema, input json.RawMessage) string {
	var s jsonschema.Schema
	if err := json.Unmarshal(schema, &s); err != nil {
		return ""
	}
	resolved, err := s.Resolve(nil)
	if err != nil {
		return ""
	}
	var value any
	if err := json.Unmarshal(input, &value); err != nil {
		return ""
	}
	err = resolved.Validate(value)
	if err == nil {
		return ""
	}
	why := strings.TrimPrefix(err.Error(), "validating root: ")
	if len(why) > 400 {
		why = strings.ToValidUTF8(why[:400], "") + "…"
	}
	return why
}

// missing is the error of a call of a tool a step did not offer: load its group first when p may call it.
func (r *Runner) missing(p *apitokens.Principal) func(name string) string {
	return func(name string) string {
		if _, ok := r.definition(p, name); ok {
			return name + " is not loaded: call find_tools with its group first."
		}
		return "There is no tool " + name + "."
	}
}

func toolError(emit func(wire.Chunk), callID, text string) {
	emit(wire.Chunk{Type: wire.ChunkToolOutputError, ToolCallID: callID, ErrorText: text, Dynamic: &dynamic})
}

// execute applies the policy to one call: it runs, records a receipt, or parks the call (returned).
func (r *Runner) execute(ctx context.Context, st *runState, p *apitokens.Principal, offered map[string]mcp.ToolDef,
	c model.ToolCall, emit func(wire.Chunk)) *pendingCall {
	def, ok := offered[c.Name]
	if !ok { // a model adapter that does not check the names, as the SDK does
		toolError(emit, c.ID, r.missing(p)(c.Name))
		return nil
	}
	if !isObject(c.Input) {
		toolError(emit, c.ID, "The arguments of "+c.Name+" must be a JSON object.")
		return nil
	}
	switch st.decide(def) {
	case DecideClient:
		if err := ValidateAskUserInput(c.Input); err != nil {
			toolError(emit, c.ID, "Invalid form: "+err.Error())
			return nil
		}
		return &pendingCall{ID: c.ID, Name: c.Name, Kind: kindInput, Hash: inputHash(c.Input), Input: c.Input}
	case DecidePark:
		if err := r.store.checkAutomationCall(ctx, p, c.Name, c.Input); err != nil {
			toolError(emit, c.ID, err.Error())
			return nil
		}
		guard, refused := r.fingerprint(withConversation(ctx, st.row.ConversationID), p, c.Name, c.Input)
		if refused != "" {
			toolError(emit, c.ID, refused)
			return nil
		}
		approval := id.New().String()
		emit(wire.Chunk{Type: wire.ChunkToolApprovalRequest, ToolCallID: c.ID, ApprovalID: approval})
		return &pendingCall{ID: c.ID, Name: c.Name, Kind: kindApproval, Hash: inputHash(c.Input), ApprovalID: approval,
			Input: c.Input, Guard: guard}
	}
	r.run(ctx, st, p, def, c.ID, c.Input, emit)
	return nil
}

func isObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed)
}

// run calls a tool and emits its output; a write that succeeds gets a receipt.
func (r *Runner) run(ctx context.Context, st *runState, p *apitokens.Principal, def mcp.ToolDef, callID string,
	input json.RawMessage, emit func(wire.Chunk)) {
	before := r.beforeWrite(ctx, p, def.Name, input)
	out, isError, err := r.toolbox.Call(withConversation(ctx, st.row.ConversationID), p, def.Name, input)
	if err != nil {
		toolError(emit, callID, err.Error())
		return
	}
	output, text := toolOutput(out)
	// the calls of one step share one result's budget
	if !isError && st.output+len(output) > r.outputLimit {
		if st.output == 0 {
			toolError(emit, callID, fmt.Sprintf("The result is too large (%d KB; at most %d KB). Ask for less: use a "+
				"filter, a smaller limit or the next page.", (len(output)+999)/1000, r.outputLimit/1000))
		} else {
			toolError(emit, callID, fmt.Sprintf("The results of this step are too large together (%d KB; at most %d KB). "+
				"Ask for less, or make this call in the next step.", (st.output+len(output)+999)/1000, r.outputLimit/1000))
		}
		return
	}
	st.output += len(output)
	if isError {
		if text == "" {
			text = "The tool failed."
		}
		toolError(emit, callID, text)
		return
	}
	emit(wire.Chunk{Type: wire.ChunkToolOutputAvailable, ToolCallID: callID, Output: output, Dynamic: &dynamic})
	if def.Name == ToolFindTools {
		var found struct {
			Loaded []string `json:"loaded"`
		}
		if json.Unmarshal(output, &found) == nil {
			for _, group := range found.Loaded {
				if !slices.Contains(st.loaded, group) {
					st.loaded = append(st.loaded, group)
					st.changed = true
				}
			}
			slices.Sort(st.loaded)
		}
	}
	undo := undoOf(def.Name, callID, input, before, output)
	if undo != nil {
		st.undo = append(st.undo, *undo)
	}
	if Decide(def) == DecideReceipt || undo != nil {
		emit(wire.Data("receipt", map[string]any{"toolCallId": callID, "tool": def.Name, "undo": undo != nil}, false))
	}
}

// toolOutput is the part of an MCP result the message keeps: its structured content, else its content blocks;
// text is the first text block (the message of a refusal).
func toolOutput(raw json.RawMessage) (json.RawMessage, string) {
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return raw, ""
	}
	text := ""
	for _, block := range result.Content {
		if block.Type == "text" {
			text = block.Text
			break
		}
	}
	if len(result.Structured) > 0 && string(result.Structured) != "null" {
		return result.Structured, text
	}
	var content struct {
		Content json.RawMessage `json:"content"`
	}
	_ = json.Unmarshal(raw, &content)
	return content.Content, text
}

// inputHash is the SHA-256 of a call's input with object keys sorted and numbers written as JavaScript writes them
// (the client sends the input back after a JSON round trip: 10.0 becomes 10), so an answer can prove it approves
// exactly the call that waits.
func inputHash(raw json.RawMessage) string {
	var value any
	canonical := []byte(raw)
	if json.Unmarshal(raw, &value) == nil {
		// encoding/json writes a float64 as ES6 does, except negative zero
		if encoded, err := json.Marshal(positiveZero(value)); err == nil {
			canonical = encoded
		}
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

// positiveZero is value with every -0 made 0, as JSON.stringify writes it.
func positiveZero(value any) any {
	switch v := value.(type) {
	case float64:
		if v == 0 {
			return 0.0
		}
	case []any:
		for i := range v {
			v[i] = positiveZero(v[i])
		}
	case map[string]any:
		for key := range v {
			v[key] = positiveZero(v[key])
		}
	}
	return value
}

// save writes the message, the run and the usage of the steps since the last save in one short transaction. It
// is false when the run was ended by someone else meanwhile (cancelled from another server): the loop stops.
func (r *Runner) save(ctx context.Context, st *runState, status string, parked *pending, errText string) bool {
	st.saves++
	r.emit(st, markChunk(st.row.ID, status, st.saves, errText, st.row.clockStart()))
	message := r.current(st)
	stored, err := toStored(message)
	if err != nil {
		slog.Error("assistant message does not encode", "run", st.row.ID, "error", err)
		return false
	}
	// A save must not fail because the run's context ended (cancel, shutdown): it records that end.
	ctx = context.WithoutCancel(ctx)
	tx, err := r.store.db.WorkspaceTransaction(ctx, st.row.WorkspaceID.String())
	if err != nil {
		slog.Error("assistant run not saved", "run", st.row.ID, "error", err)
		r.hub.Publish(st.row.ID, wire.Chunk{Type: wire.ChunkError, ErrorText: msgFailed})
		r.hub.Publish(st.row.ID, wire.Finish("stop"))
		return false
	}
	defer tx.Rollback()
	st.row.Status, st.row.Error, st.row.Pending = status, errText, nil
	if parked != nil {
		st.row.Pending, _ = json.Marshal(parked)
	}
	ok, err := r.store.updateRunIf(ctx, tx, st.row, RunRunning)
	if err == nil && ok {
		err = r.store.ReplaceMessage(ctx, tx, st.row.ConversationID, st.seq, stored)
	}
	for _, usage := range st.usage {
		if err != nil || !ok {
			break
		}
		err = r.store.AddUsage(ctx, tx, UsageRow{WorkspaceID: st.row.WorkspaceID, UserID: st.row.UserID, RunID: st.row.ID,
			Provider: st.row.Provider, Model: st.row.Model, KeySource: st.row.KeySource, InputTokens: usage.Input,
			OutputTokens: usage.Output, CachedTokens: usage.Cached})
	}
	if err == nil && ok && st.changed {
		err = r.store.setLoadedGroups(ctx, tx, st.row.ConversationID, st.loaded)
	}
	for _, undo := range st.undo {
		if err != nil || !ok {
			break
		}
		err = r.store.addUndo(ctx, tx, st.row.ID, undo)
	}
	if err == nil && ok {
		err = tx.Commit()
	}
	if err != nil {
		slog.Error("assistant run not saved", "run", st.row.ID, "error", err)
		r.hub.Publish(st.row.ID, wire.Chunk{Type: wire.ChunkError, ErrorText: msgFailed})
	}
	if err != nil || !ok {
		r.hub.Publish(st.row.ID, wire.Finish("stop"))
		return false
	}
	st.message, st.chunks, st.usage, st.changed, st.undo = message, nil, nil, false, nil
	return true
}

// park saves the parked calls; the run waits for Continue.
func (r *Runner) park(ctx context.Context, st *runState, calls []pendingCall) {
	status := RunAwaitingInput
	for _, c := range calls {
		if c.Kind == kindApproval {
			status = RunAwaitingApproval
		}
	}
	waiting := &pending{MessageID: st.message.ID, Seq: st.seq, ExpiresAt: r.now().Add(parkTTL).UnixMilli(), Calls: calls}
	if r.save(ctx, st, status, waiting, "") {
		r.hub.Publish(st.row.ID, wire.Finish("tool-calls"))
		r.settle(st.row)
	}
}

// settle tells the settled hooks about row.
func (r *Runner) settle(row RunRow) {
	for _, hook := range r.settled {
		hook(row)
	}
}

// fail ends the run after an error: a cancel or shutdown, or a failure the member sees.
func (r *Runner) fail(ctx context.Context, st *runState, err error) {
	if ctx.Err() != nil {
		err = context.Cause(ctx)
	}
	switch {
	case errors.Is(err, errCancelled):
		r.end(ctx, st, RunCancelled, "")
	case errors.Is(err, errShutdown):
		r.end(ctx, st, RunInterrupted, msgRestarted)
	case errors.Is(err, model.ErrKeyRefused):
		r.end(ctx, st, RunFailed, msgKeyRefused)
	case errors.Is(err, model.ErrRateLimited):
		r.end(ctx, st, RunFailed, msgBusy)
	case errors.Is(err, model.ErrUnavailable):
		r.end(ctx, st, RunFailed, msgUnavailable)
	case errors.Is(err, model.ErrModelMissing):
		slog.Warn("assistant model missing", "run", st.row.ID, "error", err)
		r.end(ctx, st, RunFailed, msgModelMissing)
	case errors.Is(err, ErrUnavailable), errors.Is(err, ErrDisabled):
		r.end(ctx, st, RunFailed, msgNoAccess)
	default:
		slog.Error("assistant run failed", "run", st.row.ID, "error", err)
		r.end(ctx, st, RunFailed, msgFailed)
	}
}

// end saves the run's last state; the stream ends.
func (r *Runner) end(ctx context.Context, st *runState, status, errText string) {
	if !r.save(ctx, st, status, nil, errText) {
		return
	}
	if errText != "" && status != RunInterrupted {
		r.hub.Publish(st.row.ID, wire.Chunk{Type: wire.ChunkError, ErrorText: errText})
	}
	r.hub.Publish(st.row.ID, wire.Finish("stop"))
	r.settle(st.row)
}

const titlePrompt = "Name this conversation in at most six words, in the language of the member's message. " +
	"Answer with the name only: no quotes and no final period."

// nameConversation names the conversation of run from the member's first message, beside the answer: the answer
// never waits for it, and the conversation list shows the name when it loads as the answer ends. A conversation is
// named by one call at a time.
func (r *Runner) nameConversation(run RunRow, m model.Model, question string) {
	r.mu.Lock()
	if r.stopping || r.naming[run.ConversationID] != nil {
		r.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), titleTimeout)
	r.naming[run.ConversationID] = cancel
	r.wg.Add(1)
	r.mu.Unlock()
	go func() {
		defer func() {
			r.mu.Lock()
			delete(r.naming, run.ConversationID)
			r.mu.Unlock()
			cancel()
			r.wg.Done()
		}()
		r.name(ctx, run, m, question)
	}()
}

// name asks the model for a short title, outside any transaction; a name the member gave meanwhile stays.
func (r *Runner) name(ctx context.Context, run RunRow, m model.Model, question string) {
	runes := []rune(question)
	if len(runes) > 1000 {
		runes = runes[:1000]
	}
	var text strings.Builder
	result, err := m.Step(ctx, model.Request{System: titlePrompt, Messages: []wire.Message{{ID: "title",
		Role: wire.RoleUser, Parts: []wire.Part{wire.TextPart{Text: "Member: " + string(runes)}}}}}, func(c wire.Chunk) {
		if c.Type == wire.ChunkTextDelta {
			text.WriteString(c.Delta)
		}
	})
	// the writes have their own time: the model call may have used most of ctx's
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), titleWriteTimeout)
	defer cancel()
	// a failed or slow call (a reasoning model may think for a minute) names the conversation after the message
	title := cleanTitle(question)
	if err == nil {
		r.saveTitleUsage(ctx, run, result.Usage)
		if named := cleanTitle(text.String()); named != "" {
			title = named
		}
	}
	if title == "" {
		return
	}
	if err := r.store.NameConversation(ctx, run.WorkspaceID, run.UserID, run.ConversationID, title); err != nil {
		slog.Warn("assistant title not saved", "run", run.ID, "error", err)
	}
}

// saveTitleUsage counts the title call in the run's usage.
func (r *Runner) saveTitleUsage(ctx context.Context, run RunRow, u model.Usage) {
	tx, err := r.store.db.WorkspaceTransaction(ctx, run.WorkspaceID.String())
	if err == nil {
		defer tx.Rollback()
		err = r.store.AddUsage(ctx, tx, UsageRow{WorkspaceID: run.WorkspaceID, UserID: run.UserID, RunID: run.ID,
			Provider: run.Provider, Model: run.Model, KeySource: run.KeySource, InputTokens: u.Input,
			OutputTokens: u.Output, CachedTokens: u.Cached})
		if err == nil {
			err = tx.Commit()
		}
	}
	if err != nil {
		slog.Warn("assistant title usage not saved", "run", run.ID, "error", err)
	}
}

// cleanTitle is the model's title on one line, without quotes or a final period, at most titleRunes long.
func cleanTitle(raw string) string {
	title := strings.Join(strings.Fields(raw), " ")
	title = strings.Trim(title, "\"'“”‘’`*#")
	title = strings.TrimSuffix(strings.TrimSpace(title), ".")
	runes := []rune(title)
	if len(runes) > titleRunes {
		cut := strings.LastIndex(string(runes[:titleRunes-1]), " ")
		if cut <= 0 {
			cut = len(string(runes[:titleRunes-1]))
		}
		title = strings.TrimSpace(string(runes[:titleRunes-1])[:cut]) + "…"
	}
	return title
}

func messageText(m wire.Message) string {
	var parts []string
	for _, part := range m.Parts {
		switch p := part.(type) {
		case wire.TextPart:
			parts = append(parts, p.Text)
		case wire.FilePart:
			if p.Filename != nil {
				parts = append(parts, *p.Filename)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// answered is a parked call and the member's answer.
type answered struct {
	call     pendingCall
	approved bool
	output   json.RawMessage
}

// Continue resumes the parked run of a conversation with the member's answers: the assistant message as the client
// holds it, with each waiting call approved or denied (approval-responded) or answered (ask_user,
// output-available). Every waiting call must be answered, with the same input and approval id as it waits with.
func (r *Runner) Continue(ctx context.Context, conv id.ID, answers wire.Message) (id.ID, error) {
	row, err := r.store.ActiveRun(ctx, conv)
	if err != nil {
		return id.ID{}, err
	}
	if row == nil || (row.Status != RunAwaitingApproval && row.Status != RunAwaitingInput) {
		return id.ID{}, ErrNotParked
	}
	var waiting pending
	if err := json.Unmarshal(row.Pending, &waiting); err != nil {
		return id.ID{}, fmt.Errorf("assistant: pending of run %s: %w", row.ID, err)
	}
	if r.now().UnixMilli() > waiting.ExpiresAt {
		if _, err := r.cancelParked(ctx, *row, msgExpired); err != nil {
			return id.ID{}, err
		}
		return id.ID{}, ErrApprovalExpired
	}
	resolved, err := match(waiting, answers)
	if err != nil {
		return id.ID{}, err
	}
	pre, err := r.prepare(ctx, row.WorkspaceID, row.UserID, conv, nil)
	if err != nil {
		return id.ID{}, err
	}
	// Claim the run: only one answer resumes it, on whichever server gets it.
	tx, err := r.store.db.WorkspaceTransaction(ctx, row.WorkspaceID.String())
	if err != nil {
		return id.ID{}, err
	}
	defer tx.Rollback()
	claimed := *row
	claimed.Status, claimed.Pending, claimed.ServerID = RunRunning, nil, r.serverID
	claimed.ResumedAt = r.now().UnixMilli()
	ok, err := r.store.updateRunIf(ctx, tx, claimed, row.Status)
	if err != nil {
		return id.ID{}, err
	}
	if !ok {
		return id.ID{}, ErrNotParked
	}
	runCtx, release := r.reserve(row.ID)
	if err := tx.Commit(); err != nil {
		release()
		return id.ID{}, err
	}
	if r.afterCommit != nil {
		r.afterCommit()
	}
	var history []Message
	var saved *Message
	for i, m := range pre.messages {
		if m.Seq == waiting.Seq {
			saved = &pre.messages[i]
			break
		}
		history = append(history, m)
	}
	st := &runState{row: claimed, resolved: pre.resolved, model: pre.model, system: pre.system, seq: waiting.Seq,
		loaded: pre.conv.LoadedGroups, memory: pre.memory, shared: pre.shared}
	if saved == nil {
		release()
		return id.ID{}, ErrNotFound
	}
	if st.history, err = fromStoredAll(history); err == nil {
		st.message, err = fromStored(*saved)
	}
	if err != nil {
		release()
		return id.ID{}, err
	}
	if mark, ok := markOf(st.message, st.row.ID); ok {
		st.saves = mark.Saves
	}
	r.launch(runCtx, release, st, func(ctx context.Context, emit func(wire.Chunk)) {
		p, err := r.store.Principal(ctx, st.row.WorkspaceID, st.row.UserID)
		for _, a := range resolved {
			switch {
			case a.call.Kind == kindInput:
				emit(wire.Chunk{Type: wire.ChunkToolOutputAvailable, ToolCallID: a.call.ID, Output: a.output, Dynamic: &dynamic})
			case !a.approved:
				emit(wire.Chunk{Type: wire.ChunkToolApprovalResponse, ApprovalID: a.call.ApprovalID, Approved: false})
				emit(wire.Chunk{Type: wire.ChunkToolOutputDenied, ToolCallID: a.call.ID, Dynamic: &dynamic})
			default:
				emit(wire.Chunk{Type: wire.ChunkToolApprovalResponse, ApprovalID: a.call.ApprovalID, Approved: true})
				def, found := r.definition(p, a.call.Name)
				if err != nil || !found {
					toolError(emit, a.call.ID, "You can no longer call "+a.call.Name+".")
					continue
				}
				if a.call.Guard != "" {
					if now, _ := r.fingerprint(withConversation(ctx, st.row.ConversationID), p, a.call.Name, a.call.Input); now != a.call.Guard {
						toolError(emit, a.call.ID, msgGuardChanged)
						continue
					}
				}
				r.run(ctx, st, p, def, a.call.ID, a.call.Input, emit)
			}
		}
	})
	return row.ID, nil
}

// AnswerApprovals approves or denies every call that the parked run of a member's conversation waits for, as the
// assistant in chat asks: the answer is the saved message with each approval responded, given to Continue. A
// question (ask_user) is answered in the assistant only: ErrNeedsAssistant.
func (r *Runner) AnswerApprovals(ctx context.Context, ws, user, conv id.ID, approved bool) (id.ID, error) {
	_, messages, err := r.store.GetConversation(ctx, ws, user, conv)
	if err != nil {
		return id.ID{}, err
	}
	row, err := r.store.ActiveRun(ctx, conv)
	if err != nil {
		return id.ID{}, err
	}
	if row == nil || (row.Status != RunAwaitingApproval && row.Status != RunAwaitingInput) {
		return id.ID{}, ErrNotParked
	}
	var waiting pending
	if err := json.Unmarshal(row.Pending, &waiting); err != nil {
		return id.ID{}, fmt.Errorf("assistant: pending of run %s: %w", row.ID, err)
	}
	for _, call := range waiting.Calls {
		if call.Kind != kindApproval {
			return id.ID{}, ErrNeedsAssistant
		}
	}
	var answer wire.Message
	found := false
	for _, m := range messages {
		if m.Seq == waiting.Seq {
			if answer, err = fromStored(m); err != nil {
				return id.ID{}, err
			}
			found = true
		}
	}
	if !found {
		return id.ID{}, ErrNotParked
	}
	for i, part := range answer.Parts {
		tool, ok := part.(wire.ToolPart)
		if !ok || tool.State != wire.ToolApprovalRequested || tool.Approval == nil {
			continue
		}
		approval := *tool.Approval
		approval.Approved = &approved
		tool.State, tool.Approval = wire.ToolApprovalResponded, &approval
		answer.Parts[i] = tool
	}
	return r.Continue(ctx, conv, answer)
}

func (r *Runner) definition(p *apitokens.Principal, name string) (mcp.ToolDef, bool) {
	if p == nil {
		return mcp.ToolDef{}, false
	}
	for _, def := range r.toolbox.List(p) {
		if def.Name == name {
			return def, true
		}
	}
	return mcp.ToolDef{}, false
}

// match checks the answers against the waiting calls.
func match(waiting pending, answers wire.Message) ([]answered, error) {
	if answers.ID != waiting.MessageID {
		return nil, fmt.Errorf("%w: another message", ErrAnswerMismatch)
	}
	parts := map[string]wire.ToolPart{}
	for _, part := range answers.Parts {
		if tool, ok := part.(wire.ToolPart); ok {
			parts[tool.ToolCallID] = tool
		}
	}
	out := make([]answered, 0, len(waiting.Calls))
	for _, call := range waiting.Calls {
		part, ok := parts[call.ID]
		if !ok || part.ToolName != call.Name || inputHash(part.Input) != call.Hash {
			return nil, fmt.Errorf("%w: call %s", ErrAnswerMismatch, call.ID)
		}
		a := answered{call: call}
		switch call.Kind {
		case kindApproval:
			if part.State != wire.ToolApprovalResponded || part.Approval == nil || part.Approval.ID != call.ApprovalID ||
				part.Approval.Approved == nil {
				return nil, fmt.Errorf("%w: call %s is not approved or denied", ErrAnswerMismatch, call.ID)
			}
			a.approved = *part.Approval.Approved
		case kindInput:
			if part.State != wire.ToolOutputAvailable {
				return nil, fmt.Errorf("%w: call %s is not answered", ErrAnswerMismatch, call.ID)
			}
			if err := ValidateAnswer(call.Input, part.Output); err != nil {
				return nil, fmt.Errorf("%w: %s", ErrAnswerMismatch, err.Error())
			}
			a.output = part.Output
		}
		out = append(out, a)
	}
	return out, nil
}

// Cancel ends the active run of a conversation: a run of this server stops at once and saves what it has; a
// parked run, or a run of another server, is marked cancelled, and the other server is told to stop it.
func (r *Runner) Cancel(ctx context.Context, conv id.ID) error {
	row, err := r.store.ActiveRun(ctx, conv)
	if err != nil {
		return err
	}
	if row == nil {
		return ErrNotFound
	}
	r.mu.Lock()
	cancel, here := r.active[row.ID]
	r.mu.Unlock()
	if here {
		cancel(errCancelled)
		return nil
	}
	if _, err := r.cancelParked(ctx, *row, ""); err != nil {
		return err
	}
	if row.Status == RunRunning {
		// the server that runs it stops it at once, not at its next save
		r.hub.SendCancel(row.ID)
	}
	r.hub.Publish(row.ID, wire.Finish("stop"))
	return nil
}

// cancelParked marks a run that this server does not run as cancelled, if its status is still row.Status.
func (r *Runner) cancelParked(ctx context.Context, row RunRow, reason string) (bool, error) {
	tx, err := r.store.db.WorkspaceTransaction(ctx, row.WorkspaceID.String())
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	from := row.Status
	row.Status, row.Pending, row.Error = RunCancelled, nil, reason
	ok, err := r.store.updateRunIf(ctx, tx, row, from)
	if err != nil || !ok {
		return false, err
	}
	if err := r.closeRun(ctx, tx, row); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	r.settle(row)
	return true, nil
}

// RecoverInterrupted marks running runs whose server is gone as interrupted (the member sees Retry): runs of
// servers not heard from, and this server's own runs from before a restart.
func (r *Runner) RecoverInterrupted(ctx context.Context) error {
	runs, err := r.store.runsWithStatus(ctx, RunRunning)
	if err != nil {
		return err
	}
	for _, row := range runs {
		r.mu.Lock()
		_, here := r.active[row.ID]
		r.mu.Unlock()
		if here || (row.ServerID != r.serverID && r.alive(row.ServerID)) {
			continue
		}
		if err := r.mark(ctx, row, RunInterrupted, msgRestarted); err != nil {
			return err
		}
	}
	return nil
}

// ExpireParked cancels runs whose parked calls waited past their expiry ("Approval expired"); a job runs it
// every ten minutes.
func (r *Runner) ExpireParked(ctx context.Context, now int64) error {
	runs, err := r.store.runsWithStatus(ctx, RunAwaitingApproval, RunAwaitingInput)
	if err != nil {
		return err
	}
	for _, row := range runs {
		var waiting pending
		if json.Unmarshal(row.Pending, &waiting) == nil && waiting.ExpiresAt >= now {
			continue
		}
		if _, err := r.cancelParked(ctx, row, msgExpired); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) mark(ctx context.Context, row RunRow, status, reason string) error {
	tx, err := r.store.db.WorkspaceTransaction(ctx, row.WorkspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	from := row.Status
	row.Status, row.Error = status, reason
	if ok, err := r.store.updateRunIf(ctx, tx, row, from, row.ServerID); err != nil || !ok {
		return err
	}
	if err := r.closeRun(ctx, tx, row); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.settle(row)
	return nil
}

// closeRun rewrites the message of a run that ended outside its loop (stop, expiry, restart), in tx: calls still
// waiting for an answer become errors, so the model never gets a call without a result, and the data-run part
// gets the run's final status, so clients stop waiting.
func (r *Runner) closeRun(ctx context.Context, tx *sql.Tx, row RunRow) error {
	stored, err := r.store.lastMessage(ctx, tx, row.ConversationID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || stored.Role != string(wire.RoleAssistant) {
		return err
	}
	message, err := fromStored(stored)
	if err != nil {
		return err
	}
	for _, part := range message.Parts {
		if data, ok := part.(wire.DataPart); ok && data.DataName == runPart && data.ID != row.ID.String() {
			return nil // the message of another run
		}
	}
	closed, err := toStored(closeMessage(message, row.ID, row.Status, row.Error))
	if err != nil {
		return err
	}
	return r.store.ReplaceMessage(ctx, tx, row.ConversationID, stored.Seq, closed)
}

// msgUnanswered is the error of a call whose run ended before the member answered it.
const msgUnanswered = "Not answered: the run ended first."

// closeMessage is m with every unanswered call closed and the data-run part of run set to status and reason (one
// more save).
func closeMessage(m wire.Message, run id.ID, status, reason string) wire.Message {
	parts := make([]wire.Part, 0, len(m.Parts)+1)
	marked := false
	for _, part := range m.Parts {
		switch p := part.(type) {
		case wire.ToolPart:
			part = closeCall(p)
		case wire.DataPart:
			if p.DataName == runPart && p.ID == run.String() {
				var mark runMark
				_ = json.Unmarshal(p.Data, &mark)
				p.Data, _ = json.Marshal(runMark{Status: status, Saves: mark.Saves + 1, Error: reason, Started: mark.Started})
				part, marked = p, true
			}
		}
		parts = append(parts, part)
	}
	if !marked {
		data, _ := json.Marshal(runMark{Status: status, Saves: 1, Error: reason})
		parts = append(parts, wire.DataPart{DataName: runPart, ID: run.String(), Data: data})
	}
	m.Parts = parts
	return m
}

// closeCall makes a call without a result an error (msgUnanswered); a call with a result stays as it is.
func closeCall(p wire.ToolPart) wire.ToolPart {
	switch p.State {
	case wire.ToolOutputAvailable, wire.ToolOutputError, wire.ToolOutputDenied:
		return p
	}
	text := msgUnanswered
	p.State, p.ErrorText, p.Approval = wire.ToolOutputError, &text, nil
	return p
}

// toStored is a UIMessage as assistant_messages keeps it.
func toStored(m wire.Message) (Message, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return Message{}, err
	}
	var out Message
	err = json.Unmarshal(raw, &out)
	return out, err
}

func fromStored(m Message) (wire.Message, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return wire.Message{}, err
	}
	var out wire.Message
	err = json.Unmarshal(raw, &out)
	return out, err
}

func fromStoredAll(messages []Message) ([]wire.Message, error) {
	out := make([]wire.Message, 0, len(messages))
	for _, m := range messages {
		decoded, err := fromStored(m)
		if err != nil {
			return nil, err
		}
		out = append(out, decoded)
	}
	return out, nil
}

// updateRunIf is UpdateRun when the run's status is still from; false when it changed meanwhile.
func (s *Store) updateRunIf(ctx context.Context, tx *sql.Tx, r RunRow, from string, fromServer ...string) (bool, error) {
	if finished(r.Status) && r.EndedAt == 0 {
		r.EndedAt = time.Now().UnixMilli()
	}
	query := "UPDATE assistant_runs SET status = $2, server_id = $3, steps = $4, pending = $5, error = $6, ended_at = $7, " +
		"resumed_at = $9 WHERE id = $1 AND status = $8"
	args := []any{r.ID, r.Status, r.ServerID, r.Steps, nullJSON(r.Pending), nullString(r.Error), nullMillis(r.EndedAt), from,
		nullMillis(r.ResumedAt)}
	// and still on the server it was read on: another server may have taken it since
	if len(fromServer) == 1 {
		query += " AND server_id = $10"
		args = append(args, fromServer[0])
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (s *Store) setLoadedGroups(ctx context.Context, tx *sql.Tx, conv id.ID, groups []string) error {
	encoded, err := json.Marshal(groups)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE assistant_conversations SET loaded_groups = $2 WHERE id = $1", conv, string(encoded))
	return err
}

// runsWithStatus are the runs of every workspace with one of the statuses (the sweeper's reads).
func (s *Store) runsWithStatus(ctx context.Context, statuses ...string) ([]RunRow, error) {
	query := db.NewSqlBuilder("SELECT " + runColumns + " FROM assistant_runs WHERE status IN (")
	list := query.Separated(", ")
	for _, status := range statuses {
		list.PushBind(status)
	}
	query.Push(") ORDER BY started_at LIMIT 1000")
	rows, err := s.db.Pool().QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunRow
	for rows.Next() {
		row, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

const (
	sweepEvery  = time.Minute
	expireEvery = 10 * time.Minute
	purgeEvery  = time.Hour
	// trashKeep is how long a deleted conversation stays before it is purged.
	trashKeep = 30 * 24 * time.Hour
)

// SweepWait is how long the sweeper waits before its first round: on Postgres long enough to hear every other
// server of the database.
func SweepWait(shared bool) time.Duration {
	if shared {
		return cluster.ServerTimeout + cluster.Tick
	}
	return 0
}

// Sweep marks the runs of stopped servers interrupted and starts the automations that are due every minute, expires parked calls every ten and purges
// conversations deleted 30 days ago every hour, until ctx ends. A failed round (a lock timeout) is retried at the
// next one; it never stops the server.
func (r *Runner) Sweep(ctx context.Context, wait time.Duration) error {
	select {
	case <-time.After(wait):
	case <-ctx.Done():
		return nil
	}
	lastExpiry, lastPurge := time.Time{}, time.Time{}
	for {
		if err := r.RecoverInterrupted(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("assistant sweep", "error", err)
		}
		if err := r.RunDueAutomations(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("assistant automations", "error", err)
		}
		if time.Since(lastExpiry) >= expireEvery {
			if err := r.ExpireParked(ctx, r.now().UnixMilli()); err != nil && ctx.Err() == nil {
				slog.Warn("assistant approval expiry", "error", err)
			} else {
				lastExpiry = time.Now()
			}
		}
		if time.Since(lastPurge) >= purgeEvery {
			before := timestamp.Millis(r.now().Add(-trashKeep).UnixMilli())
			_, err := r.store.PurgeDeleted(ctx, before)
			if err == nil && r.files != nil {
				_, err = r.files.PurgeUnsent(ctx, r.now())
			}
			if err != nil && ctx.Err() == nil {
				slog.Warn("assistant trash purge", "error", err)
			} else {
				lastPurge = time.Now()
			}
		}
		select {
		case <-time.After(sweepEvery):
		case <-ctx.Done():
			return nil
		}
	}
}
