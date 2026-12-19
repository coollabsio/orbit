package assistant

import (
	"errors"
	"net/http"
	"time"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// registerAutomations adds the member's automations (spec §8, §10): Account settings → Assistant → Automations.
func registerAutomations(r *httpx.Router, h *conversationRoutes) {
	const base = "/api/v1/workspaces/{workspace_id}/assistant/automations"
	r.Handle("GET "+base, h.listAutomations)
	r.Handle("POST "+base, h.createAutomation)
	r.Handle("PATCH "+base+"/{automation_id}", h.updateAutomation)
	r.Handle("DELETE "+base+"/{automation_id}", h.deleteAutomation)
	r.Handle("GET "+base+"/{automation_id}/runs", h.automationRuns)
	r.Handle("POST "+base+"/{automation_id}/run", h.runAutomation)
}

type automationPage struct {
	Automations []Automation `json:"automations"`
	// Limit is how many automations a member keeps.
	Limit int `json:"limit"`
}

type automationRunPage struct {
	Runs []AutomationRun `json:"runs"`
}

func automationProblem(err error) error {
	var invalid *InvalidAutomationError
	switch {
	case errors.Is(err, ErrNotFound):
		return notFound()
	case errors.Is(err, ErrAutomationLimit):
		return httpx.NewError(http.StatusConflict, "assistant_automation_limit", "Too many automations",
			"You keep 20 automations. Delete one first.")
	case errors.As(err, &invalid):
		return httpx.NewError(http.StatusUnprocessableEntity, "assistant_automation_invalid", "Check the automation",
			invalid.Message)
	}
	return httpx.Internal(err)
}

func (h *conversationRoutes) automationID(c *httpx.Ctx) (id.ID, error) {
	return httpx.ParseID(c.Path("automation_id"), notFound())
}

func (h *conversationRoutes) listAutomations(c *httpx.Ctx) error {
	ws, user, err := h.member(c)
	if err != nil {
		return err
	}
	list, err := h.store.ListAutomations(c.Context(), ws, user)
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(automationPage{Automations: list, Limit: maxAutomations})
}

func (h *conversationRoutes) createAutomation(c *httpx.Ctx) error {
	ws, user, err := h.member(c)
	if err != nil {
		return err
	}
	var body AutomationInput
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	created, err := h.store.CreateAutomation(c.Context(), ws, user, body, time.Now())
	if err != nil {
		return automationProblem(err)
	}
	return c.Created(created)
}

func (h *conversationRoutes) updateAutomation(c *httpx.Ctx) error {
	ws, user, err := h.member(c)
	if err != nil {
		return err
	}
	automation, err := h.automationID(c)
	if err != nil {
		return err
	}
	var body AutomationInput
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	saved, err := h.store.UpdateAutomation(c.Context(), ws, user, automation, body, time.Now())
	if err != nil {
		return automationProblem(err)
	}
	return c.OK(saved)
}

func (h *conversationRoutes) deleteAutomation(c *httpx.Ctx) error {
	ws, user, err := h.member(c)
	if err != nil {
		return err
	}
	automation, err := h.automationID(c)
	if err != nil {
		return err
	}
	if err := h.store.DeleteAutomation(c.Context(), ws, user, automation); err != nil {
		return automationProblem(err)
	}
	return c.NoContent()
}

func (h *conversationRoutes) automationRuns(c *httpx.Ctx) error {
	ws, user, err := h.member(c)
	if err != nil {
		return err
	}
	automation, err := h.automationID(c)
	if err != nil {
		return err
	}
	runs, err := h.store.AutomationRuns(c.Context(), ws, user, automation)
	if err != nil {
		return automationProblem(err)
	}
	return c.OK(automationRunPage{Runs: runs})
}

type automationStarted struct {
	// ConversationID is the conversation of the run.
	ConversationID id.ID `json:"conversation_id"`
}

// runAutomation starts a run of the automation now (Run now); its schedule does not move.
func (h *conversationRoutes) runAutomation(c *httpx.Ctx) error {
	ws, user, err := h.member(c)
	if err != nil {
		return err
	}
	automation, err := h.automationID(c)
	if err != nil {
		return err
	}
	conv, err := h.runner.RunAutomation(c.Context(), ws, user, automation)
	if err != nil {
		return runError(err)
	}
	return c.Created(automationStarted{ConversationID: conv})
}
