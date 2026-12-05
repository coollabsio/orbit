package app

import "github.com/coollabsio/orbit/server/internal/views"

func init() {
	register(func(m *Mount) error {
		views.Register(m.Router, m.Auth, views.NewStore(m.DB))
		return nil
	})
}
