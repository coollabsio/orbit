package tasks

// Owner: CORE-SUBREL. The routes that list, create and delete task relations.

import (
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// taskRelationBody is TaskRelationBody. task_id is a string: one that does not parse is a 404.
type taskRelationBody struct {
	Type   NewTaskRelationType `json:"type"`
	TaskID string              `json:"task_id"`
}

func (h *routes) listTaskRelations(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	taskID, err := ParseID(c.Path("task_id"))
	if err != nil {
		return err
	}
	relations, err := h.store.TaskRelations(c.Context(), workspaceID, taskID, actorID)
	if err != nil {
		return Problem(err)
	}
	return c.OK(relations)
}

func (h *routes) createTaskRelation(c *httpx.Ctx) error {
	var body taskRelationBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	taskID, err := ParseID(c.Path("task_id"))
	if err != nil {
		return err
	}
	otherID, err := ParseID(body.TaskID)
	if err != nil {
		return err
	}
	record, err := h.store.AddTaskRelation(c.Context(), workspaceID, taskID, actorID, body.Type, otherID,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.Created(record)
}

func (h *routes) deleteTaskRelation(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	taskID, err := ParseID(c.Path("task_id"))
	if err != nil {
		return err
	}
	relationID, err := ParseID(c.Path("relation_id"))
	if err != nil {
		return err
	}
	if err := h.store.RemoveTaskRelation(c.Context(), workspaceID, taskID, relationID, actorID, c.RequestID(),
		timestamp.Now()); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}
