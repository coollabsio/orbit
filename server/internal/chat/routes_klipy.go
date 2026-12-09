package chat

// routes_klipy.go: GIFs and stickers from KLIPY for the composer. The server holds the API key and searches; the
// browser shows the images from KLIPY's CDN.

import (
	"log/slog"
	"net/http"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/klipy"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
)

const (
	// klipyMaxQueryChars is the characters of a search.
	klipyMaxQueryChars = 100
	// klipyMaxPage is the last page that can be read.
	klipyMaxPage = 50
)

func init() {
	extraRoutes = append(extraRoutes, func(r *httpx.Router, h *routes) {
		r.Handle("GET /api/v1/workspaces/{workspace_id}/chat/klipy", h.klipyStatus)
		r.Handle("GET /api/v1/workspaces/{workspace_id}/chat/klipy/{catalog}", h.klipyBrowse)
	})
}

// chatKlipyStatus is ChatKlipyStatus.
type chatKlipyStatus struct {
	// A KLIPY API key is set: the composer can offer GIFs and stickers.
	Enabled bool `json:"enabled"`
}

// klipyQuery is ChatKlipyQuery.
type klipyQuery struct {
	// Search words, at most 100 characters; blank or absent lists what is trending.
	Q *string `json:"q"`
	// 1–50; default 1.
	Page *uint32 `json:"page"`
}

// klipyStatus is whether the composer can offer GIFs and stickers from KLIPY.
func (h *routes) klipyStatus(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	if err := h.store.RequireMember(c.Context(), k.workspaceID, k.actorID); err != nil {
		return problem(err)
	}
	key, err := h.klipyAPIKey(c)
	if err != nil {
		return err
	}
	return c.OK(chatKlipyStatus{Enabled: key != ""})
}

// klipyBrowse is trending GIFs or stickers (catalog is gifs or stickers), or search results for q. 404
// klipy_not_configured without a KLIPY API key, 502 klipy_unavailable when KLIPY does not answer.
func (h *routes) klipyBrowse(c *httpx.Ctx) error {
	var query klipyQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	if err := h.store.RequireMember(c.Context(), k.workspaceID, k.actorID); err != nil {
		return problem(err)
	}
	catalog, ok := klipy.ParseCatalog(c.R.PathValue("catalog"))
	if !ok {
		return problem(ErrNotFound)
	}
	q := ""
	if query.Q != nil {
		q = trimSpace(*query.Q)
	}
	if utf8.RuneCountInString(q) > klipyMaxQueryChars {
		return problem(invalid("q"))
	}
	page := uint32(1)
	if query.Page != nil {
		page = min(max(*query.Page, 1), klipyMaxPage)
	}
	key, err := h.klipyAPIKey(c)
	if err != nil {
		return err
	}
	if key == "" {
		return httpx.NewError(http.StatusNotFound, "klipy_not_configured", "GIFs are not set up",
			"The installation admin has not set a KLIPY API key.")
	}
	result, err := h.services.Klipy.Browse(c.Context(), key, catalog, q, page)
	if err != nil {
		// The error never names the URL, which holds the key.
		slog.Warn("KLIPY search", "error", err.Error())
		return httpx.NewError(http.StatusBadGateway, "klipy_unavailable", "KLIPY is unavailable",
			"KLIPY did not answer. Try again in a moment.")
	}
	return c.OK(result)
}

// klipyAPIKey is the KLIPY API key, decrypted; empty when none is set or the server has no app key to read it.
func (h *routes) klipyAPIKey(c *httpx.Ctx) (string, error) {
	sealed, err := instance.NewStore(h.store.db).KlipyAPIKey(c.Context())
	if err != nil {
		return "", httpx.Internal(err)
	}
	if sealed == nil || h.services.AppKey == nil {
		return "", nil
	}
	key, err := secretbox.DecryptSecret(h.services.AppKey, sealed)
	if err != nil {
		slog.Warn("the saved KLIPY API key cannot be decrypted with the app key")
		return "", nil
	}
	return key, nil
}
