package app

import (
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/publicapi"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
	"github.com/coollabsio/orbit/server/internal/webhooks"
	"github.com/coollabsio/orbit/server/internal/workspaceexport"
)

// The public REST API at /api/public/v1 (D8a).
func init() {
	register(func(m *Mount) error {
		development := m.Config.Environment == config.EnvironmentDevelopment
		version := ""
		if m.Backups != nil {
			version = m.Backups.AppVersion()
		}
		publicapi.Register(m.Router, publicapi.Deps{
			Tokens: apitokens.NewStore(m.DB),
			API:    withPublicMail(m, tokenapi.New(m.DB, m.Config.HTTP.PublicOrigin).WithUploads(m.Uploads).WithSearch(SearchService(m))),
			Exports: workspaceexport.NewService(m.DB, m.BlobStore, m.ObjectStorage.Storage(), m.Config.Data.Backups,
				m.Config.HTTP.PublicOrigin, version),
			Webhooks: webhooks.NewHandlers(m.DB, m.Auth, (*[32]byte)(m.Config.AppKey), development),
		})
		return nil
	})
}
