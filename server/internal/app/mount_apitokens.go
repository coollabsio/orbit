package app

import "github.com/coollabsio/orbit/server/internal/apitokens"

func init() {
	register(func(m *Mount) error {
		apitokens.Register(m.Router, m.Auth, apitokens.NewStore(m.DB))
		return nil
	})
}
