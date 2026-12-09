package tasks

// Owner: SOCIAL (comments, notifications, time entries; the views routes live in package views).

import (
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func (h *routes) registerSocial(r *httpx.Router) {
	r.Handle("GET /api/v1/workspaces/{workspace_id}/tasks/{task_id}/time-entries", h.listTimeEntries)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/tasks/{task_id}/time-entries", h.createTimeEntry)
	r.Handle("PATCH /api/v1/workspaces/{workspace_id}/time-entries/{entry_id}", h.updateTimeEntry)
	r.Handle("DELETE /api/v1/workspaces/{workspace_id}/time-entries/{entry_id}", h.deleteTimeEntry)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/tasks/{task_id}/comments", h.listComments)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/tasks/{task_id}/comments", h.createComment)
	r.Handle("PATCH /api/v1/workspaces/{workspace_id}/tasks/{task_id}/comments/{comment_id}", h.updateComment)
	r.Handle("DELETE /api/v1/workspaces/{workspace_id}/tasks/{task_id}/comments/{comment_id}", h.deleteComment)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/notifications", h.listNotifications)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/notifications/read-all", h.readAllNotifications)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/notifications/{notification_id}/read", h.readNotification)
}

type timeEntryBody struct {
	// Whole minutes, 1 to 1440.
	Minutes uint32 `json:"minutes"`
	// The day of the work, YYYY-MM-DD; today in the person's timezone by default.
	WorkedOn *string `json:"worked_on"`
	Note     string  `json:"note" default:""`
	Billable bool    `json:"billable" default:""`
	// The member who did the work; the caller by default.
	UserID *string `json:"user_id"`
}

type timeEntryUpdateBody struct {
	Minutes         *uint32 `json:"minutes"`
	WorkedOn        *string `json:"worked_on"`
	Note            *string `json:"note"`
	Billable        *bool   `json:"billable"`
	UserID          *string `json:"user_id"`
	ExpectedVersion *uint64 `json:"expected_version"`
}

type commentBody struct {
	// Markdown; send body_json instead for rich text (exactly one of the two).
	Body     *string      `json:"body"`
	BodyJSON *blocksField `json:"body_json"`
	ParentID *string      `json:"parent_id"`
	// With a markdown body: the members to notify.
	MentionedUserIDs []string `json:"mentioned_user_ids" default:""`
	// Also log the caller's time on the task (/spend), in the same write.
	Time *commentTimeBody `json:"time"`
}

// commentTimeBody is CommentTimeBody. DecodeJSON checks only top-level required fields: decoded() rejects a
// missing or null minutes.
type commentTimeBody struct {
	Minutes  *uint32 `json:"minutes"`
	WorkedOn *string `json:"worked_on"`
}

type commentUpdateBody struct {
	Body            *string      `json:"body"`
	BodyJSON        *blocksField `json:"body_json"`
	ExpectedVersion uint64       `json:"expected_version"`
}

type notificationQuery struct {
	Unread bool    `json:"unread" default:""`
	Cursor *string `json:"cursor"`
	Limit  uint64  `json:"limit" default:""`
}

type readAllResponse struct {
	Updated uint64 `json:"updated"`
}

func (h *routes) listTimeEntries(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	taskID, err := ParseID(c.Path("task_id"))
	if err != nil {
		return err
	}
	entries, err := h.store.TimeEntries(c.Context(), workspaceID, taskID, actorID)
	if err != nil {
		return Problem(err)
	}
	return c.OK(entries)
}

func (h *routes) createTimeEntry(c *httpx.Ctx) error {
	var body timeEntryBody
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
	userID, err := optionalID(body.UserID)
	if err != nil {
		return err
	}
	record, err := h.store.CreateTimeEntry(c.Context(), workspaceID, taskID, actorID, NewTimeEntry{UserID: userID,
		Minutes: body.Minutes, WorkedOn: body.WorkedOn, Note: body.Note, Billable: body.Billable},
		c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.Created(record)
}

func (h *routes) updateTimeEntry(c *httpx.Ctx) error {
	var body timeEntryUpdateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	entryID, err := ParseID(c.Path("entry_id"))
	if err != nil {
		return err
	}
	userID, err := optionalID(body.UserID)
	if err != nil {
		return err
	}
	record, err := h.store.UpdateTimeEntry(c.Context(), workspaceID, entryID, actorID, TimeEntryChanges{
		UserID: userID, Minutes: body.Minutes, WorkedOn: body.WorkedOn, Note: body.Note, Billable: body.Billable},
		body.ExpectedVersion, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(record)
}

func (h *routes) deleteTimeEntry(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	entryID, err := ParseID(c.Path("entry_id"))
	if err != nil {
		return err
	}
	if err := h.store.DeleteTimeEntry(c.Context(), workspaceID, entryID, actorID, c.RequestID(), timestamp.Now()); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}

func (h *routes) listComments(c *httpx.Ctx) error {
	page := newPageQuery()
	if err := c.DecodeQuery(&page); err != nil {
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
	comments, err := h.store.Comments(c.Context(), workspaceID, taskID, actorID, page.Cursor, page.limit())
	if err != nil {
		return Problem(err)
	}
	return c.OK(comments)
}

func (h *routes) createComment(c *httpx.Ctx) error {
	var body commentBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	if body.Time != nil && body.Time.Minutes == nil {
		return invalidBody()
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	taskID, err := ParseID(c.Path("task_id"))
	if err != nil {
		return err
	}
	parentID, err := optionalID(body.ParentID)
	if err != nil {
		return err
	}
	mentioned, err := parseIDs(body.MentionedUserIDs)
	if err != nil {
		return err
	}
	content, err := commentContentOf(body.Body, body.BodyJSON, mentioned)
	if err != nil {
		return err
	}
	var record CommentRecord
	if body.Time != nil {
		record, _, err = h.store.CreateCommentWithTime(c.Context(), workspaceID, taskID, actorID, parentID, content,
			*body.Time.Minutes, body.Time.WorkedOn, c.RequestID(), timestamp.Now())
	} else {
		record, err = h.store.CreateComment(c.Context(), workspaceID, taskID, actorID, parentID, content,
			c.RequestID(), timestamp.Now())
	}
	if err != nil {
		return Problem(err)
	}
	return c.Created(record)
}

func (h *routes) updateComment(c *httpx.Ctx) error {
	var body commentUpdateBody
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
	commentID, err := ParseID(c.Path("comment_id"))
	if err != nil {
		return err
	}
	content, err := commentContentOf(body.Body, body.BodyJSON, nil)
	if err != nil {
		return err
	}
	record, err := h.store.UpdateComment(c.Context(), workspaceID, taskID, commentID, actorID, content,
		body.ExpectedVersion, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(record)
}

func (h *routes) deleteComment(c *httpx.Ctx) error {
	var query mutationQuery
	if err := c.DecodeQuery(&query); err != nil {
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
	commentID, err := ParseID(c.Path("comment_id"))
	if err != nil {
		return err
	}
	if err := h.store.DeleteComment(c.Context(), workspaceID, taskID, commentID, actorID, query.ExpectedVersion,
		c.RequestID(), timestamp.Now()); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}

// commentContentOf checks that exactly one of a markdown body (not blank) and body_json.
func commentContentOf(body *string, blocks *blocksField, mentioned []id.ID) (CommentContent, error) {
	switch {
	case body != nil && blocks == nil:
		text, err := message(*body, 100_000, 100_000, "body")
		if err != nil {
			return CommentContent{}, err
		}
		return MarkdownContent(text, mentioned), nil
	case body == nil && blocks != nil:
		if blocksTooLarge(*blocks) {
			return CommentContent{}, httpx.Validation("body_json")
		}
		return BlocksContent(*blocks), nil
	}
	return CommentContent{}, httpx.Validation("body")
}

func (h *routes) listNotifications(c *httpx.Ctx) error {
	query := notificationQuery{Limit: 50}
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	limit := pageQuery{Limit: query.Limit}.limit()
	page, err := h.store.Notifications(c.Context(), workspaceID, actorID, query.Unread, query.Cursor, limit)
	if err != nil {
		return Problem(err)
	}
	return c.OK(page)
}

func (h *routes) readNotification(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	notificationID, err := ParseID(c.Path("notification_id"))
	if err != nil {
		return err
	}
	notification, err := h.store.MarkNotificationRead(c.Context(), workspaceID, actorID, notificationID, timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(notification)
}

func (h *routes) readAllNotifications(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	updated, err := h.store.MarkNotificationsRead(c.Context(), workspaceID, actorID, timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(readAllResponse{Updated: updated})
}
