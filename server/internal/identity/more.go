package identity

import (
	"errors"
	"io/fs"
	"net"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

func marshal(v any) ([]byte, error) { return jsonx.Marshal(v) }

func isIP(host string) bool { return net.ParseIP(host) != nil }

func isNotFound(err error) bool { return errors.Is(err, fs.ErrNotExist) }

// registerMore adds the routes of the other auth files.
func (h *routes) registerMore(r *httpx.Router) {
	r.Handle("PUT /api/v1/auth/avatar", h.uploadAvatar)
	r.Handle("DELETE /api/v1/auth/avatar", h.removeAvatar)
	r.Handle("GET /api/v1/users/{user_id}/avatar", h.userAvatar)
	h.registerPasskeys(r)
	h.registerProviders(r)
	h.registerAccount(r)
}
