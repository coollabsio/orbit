package app

import (
	"github.com/coollabsio/orbit/server/internal/backupitems"
	"github.com/coollabsio/orbit/server/internal/identity"
)

func init() {
	register(func(m *Mount) error {
		backupitems.Register(m.Router, m.Auth, identity.NewStore(m.DB), m.Backups,
			backupitems.NewStore(m.DB, m.Uploads))
		return nil
	})
}
