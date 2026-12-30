package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/push"
)

// Push notifications (D6): the push routes, the chat hooks (messages, held notices and call rings), the push relay
// and FCM senders and the inbox loop.
func init() {
	register(func(m *Mount) error {
		service := push.Of(m.DB)
		service.SetOrigin(m.Config.HTTP.PublicOrigin)
		if m.Config.AppKey != nil {
			service.SetCallDecline(m.Config.HTTP.PublicOrigin, [32]byte(*m.Config.AppKey))
		}
		if m.Config.PushRelayURL != "" {
			service.SetApnsSender(push.NewRelayClient(m.Config.PushRelayURL))
		}
		if m.Config.FCM != nil {
			client, err := push.NewFcmClient(m.Config.FCM)
			if err != nil {
				return fmt.Errorf("push: %w", err)
			}
			service.SetFcmSender(client)
		}
		push.Register(m.Router, m.Auth, service)
		chat.PushChatMessage = func(database *db.Database, message *chat.MessageRecord) {
			push.Of(database).ChatMessage(message)
		}
		push.HookCalls()
		chat.PushHeld = func(database *db.Database, userID, sessionID id.ID, events []json.RawMessage) {
			go func() {
				if err := push.Of(database).Held(context.Background(), userID, sessionID, events); err != nil {
					slog.Warn("held push", "error", err.Error())
				}
			}()
		}
		m.Service("push inbox", service.RunInboxService)
		return nil
	})
}
