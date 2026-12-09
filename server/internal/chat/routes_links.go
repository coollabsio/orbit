package chat

// routes_links.go: previews of the URLs in messages, and outside images through Orbit.

import (
	"log/slog"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/linkpreview"
)

func init() {
	extraRoutes = append(extraRoutes, func(r *httpx.Router, h *routes) {
		r.Handle("GET /api/v1/workspaces/{workspace_id}/chat/link-preview", h.linkPreview)
		r.Handle("GET /api/v1/image", h.contentImage)
	})
}

type linkPreviewQuery struct {
	// An absolute http(s) URL.
	URL string `json:"url"`
}

type chatLinkPreview struct {
	// null: the URL has nothing to show, or the server may not or cannot read it.
	Preview *linkpreview.Preview `json:"preview"`
}

// linkPreview is what the URL of a message shows as a card. The server reads the page; the answer is kept for a
// while.
func (h *routes) linkPreview(c *httpx.Ctx) error {
	var query linkPreviewQuery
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
	return c.OK(chatLinkPreview{Preview: h.services.LinkPreviews.Preview(c.Context(), query.URL)})
}

type contentImageQuery struct {
	// An absolute http(s) image URL on another server.
	U string `json:"u"`
}

// contentImage is an image on another server, for a signed-in user: the images of messages, comments, pages and
// link cards load through Orbit, so the other server sees Orbit's address, not the reader's, and gets no cookie
// and no Referer. Nothing is stored.
func (h *routes) contentImage(c *httpx.Ctx) error {
	var query contentImageQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	s, err := h.auth.Require(c)
	if err != nil {
		return err
	}
	// One answer for every failure: a 404 for a private target would tell a user which host names resolve
	// inside Orbit's network.
	image, err := h.services.ImageProxy.FetchFor(c.Context(), s.User.ID, query.U)
	if err != nil {
		slog.Debug("content image proxy", "error", err.Error())
		return httpx.NewError(http.StatusBadGateway, "image_unavailable", "Image unavailable",
			"The image could not be loaded.")
	}
	header := c.W.Header()
	header.Set("Content-Type", image.ContentType)
	header.Set("Content-Disposition", "inline")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	// The browser keeps the image for a day, so the other server sees fewer of the reads.
	header.Set("Cache-Control", "private, max-age=86400")
	c.W.WriteHeader(http.StatusOK)
	_, _ = c.W.Write(image.Bytes)
	return nil
}
