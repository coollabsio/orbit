package app

import (
	"fmt"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/push"
)

// Push notifications (D6): the push routes, the chat hook, the push relay and FCM senders and the inbox loop.
func init() {
	register(func(m *Mount) error {
		service := push.Of(m.DB)
		service.SetOrigin(m.Config.HTTP.PublicOrigin)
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
		m.Service("push inbox", service.RunInboxService)
		return nil
	})
}
