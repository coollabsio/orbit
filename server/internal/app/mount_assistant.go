package app

import (
	"context"
	"sync"

	"github.com/coollabsio/orbit/server/internal/assistant"
	"github.com/coollabsio/orbit/server/internal/assistant/model"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/live/cluster"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// assistantChats is the assistant in chat of each mounted database (tests mount several in one process).
var assistantChats sync.Map

// askAssistant answers a chat message that asks Orbit, beside the send: the route never waits for the model.
func askAssistant(database *db.Database, workspaceID id.ID, message *chat.MessageRecord, orbitDm bool) {
	answers, ok := assistantChats.Load(database)
	if !ok {
		return
	}
	asked := *message
	go answers.(*assistant.Chat).Asked(context.Background(), workspaceID, &asked, orbitDm)
}

// The assistant: its settings, its conversations, the files members give it, the runner that runs them with the tools of /mcp, and
// the assistant in chat (a member asks Orbit with a mention or in their DM with it). Live chunks
// reach the other servers over the cluster (kind assistant); the sweeper marks runs of stopped servers interrupted
// and expires approvals that waited a day.
func init() {
	register(func(m *Mount) error {
		settings := assistant.NewSettings(m.DB, m.Config.AppKey)
		assistant.RegisterSettings(m.Router, m.Auth, settings)
		member := cluster.Of(m.DB)
		hub := assistant.NewHub(member)
		member.Subscribe(hub.Subscriber())
		runner := assistant.NewRunner(assistant.NewStore(m.DB), settings, MCPTools(m).Toolbox(), hub, model.Open,
			member.Server())
		files := assistant.NewFiles(m.DB, m.Uploads, settings)
		runner.WithFiles(files)
		assistant.RegisterConversations(m.Router, m.Auth, runner)
		assistant.RegisterFiles(m.Router, m.Auth, files)
		answers := assistant.NewChat(runner, chat.NewStore(m.DB))
		assistant.RegisterChat(m.Router, m.Auth, answers)
		assistantChats.Store(m.DB, answers)
		chat.AssistantAsked = askAssistant
		// On Postgres the sweeper first waits to hear the other servers, so it never takes their runs for dead.
		wait := assistant.SweepWait(m.DB.Backend() == db.Postgres)
		m.Service("assistant sweeper", func(ctx context.Context) error { return runner.Sweep(ctx, wait) })
		m.OnShutdown("assistant runs", runner.Shutdown)
		return nil
	})
}
