package app

import "github.com/coollabsio/orbit/server/internal/teamspaces"

func init() {
	register(func(m *Mount) error {
		teamspaces.Register(m.Router, m.Auth, teamspaces.NewStore(m.DB))
		return nil
	})
}
