package publicapi

import (
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// the token user's inbox.

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "GET "+ws+"/notifications", h.notifications)
		h.handle(r, "POST "+ws+"/notifications/read-all", h.readAllNotifications)
		h.handle(r, "POST "+ws+"/notifications/{notification_id}/read", h.readNotification)
	})
}

type notificationQuery struct {
	Unread bool    `json:"unread" default:""`
	Cursor *string `json:"cursor"`
	Limit  *uint64 `json:"limit"`
}

type readAllOut struct {
	Updated uint64 `json:"updated"`
}

func (h *routes) notifications(c *httpx.Ctx, p *apitokens.Principal) error {
	var query notificationQuery
	if err := h.query(c, p, apitokens.TasksRead, &query); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	page, err := api.Notifications(c.Context(), query.Unread, query.Cursor, limitOf(query.Limit))
	if err != nil {
		return err
	}
	return c.OK(List[tokenapi.NotificationView]{Items: page.Items, NextCursor: page.NextCursor})
}

func (h *routes) readNotification(c *httpx.Ctx, p *apitokens.Principal) error {
	notificationID, err := pathID(c, "notification_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	view, err := api.MarkNotificationRead(c.Context(), notificationID)
	if err != nil {
		return err
	}
	return c.OK(view)
}

func (h *routes) readAllNotifications(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	updated, err := api.MarkNotificationsRead(c.Context())
	if err != nil {
		return err
	}
	return c.OK(readAllOut{Updated: updated})
}
