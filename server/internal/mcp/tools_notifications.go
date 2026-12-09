package mcp

// The token user's inbox.

import (
	"context"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

type listNotificationsArgs struct {
	Unread bool    `json:"unread" default:""`
	Cursor *string `json:"cursor"`
	Limit  *uint   `json:"limit"`
}

type notificationArgs struct {
	NotificationID string `json:"notification_id"`
}

func init() {
	register("list_notifications", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a listNotificationsArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		p, err := api.Notifications(ctx, a.Unread, a.Cursor, limit(a.Limit))
		if err != nil {
			return nil, err
		}
		return page(p), nil
	})
	register("mark_notification_read", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a notificationArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		notificationID, err := id1(a.NotificationID)
		if err != nil {
			return nil, err
		}
		return api.MarkNotificationRead(ctx, notificationID)
	})
	register("mark_all_notifications_read", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var empty struct{}
		if err := decode(args, &empty); err != nil {
			return nil, err
		}
		updated, err := api.MarkNotificationsRead(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]uint64{"updated": updated}, nil
	})
}
