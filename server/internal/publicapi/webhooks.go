package publicapi

// webhooks.go: outgoing webhooks for personal tokens with webhooks:manage. The handlers
// and checks are the web app's (webhooks.Handlers), so their errors keep its problem codes. The handlers take
// `Call`, not `Ctx`: the token's scope runs before the workspace check, and a foreign workspace is
// webhook_not_found.

import (
	"errors"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
)

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		if h.Webhooks == nil {
			return
		}
		hooks := h.Webhooks
		h.handleCall(r, "GET "+ws+"/webhooks", hooks.List)
		h.handleCall(r, "POST "+ws+"/webhooks", hooks.Create)
		h.handleCall(r, "GET "+ws+"/webhooks/{webhook_id}", hooks.Get)
		h.handleCall(r, "PATCH "+ws+"/webhooks/{webhook_id}", hooks.Update)
		h.handleCall(r, "DELETE "+ws+"/webhooks/{webhook_id}", hooks.Delete)
		h.handleCall(r, "POST "+ws+"/webhooks/{webhook_id}/rotate-secret", hooks.RotateSecret)
		h.handleCall(r, "GET "+ws+"/webhooks/{webhook_id}/deliveries", hooks.ListDeliveries)
		h.handleCall(r, "POST "+ws+"/webhooks/{webhook_id}/deliveries/{delivery_id}/retry", hooks.RetryDelivery)
	})
}

// handleCall registers a route behind the bearer authentication only: the handler runs its own `Call` checks.
func (h *routes) handleCall(r *httpx.Router, pattern string, fn func(c *httpx.Ctx, p *apitokens.Principal) error) {
	r.Handle(pattern, func(c *httpx.Ctx) error {
		p, err := h.authenticate(c)
		if err != nil {
			return err
		}
		err = fn(c, p)
		// The body extractor's errors name the path the nested workspace router sees.
		var problem *httpx.Error
		if errors.As(err, &problem) && problem.Instance == "" &&
			(problem.Code == "invalid_request" || problem.Code == "request_too_large") {
			problem.Instance = nestedPath(c.R.URL.Path)
		}
		return err
	})
}
