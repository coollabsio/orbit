package app

import (
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/webhooks"
)

// Outgoing webhooks (D8b): the routes, the capture of task events in audit.Record, and the webhook.deliver job.
func init() {
	register(func(m *Mount) error {
		development := m.Config.Environment == config.EnvironmentDevelopment
		appKey := (*[32]byte)(m.Config.AppKey)
		webhooks.Register(m.Router, webhooks.NewHandlers(m.DB, m.Auth, appKey, development))
		hooks.CaptureAgentEvent = webhooks.CaptureAgentEvent
		hooks.CaptureTaskEvent = webhooks.Capture(m.DB.Backend())
		return m.Job(webhooks.JobKind(), webhooks.NewDeliverer(m.DB, appKey, development).Deliver)
	})
}
