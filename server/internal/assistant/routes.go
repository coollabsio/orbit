package assistant

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/assistant/wire"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
)

const (
	// maxMessageText is the longest text of one member message, in bytes.
	maxMessageText = 32_000
	// streamWatch is how often a stream reads its run's status: a server that stops publishes no finish chunk.
	streamWatch = 10 * time.Second
	// streamGrace is how long a stream waits for the last chunks of a run that has ended (its title is named
	// after the last save).
	streamGrace = titleTimeout + 5*time.Second
)

type conversationRoutes struct {
	auth   *session.Authenticator
	runner *Runner
	store  *Store
	hub    *Hub
	watch  time.Duration
	grace  time.Duration
}

// RegisterConversations adds the conversations of the assistant panel and the streams of their runs.
func RegisterConversations(r *httpx.Router, auth *session.Authenticator, runner *Runner) {
	h := &conversationRoutes{auth: auth, runner: runner, store: runner.store, hub: runner.hub, watch: streamWatch,
		grace: streamGrace}
	const base = "/api/v1/workspaces/{workspace_id}/assistant/conversations"
	r.Handle("GET "+base, h.list)
	r.Handle("POST "+base, h.create)
	r.Handle("GET "+base+"/{conversation_id}", h.get)
	r.Handle("PATCH "+base+"/{conversation_id}", h.rename)
	r.Handle("DELETE "+base+"/{conversation_id}", h.remove)
	r.Handle("POST "+base+"/{conversation_id}/messages", h.messages)
	r.Handle("GET "+base+"/{conversation_id}/stream", h.resume)
	r.Handle("POST "+base+"/{conversation_id}/cancel", h.cancel)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/assistant/runs/{run_id}/calls/{call_id}/undo", h.undo)
	registerMemories(r, h)
	registerAutomations(r, h)
}

func unavailable() *httpx.Error {
	return httpx.NewError(http.StatusForbidden, "assistant_unavailable", "The assistant is not available to you",
		"Guests cannot use the assistant in this workspace.")
}

func invalidMessage(detail string) *httpx.Error {
	return httpx.NewError(http.StatusUnprocessableEntity, "assistant_message_invalid", "The message cannot be sent", detail)
}

func invalidTitle() *httpx.Error {
	return httpx.NewError(http.StatusUnprocessableEntity, "assistant_title_invalid", "Check the title",
		"A title has 1 to 60 characters.")
}

// runError is the answer to a Start or Continue that did not start a run.
func runError(err error) error {
	var quota *QuotaError
	switch {
	case errors.As(err, &quota):
		return httpx.NewError(http.StatusTooManyRequests, "assistant_quota", "No assistant messages left this month", quota.Error())
	case errors.Is(err, ErrNotFound):
		return notFound()
	case errors.Is(err, ErrRunActive):
		return httpx.NewError(http.StatusConflict, "assistant_run_active", "The assistant is still working",
			"Wait for the answer, or stop it, before you send another message.")
	case errors.Is(err, ErrNotConfigured):
		return httpx.NewError(http.StatusConflict, "assistant_not_configured", "The assistant is not set up",
			"An administrator must choose an AI model first.")
	case errors.Is(err, ErrDisabled):
		return httpx.NewError(http.StatusConflict, "assistant_disabled", "The assistant is turned off",
			"The assistant is turned off in this workspace.")
	case errors.Is(err, ErrUnavailable):
		return unavailable()
	case errors.Is(err, ErrNotParked):
		return httpx.NewError(http.StatusConflict, "assistant_nothing_to_continue", "Nothing waits for an answer",
			"The assistant does not wait for an approval or an answer in this conversation.")
	case errors.Is(err, ErrApprovalExpired):
		return httpx.NewError(http.StatusConflict, "assistant_approval_expired", "The approval expired",
			"The assistant waited too long and stopped. Ask again.")
	case errors.Is(err, ErrFilesInvalid):
		return invalidMessage("A file of the message is missing, or it is not yours. Attach it again.")
	case errors.Is(err, ErrAnswerMismatch):
		return invalidMessage("The answer does not match what the assistant asked.")
	}
	return httpx.Internal(err)
}

// caller is the member and the path's workspace; guest is true for workspace guests.
func (h *conversationRoutes) caller(c *httpx.Ctx) (ws, user id.ID, guest bool, err error) {
	ws, actor, err := memberOf(c, h.auth, h.store.db)
	if err != nil {
		return ws, user, false, err
	}
	return ws, actor.UserID, actor.IsGuest(), nil
}

// conversation is the path's conversation, when it is one of the caller's.
func (h *conversationRoutes) conversation(c *httpx.Ctx) (Conversation, error) {
	ws, user, guest, err := h.caller(c)
	if err != nil {
		return Conversation{}, err
	}
	conv, err := httpx.ParseID(c.Path("conversation_id"), notFound())
	if err != nil || guest {
		return Conversation{}, notFound()
	}
	out, err := h.store.conversation(c.Context(), h.store.db.Pool(), ws, user, conv)
	if errors.Is(err, ErrNotFound) {
		return out, notFound()
	}
	if err != nil {
		return out, httpx.Internal(err)
	}
	return out, nil
}

type conversationPage struct {
	Conversations []Conversation `json:"conversations"`
	NextCursor    *string        `json:"next_cursor"`
}

func (h *conversationRoutes) list(c *httpx.Ctx) error {
	ws, user, guest, err := h.caller(c)
	if err != nil {
		return err
	}
	if guest {
		return c.OK(conversationPage{Conversations: []Conversation{}})
	}
	query := c.R.URL.Query()
	limit := 0
	if raw := query.Get("limit"); raw != "" {
		if limit, err = strconv.Atoi(raw); err != nil || limit < 1 {
			return httpx.NewError(http.StatusBadRequest, "invalid_request", "Invalid request", "limit is a positive number.")
		}
	}
	conversations, next, err := h.store.ListConversations(c.Context(), ws, user, query.Get("cursor"), limit)
	if errors.Is(err, ErrNotFound) {
		return httpx.NewError(http.StatusBadRequest, "invalid_request", "Invalid request", "The cursor is not valid.")
	}
	if err != nil {
		return httpx.Internal(err)
	}
	out := conversationPage{Conversations: conversations}
	if next != "" {
		out.NextCursor = &next
	}
	return c.OK(out)
}

// cleanConversationTitle is a title as members set it: trimmed, 1 to titleRunes characters.
func cleanConversationTitle(raw string) (string, bool) {
	title := strings.TrimSpace(raw)
	return title, title != "" && utf8.RuneCountInString(title) <= titleRunes
}

func (h *conversationRoutes) create(c *httpx.Ctx) error {
	ws, user, guest, err := h.caller(c)
	if err != nil {
		return err
	}
	if guest {
		return unavailable()
	}
	var body struct {
		Title *string `json:"title"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	title := DefaultTitle
	if body.Title != nil {
		var ok bool
		if title, ok = cleanConversationTitle(*body.Title); !ok {
			return invalidTitle()
		}
	}
	conv, err := h.store.CreateConversation(c.Context(), ws, user, title)
	if err != nil {
		return httpx.Internal(err)
	}
	return c.Created(conv)
}

type runSummary struct {
	ID     id.ID  `json:"id"`
	Status string `json:"status"`
}

type conversationDetail struct {
	Conversation Conversation `json:"conversation"`
	Messages     []Message    `json:"messages"`
	ActiveRun    *runSummary  `json:"active_run"`
}

func (h *conversationRoutes) get(c *httpx.Ctx) error {
	conv, err := h.conversation(c)
	if err != nil {
		return err
	}
	messages, err := h.store.Messages(c.Context(), conv.ID)
	if err != nil {
		return httpx.Internal(err)
	}
	out := conversationDetail{Conversation: conv, Messages: messages}
	run, err := h.store.ActiveRun(c.Context(), conv.ID)
	if err != nil {
		return httpx.Internal(err)
	}
	if run != nil {
		out.ActiveRun = &runSummary{ID: run.ID, Status: run.Status}
	}
	return c.OK(out)
}

func (h *conversationRoutes) rename(c *httpx.Ctx) error {
	conv, err := h.conversation(c)
	if err != nil {
		return err
	}
	var body struct {
		Title string `json:"title"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	title, ok := cleanConversationTitle(body.Title)
	if !ok {
		return invalidTitle()
	}
	if err := h.store.RenameConversation(c.Context(), conv.WorkspaceID, conv.UserID, conv.ID, title); err != nil {
		return runError(err)
	}
	return c.NoContent()
}

func (h *conversationRoutes) remove(c *httpx.Ctx) error {
	conv, err := h.conversation(c)
	if err != nil {
		return err
	}
	if err := h.runner.Cancel(c.Context(), conv.ID); err != nil && !errors.Is(err, ErrNotFound) {
		return httpx.Internal(err)
	}
	if err := h.store.DeleteConversation(c.Context(), conv.WorkspaceID, conv.UserID, conv.ID); err != nil {
		return runError(err)
	}
	return c.NoContent()
}

func (h *conversationRoutes) cancel(c *httpx.Ctx) error {
	conv, err := h.conversation(c)
	if err != nil {
		return err
	}
	if err := h.runner.Cancel(c.Context(), conv.ID); err != nil && !errors.Is(err, ErrNotFound) {
		return httpx.Internal(err)
	}
	return c.NoContent()
}

// undo runs the inverse of a write of one of the caller's runs (spec §5.4).
func (h *conversationRoutes) undo(c *httpx.Ctx) error {
	ws, user, guest, err := h.caller(c)
	if err != nil {
		return err
	}
	run, err := httpx.ParseID(c.Path("run_id"), notFound())
	if err != nil || guest {
		return notFound()
	}
	var failed *UndoFailedError
	switch err := h.runner.Undo(c.Context(), ws, user, run, c.Path("call_id")); {
	case err == nil:
		return c.NoContent()
	case errors.Is(err, ErrNotFound):
		return notFound()
	case errors.Is(err, ErrUndoUsed):
		return httpx.NewError(http.StatusConflict, "assistant_undo_used", "Already undone", "This change was undone already.")
	case errors.Is(err, ErrUndoChanged):
		return httpx.NewError(http.StatusConflict, "assistant_undo_changed", "Changed since",
			"It changed after the assistant's change. Open it to undo by hand.")
	case errors.Is(err, ErrRunActive), errors.Is(err, ErrUnavailable):
		return runError(err)
	case errors.As(err, &failed):
		return httpx.NewError(http.StatusConflict, "assistant_undo_failed", "Cannot undo", failed.Text)
	default:
		return httpx.Internal(err)
	}
}

type pageBody struct {
	Route  string `json:"route"`
	Entity *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	} `json:"entity"`
}

type messageRequest struct {
	// The last message only: a member's message, or the assistant message with the member's approvals and answers.
	Message json.RawMessage `json:"message"`
	Context *pageBody       `json:"context"`
}

// userText checks a member's message: text parts and at most maxMessageFiles file parts (uploaded files of
// workspace ws), not blank unless it has files, at most maxMessageText bytes of text.
func userText(ws id.ID, m wire.Message) error {
	if len(m.Parts) == 0 {
		return invalidMessage("Write a message.")
	}
	size, blank, fileCount := 0, true, 0
	for _, part := range m.Parts {
		switch p := part.(type) {
		case wire.TextPart:
			size += len(p.Text)
			blank = blank && strings.TrimSpace(p.Text) == ""
		case wire.FilePart:
			if _, ok := fileIDOf(ws, p.URL); !ok {
				return invalidMessage("Upload a file before you send it.")
			}
			fileCount++
		default:
			return invalidMessage("A message holds text and files only.")
		}
	}
	if fileCount > maxMessageFiles {
		return invalidMessage("A message holds at most 5 files.")
	}
	if blank && fileCount == 0 {
		return invalidMessage("Write a message.")
	}
	if size > maxMessageText {
		return invalidMessage("The message is too long.")
	}
	return nil
}

func (b *pageBody) page() (*PageContext, error) {
	if b == nil {
		return nil, nil
	}
	page := &PageContext{Route: b.Route}
	if b.Entity != nil {
		page.EntityType, page.EntityID = b.Entity.Type, b.Entity.ID
	}
	if len(page.Route) > 512 || len(page.EntityType) > 40 || len(page.EntityID) > 100 {
		return nil, invalidMessage("The page context is too long.")
	}
	return page, nil
}

// messages starts a run with a member's message, or continues the parked run with the member's answers, and
// streams the run. The server keeps the history: a posted assistant message only answers the calls that wait.
func (h *conversationRoutes) messages(c *httpx.Ctx) error {
	conv, err := h.conversation(c)
	if err != nil {
		return err
	}
	var body messageRequest
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	var message wire.Message
	if err := json.Unmarshal(body.Message, &message); err != nil {
		return invalidMessage("The message is not a UI message.")
	}
	var run id.ID
	switch message.Role {
	case wire.RoleUser:
		if err := userText(conv.WorkspaceID, message); err != nil {
			return err
		}
		page, err := body.Context.page()
		if err != nil {
			return err
		}
		run, err = h.runner.Start(c.Context(), StartInput{WorkspaceID: conv.WorkspaceID, UserID: conv.UserID,
			ConversationID: conv.ID, Message: message, Page: page, Trigger: OriginPanel})
		if err != nil {
			return runError(err)
		}
	case wire.RoleAssistant:
		if run, err = h.runner.Continue(c.Context(), conv.ID, message); err != nil {
			return runError(err)
		}
	default:
		return invalidMessage("Send a member's message or the answers to the assistant's questions.")
	}
	ch, stop := h.hub.Subscribe(run)
	h.stream(c, run, ch, stop, nil)
	return nil
}

// resume is the stream of the conversation's running run for a client that reconnects: the run's message as it
// was saved, then the chunks that came after that save. useChat reads it as a replay and builds the message again.
func (h *conversationRoutes) resume(c *httpx.Ctx) error {
	conv, err := h.conversation(c)
	if err != nil {
		return err
	}
	run, err := h.store.ActiveRun(c.Context(), conv.ID)
	if err != nil {
		return httpx.Internal(err)
	}
	if run == nil || run.Status != RunRunning {
		return c.NoContent()
	}
	saved, err := h.store.lastMessage(c.Context(), h.store.db.Pool(), conv.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return c.NoContent()
	}
	if err != nil {
		return httpx.Internal(err)
	}
	message, err := fromStored(saved)
	if err != nil {
		return httpx.Internal(err)
	}
	mark, _ := markOf(message, run.ID)
	replay := wire.Replay(message)
	if finished(mark.Status) {
		// The run ended after it was read: the saved message is the whole answer.
		ch := make(chan wire.Chunk)
		close(ch)
		h.stream(c, run.ID, ch, func() {}, replay)
		return nil
	}
	// A run parked when its message was saved and running now was continued: its new segment may not have reached
	// this server, and the ended one must not be replayed.
	subscribe := h.hub.Subscribe
	if mark.Status == RunAwaitingApproval || mark.Status == RunAwaitingInput {
		subscribe = h.hub.SubscribeNext
	}
	ch, stop := subscribe(run.ID)
	h.stream(c, run.ID, skipSaved(ch, run.ID, mark.Saves), stop, replay)
	return nil
}

// skipSaved drops the live chunks that the saved message already holds: every chunk before the run's mark with
// saves or more. The segment's own start chunk is dropped too; the replay starts the message.
func skipSaved(ch <-chan wire.Chunk, run id.ID, saves int) <-chan wire.Chunk {
	out := make(chan wire.Chunk, cap(ch))
	go func() {
		defer close(out)
		skipping := true
		for c := range ch {
			if c.Type == wire.ChunkStart {
				continue
			}
			if skipping && c.Type == wire.ChunkData && c.DataName == runPart && c.ID == run.String() {
				var mark runMark
				skipping = json.Unmarshal(c.Data, &mark) != nil || mark.Saves < saves
			}
			if !skipping || c.Type == wire.ChunkFinish {
				out <- c
			}
		}
	}()
	return out
}

// stream writes a run's chunks as the UI message stream: first, then ch until it closes or the client leaves.
// It ends with a finish chunk; when the run's server stops without one, the run's status ends the stream.
func (h *conversationRoutes) stream(c *httpx.Ctx, run id.ID, ch <-chan wire.Chunk, stop func(), first []wire.Chunk) {
	ctx := c.Context()
	out := make(chan wire.Chunk, len(first)+1)
	for _, chunk := range first {
		out <- chunk
	}
	go func() {
		defer close(out)
		defer stop()
		ticker := time.NewTicker(h.watch)
		defer ticker.Stop()
		var ended time.Time
		finishedStream := false
		for {
			select {
			case chunk, ok := <-ch:
				if !ok {
					if !finishedStream {
						out <- wire.Finish("stop")
					}
					return
				}
				finishedStream = chunk.Type == wire.ChunkFinish
				out <- chunk
			case <-ticker.C:
				if ended.IsZero() {
					if row, err := h.store.GetRun(context.WithoutCancel(ctx), run); err == nil && row.Status != RunRunning {
						ended = time.Now()
					}
				} else if time.Since(ended) > h.grace {
					h.endStream(ctx, run, out)
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	_ = wire.WriteSSE(c.W, out)
}

// endStream ends the stream of a run that ended without its finish chunk reaching this server.
func (h *conversationRoutes) endStream(ctx context.Context, run id.ID, out chan<- wire.Chunk) {
	if row, err := h.store.GetRun(context.WithoutCancel(ctx), run); err == nil && row.Error != "" {
		out <- wire.Chunk{Type: wire.ChunkError, ErrorText: row.Error}
	}
	out <- wire.Finish("stop")
}
