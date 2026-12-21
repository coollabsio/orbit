package assistant

import (
	"errors"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// registerMemories adds the member's memories and preferences (spec §9.1): Account settings → Assistant.
func registerMemories(r *httpx.Router, h *conversationRoutes) {
	const base = "/api/v1/workspaces/{workspace_id}/assistant"
	r.Handle("GET "+base+"/memories", h.listMemories)
	r.Handle("POST "+base+"/memories", h.addMemory)
	r.Handle("DELETE "+base+"/memories", h.clearMemories)
	r.Handle("PATCH "+base+"/memories/{memory_id}", h.updateMemory)
	r.Handle("DELETE "+base+"/memories/{memory_id}", h.deleteMemory)
	r.Handle("GET "+base+"/preferences", h.preferences)
	r.Handle("PUT "+base+"/preferences", h.savePreferences)
}

// member is the caller and the workspace; guests have no assistant.
func (h *conversationRoutes) member(c *httpx.Ctx) (ws, user id.ID, err error) {
	ws, user, guest, err := h.caller(c)
	if err != nil {
		return ws, user, err
	}
	if guest {
		return ws, user, unavailable()
	}
	return ws, user, nil
}

type memoryPage struct {
	Memories []Memory `json:"memories"`
	// Limit is how many memories a member keeps.
	Limit int `json:"limit"`
}

type memoryBody struct {
	Content string `json:"content"`
}

func memoryProblem(err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return notFound()
	case errors.Is(err, ErrMemoryFull):
		return httpx.NewError(http.StatusConflict, "assistant_memory_full", "Memory is full",
			"You keep 50 memories. Delete one first.")
	case errors.Is(err, ErrMemoryInvalid):
		return httpx.NewError(http.StatusUnprocessableEntity, "assistant_memory_invalid", "Check the memory",
			"A memory has 1 to 300 characters.")
	}
	return httpx.Internal(err)
}

func (h *conversationRoutes) listMemories(c *httpx.Ctx) error {
	ws, user, err := h.member(c)
	if err != nil {
		return err
	}
	list, err := h.store.ListMemories(c.Context(), ws, user)
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(memoryPage{Memories: list, Limit: maxMemories})
}

func (h *conversationRoutes) addMemory(c *httpx.Ctx) error {
	ws, user, err := h.member(c)
	if err != nil {
		return err
	}
	var body memoryBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	saved, err := h.store.AddMemory(c.Context(), ws, user, body.Content, SourceUser, nil)
	if err != nil {
		return memoryProblem(err)
	}
	return c.Created(saved)
}

func (h *conversationRoutes) updateMemory(c *httpx.Ctx) error {
	ws, user, err := h.member(c)
	if err != nil {
		return err
	}
	memory, err := httpx.ParseID(c.Path("memory_id"), notFound())
	if err != nil {
		return err
	}
	var body memoryBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	saved, err := h.store.UpdateMemory(c.Context(), ws, user, memory, body.Content)
	if err != nil {
		return memoryProblem(err)
	}
	return c.OK(saved)
}

func (h *conversationRoutes) deleteMemory(c *httpx.Ctx) error {
	ws, user, err := h.member(c)
	if err != nil {
		return err
	}
	memory, err := httpx.ParseID(c.Path("memory_id"), notFound())
	if err != nil {
		return err
	}
	if err := h.store.DeleteMemory(c.Context(), ws, user, memory); err != nil {
		return memoryProblem(err)
	}
	return c.NoContent()
}

func (h *conversationRoutes) clearMemories(c *httpx.Ctx) error {
	ws, user, err := h.member(c)
	if err != nil {
		return err
	}
	if err := h.store.ClearMemories(c.Context(), ws, user); err != nil {
		return httpx.Internal(err)
	}
	return c.NoContent()
}

// Preferences are the member's own assistant switches.
type Preferences struct {
	MemoryEnabled bool `json:"memory_enabled"`
}

func (h *conversationRoutes) preferences(c *httpx.Ctx) error {
	ws, user, err := h.member(c)
	if err != nil {
		return err
	}
	on, err := h.store.MemoryEnabled(c.Context(), ws, user)
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(Preferences{MemoryEnabled: on})
}

func (h *conversationRoutes) savePreferences(c *httpx.Ctx) error {
	ws, user, err := h.member(c)
	if err != nil {
		return err
	}
	var body Preferences
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	if err := h.store.SetMemoryEnabled(c.Context(), ws, user, body.MemoryEnabled); err != nil {
		return httpx.Internal(err)
	}
	return c.OK(body)
}
