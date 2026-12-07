package app

import (
	"context"
	"sync"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/search"
)

// searchServices holds one search service per Mount, so the session routes, the public API and MCP share
// its typo vocabularies.
var searchServices sync.Map

// SearchService is the server's one ⌘K search.
func SearchService(m *Mount) *search.Service {
	build, _ := searchServices.LoadOrStore(m, sync.OnceValue(func() *search.Service {
		var mail *mailstore.Store
		if transport, err := MailTransport(m); err == nil {
			mail = transport.Mail
		}
		return search.NewService(m.DB, chat.NewStore(m.DB).WithUploads(m.Uploads), mail)
	}))
	return build.(func() *search.Service)()
}

// ⌘K: the search over everything, recent items, and the job that indexes items written before the unified
// search indexes existed (migration 20261202205014), a batch per transaction, until every source is done.
func init() {
	register(func(m *Mount) error {
		search.Register(m.Router, m.Auth, SearchService(m))
		return m.Job(maintenanceKind(searchIndexFill), func(ctx context.Context, _ jobs.JobContext) error {
			if err := search.FillAll(ctx, m.DB); err != nil {
				return jobs.Retryable("filling the search indexes failed: " + err.Error())
			}
			return nil
		})
	})
}
