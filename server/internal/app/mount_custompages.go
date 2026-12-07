package app

import "github.com/coollabsio/orbit/server/internal/custompages"

func init() {
	register(func(m *Mount) error {
		store := custompages.NewStore(m.DB, m.Config.Instance.FramePolicy, m.Config.HTTP.PublicOrigin)
		custompages.Register(m.Router, m.Auth, store)
		if m.Assets != nil {
			m.Assets.FrameSources = store.FrameSources(m.Auth)
		}
		return nil
	})
}
