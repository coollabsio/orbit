package app

import "github.com/coollabsio/orbit/server/internal/workspacestorage"

func init() {
	register(func(m *Mount) error {
		workspacestorage.Register(m.Router, m.Auth, workspacestorage.NewStore(m.DB, m.Uploads),
			workspacestorage.Services{Applied: m.ObjectStorage, Blobs: m.BlobStore, Environment: &m.Config.Instance,
				AppKey: m.Config.AppKey})
		return nil
	})
}
