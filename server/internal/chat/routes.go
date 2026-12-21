package chat

// routes.go: the routes, the publishing of a write's events, and the problem mapping.
// Session-authenticated. Every write answers with the changed record and the chat events it caused for the
// caller, so the web client updates its cache without a refetch.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/imageproxy"
	"github.com/coollabsio/orbit/server/internal/klipy"
	"github.com/coollabsio/orbit/server/internal/linkpreview"
	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
)

type routes struct {
	auth     *session.Authenticator
	store    *Store
	hub      *live.Hub
	services Services
	clicks   *clickSender
}

// Services are the rest of ChatState: what the routes of integrations, links and reports use besides the store.
type Services struct {
	// PublicOrigin is the origin of the webhook URLs that Orbit shows (ORBIT_PUBLIC_ORIGIN).
	PublicOrigin string
	// AppKey encrypts the signing secrets of interactive webhooks and decrypts the KLIPY API key; nil turns
	// interactivity and GIFs off.
	AppKey *[32]byte
	// Development lets request URLs be http and local, for a receiver on the developer's machine.
	Development bool
	// Mailer emails the installation admins about a reported message; nil sends nothing.
	Mailer *mailer.Mailer
	// LinkPreviews reads link previews (tests name local services); nil is the default previewer.
	LinkPreviews *linkpreview.Previewer
	// ImageProxy loads outside images for /api/v1/image (shared with mail, so the fetch limit is global); nil is a
	// proxy of its own.
	ImageProxy *imageproxy.ImageProxy
	// Klipy searches GIFs and stickers on KLIPY with the key that the admin set; nil is the default client.
	Klipy *klipy.Client
}

// Register adds the chat routes (chat_router) and the live socket.
func Register(r *httpx.Router, auth *session.Authenticator, store *Store, services Services) {
	if services.LinkPreviews == nil {
		services.LinkPreviews = linkpreview.New(linkpreview.DefaultConfig())
	}
	if services.ImageProxy == nil {
		services.ImageProxy = imageproxy.New()
	}
	if services.Klipy == nil {
		services.Klipy = klipy.New()
	}
	h := &routes{auth: auth, store: store, hub: live.Of(store.db), services: services,
		clicks: newClickSender(services.Development)}
	const ws = "/api/v1/workspaces/{workspace_id}"
	r.Handle("POST /api/v1/hooks/apps/{hook_id}", h.receiveApp)
	r.Handle("GET "+ws+"/apps", h.listApps)
	r.Handle("POST "+ws+"/apps", h.configureApp)
	r.Handle("GET "+ws+"/chat/conversations", h.listConversations)
	r.Handle("POST "+ws+"/chat/conversations", h.createChannel)
	r.Handle("PATCH "+ws+"/chat/conversations/{conversation_id}", h.updateChannel)
	r.Handle("POST "+ws+"/chat/conversations/{conversation_id}/archive", h.archiveChannel)
	r.Handle("POST "+ws+"/chat/conversations/{conversation_id}/join", h.joinChannel)
	r.Handle("POST "+ws+"/chat/conversations/{conversation_id}/leave", h.leaveChannel)
	r.Handle("POST "+ws+"/chat/conversations/{conversation_id}/members", h.addMembers)
	r.Handle("DELETE "+ws+"/chat/conversations/{conversation_id}/members/{user_id}", h.removeMember)
	r.Handle("POST "+ws+"/chat/dms", h.openDm)
	r.Handle("GET "+ws+"/chat/categories", h.listCategories)
	r.Handle("POST "+ws+"/chat/categories", h.createCategory)
	r.Handle("PATCH "+ws+"/chat/categories/{category_id}", h.renameCategory)
	r.Handle("DELETE "+ws+"/chat/categories/{category_id}", h.deleteCategory)
	r.Handle("POST "+ws+"/chat/move", h.moveCategory)
	r.Handle("POST "+ws+"/chat/conversations/{conversation_id}/place", h.placeChannel)
	r.Handle("GET "+ws+"/chat/conversations/{conversation_id}/messages", h.listMessages)
	r.Handle("POST "+ws+"/chat/conversations/{conversation_id}/messages", h.sendMessage)
	r.Handle("PATCH "+ws+"/chat/messages/{message_id}", h.editMessage)
	r.Handle("DELETE "+ws+"/chat/messages/{message_id}", h.deleteMessage)
	r.Handle("PUT "+ws+"/chat/messages/{message_id}/reactions/{emoji}", h.addReaction)
	r.Handle("DELETE "+ws+"/chat/messages/{message_id}/reactions/{emoji}", h.removeReaction)
	r.Handle("POST "+ws+"/chat/messages/{message_id}/forward", h.forwardMessage)
	r.Handle("PUT "+ws+"/chat/messages/{message_id}/pin", h.pinMessage)
	r.Handle("GET "+ws+"/chat/conversations/{conversation_id}/pins", h.listPins)
	r.Handle("GET "+ws+"/chat/conversations/{conversation_id}/threads", h.listThreads)
	r.Handle("GET "+ws+"/chat/threads", h.listFollowedThreads)
	r.Handle("GET "+ws+"/chat/unread-threads", h.listUnreadThreads)
	r.Handle("GET "+ws+"/chat/threads/{root_id}", h.getThread)
	r.Handle("GET "+ws+"/chat/search", h.search)
	r.Handle("GET "+ws+"/chat/states", h.listStates)
	r.Handle("PATCH "+ws+"/chat/conversations/{conversation_id}/state", h.updateState)
	r.Handle("POST "+ws+"/chat/conversations/{conversation_id}/read", h.readConversation)
	r.Handle("POST "+ws+"/chat/messages/{message_id}/unread", h.markUnread)
	r.Handle("POST "+ws+"/chat/threads/{root_id}/read", h.readThread)
	r.Handle("PUT "+ws+"/chat/threads/{root_id}/follow", h.followThread)
	r.Handle("POST "+ws+"/chat/read-all", h.readAll)
	r.Handle("POST "+ws+"/chat/read-restore", h.restoreRead)
	r.HandleHTTP("GET "+ws+"/live", h.socket(), true)
	registerExtra(r, h)
}

// registerExtra registers the routes of the other route files (emoji, stickers, files, links, safety, webhooks,
// interactions, events); each of them appends its registration in an init().
var extraRoutes []func(r *httpx.Router, h *routes)

func registerExtra(r *httpx.Router, h *routes) {
	for _, register := range extraRoutes {
		register(r, h)
	}
}

// unseenSeq is a number no live socket has seen (the largest integer a browser reads exactly).
const unseenSeq uint64 = 1<<53 - 1

// publish runs a write and sends its events to the live sockets. The hub's write lock is
// held from before the write's transaction until the events are out, so the events of a workspace are published
// in commit order. The write runs with a context that the client's disconnect does not cancel,
// so nothing stops it between the commit and the events.
func publish[T any](ctx context.Context, h *routes, workspaceID, actorID id.ID, write func(context.Context) (*Written[T], error)) (*Written[T], uint64, error) {
	ctx = context.WithoutCancel(ctx)
	unlock, err := h.hub.WriteLock(ctx, workspaceID)
	if err != nil {
		return nil, 0, err
	}
	defer unlock()
	written, err := write(ctx)
	if err != nil {
		return nil, 0, err
	}
	newEvents := make([]live.NewEvent, len(written.Events))
	for i, emitted := range written.Events {
		newEvents[i] = emitted.Live()
	}
	// The number of the write's last event. A client that has seen it on its socket knows that the response is
	// not news, and that it must not put it over newer events.
	seq, err := h.hub.Publish(ctx, workspaceID, newEvents)
	if err != nil {
		// The write is done; the sockets miss its events until they resync. No socket has seen this number, so
		// the writer's client applies the response.
		slog.Warn("chat events for the live socket", "error", err.Error())
		seq = unseenSeq
	}
	if len(written.Inbox) > 0 {
		h.hub.Signal(workspaceID, live.Users(written.Inbox...), "inbox", map[string]any{"type": "changed"})
	}
	// The write changed counters of other members. Their states are read here, for the members who are connected
	// only, so a send costs the same in a channel of any size.
	var others []id.ID
	for _, userID := range h.hub.Online(workspaceID) {
		if userID != actorID {
			others = append(others, userID)
		}
	}
	var states []live.NewEvent
	if written.Counted != nil {
		found, err := h.store.StatesFor(ctx, *written.Counted, others)
		if err != nil {
			slog.Warn("chat states for the live socket", "error", err.Error())
		}
		for _, state := range found {
			states = append(states, LiveEvent(live.Users(state.UserID), StateChanged{State: state.State}))
		}
	}
	if written.Replied != nil {
		found, err := h.store.ThreadStatesFor(ctx, *written.Replied, others)
		if err != nil {
			slog.Warn("thread states for the live socket", "error", err.Error())
		}
		for _, state := range found {
			states = append(states, LiveEvent(live.Users(state.UserID), ThreadChanged{State: state.State}))
		}
	}
	if _, err := h.hub.Publish(ctx, workspaceID, states); err != nil {
		slog.Warn("chat states for the live socket", "error", err.Error())
	}
	return written, seq, nil
}

// chatWrite is ChatWrite<T>: the changed record and the chat events that this write caused for the caller.
type chatWrite[T any] struct {
	Result T           `json:"result"`
	Events []ChatEvent `json:"events"`
	Seq    uint64      `json:"seq"`
}

// chatEvents is ChatEvents: a write without a record of its own.
type chatEvents struct {
	Events []ChatEvent `json:"events"`
	Seq    uint64      `json:"seq"`
}

// call is one authenticated request: who calls, in which workspace.
type call struct {
	workspaceID id.ID
	actorID     id.ID
}

// enter authenticates (401) and parses the workspace id (404).
func (h *routes) enter(c *httpx.Ctx) (call, error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return call{}, err
	}
	workspaceID, err := id.Parse(c.Path("workspace_id"))
	if err != nil {
		return call{}, problem(ErrNotFound)
	}
	return call{workspaceID: workspaceID, actorID: s.User.ID}, nil
}

// pathID is an id from the path. One that does not parse names nothing.
func pathID(c *httpx.Ctx, name string) (id.ID, error) {
	parsed, err := id.Parse(c.Path(name))
	if err != nil {
		return id.ID{}, problem(ErrNotFound)
	}
	return parsed, nil
}

// bodyID is an id from the body: 422 on field when it does not parse.
func bodyID(value, field string) (id.ID, error) {
	parsed, err := id.Parse(value)
	if err != nil {
		return id.ID{}, problem(invalid(field))
	}
	return parsed, nil
}

func optionalBodyID(value *string, field string) (*id.ID, error) {
	if value == nil {
		return nil, nil
	}
	parsed, err := bodyID(*value, field)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func bodyIDs(values []bodyString, field string) ([]id.ID, error) {
	ids := make([]id.ID, 0, len(values))
	for _, value := range values {
		parsed, err := bodyID(string(value), field)
		if err != nil {
			return nil, err
		}
		ids = append(ids, parsed)
	}
	return ids, nil
}

// bodyString is a String inside a list or a nested object of a body: null is a 400.
type bodyString string

func (s *bodyString) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return errors.New("invalid type: null, expected a string")
	}
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	*s = bodyString(text)
	return nil
}

// read answers a read.
func read[T any](c *httpx.Ctx, value T, err error) error {
	if err != nil {
		return problem(err)
	}
	return c.OK(value)
}

// write runs a write and answers with its record, events and seq.
func write[T any](c *httpx.Ctx, h *routes, k call, run func(context.Context) (*Written[T], error)) (*Written[T], error) {
	written, seq, err := publish(c.Context(), h, k.workspaceID, k.actorID, run)
	if err != nil {
		return nil, problem(err)
	}
	return written, c.OK(chatWrite[T]{Result: written.Value, Events: written.EventsFor(k.actorID), Seq: seq})
}

// writeEvents runs a write without a record and answers with its events and seq.
func writeEvents(c *httpx.Ctx, h *routes, k call, run func(context.Context) (*Written[struct{}], error)) error {
	written, seq, err := publish(c.Context(), h, k.workspaceID, k.actorID, run)
	if err != nil {
		return problem(err)
	}
	return c.OK(chatEvents{Events: written.EventsFor(k.actorID), Seq: seq})
}

// problem maps a ChatError to its problem.
func problem(err error) error {
	var (
		forbiddenErr *ForbiddenError
		conflictErr  *ConflictError
		invalidErr   *InvalidError
		tooLongErr   *TooLongError
		apiErr       *httpx.Error
	)
	switch {
	case errors.As(err, &apiErr):
		return apiErr
	case errors.Is(err, ErrNotFound):
		return httpx.NewError(http.StatusNotFound, "chat_not_found", "Not found",
			"This conversation or message is not available.")
	case errors.As(err, &forbiddenErr):
		return httpx.NewError(http.StatusForbidden, "chat_forbidden", "Action forbidden", forbiddenErr.Detail)
	case errors.As(err, &conflictErr):
		return httpx.NewError(http.StatusConflict, "chat_conflict", "Conflict", conflictErr.Detail)
	case errors.As(err, &invalidErr):
		return httpx.Validation(invalidErr.Field)
	case errors.As(err, &tooLongErr):
		return httpx.NewError(http.StatusUnprocessableEntity, "chat_message_too_long", "Message too long",
			fmt.Sprintf("A message can have at most %d characters.", tooLongErr.Max))
	case errors.Is(err, ErrEmojiNameTaken):
		return httpx.NewError(http.StatusConflict, "emoji_name_taken", "Emoji name taken",
			"An emoji with this name exists in this workspace.")
	case errors.Is(err, ErrEmojiLimit):
		return httpx.NewError(http.StatusConflict, "emoji_limit_reached", "Too many emoji",
			"A workspace can have at most 200 custom emoji.")
	case errors.Is(err, ErrStickerNameTaken):
		return httpx.NewError(http.StatusConflict, "sticker_name_taken", "Sticker name taken",
			"A sticker with this name exists in this workspace.")
	case errors.Is(err, ErrStickerLimit):
		return httpx.NewError(http.StatusConflict, "sticker_limit_reached", "Too many stickers",
			"A workspace can have at most 100 custom stickers.")
	}
	return uploadProblem(err)
}
