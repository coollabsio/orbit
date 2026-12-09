package custompages

import (
	"errors"
	"net/http"
	"strings"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

type routes struct {
	auth  *session.Authenticator
	store *Store
}

// Register adds the custom page routes (custom_page_router).
func Register(r *httpx.Router, auth *session.Authenticator, store *Store) {
	h := &routes{auth: auth, store: store}
	r.Handle("GET /api/v1/workspaces/{workspace_id}/custom-pages", h.list)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/custom-pages", h.create)
	r.Handle("PATCH /api/v1/workspaces/{workspace_id}/custom-pages/{page_id}", h.update)
	r.Handle("DELETE /api/v1/workspaces/{workspace_id}/custom-pages/{page_id}", h.delete)
}

// List is the list response (CustomPageList).
type List struct {
	Items []Page `json:"items"`
	// Whether the caller may add, change and remove pages.
	CanManage bool `json:"can_manage"`
	// Which URLs a page may use. origins is empty for callers who cannot manage pages. In the off mode, items is
	// empty.
	Policy PolicyView `json:"policy"`
	// The ids of the pages that the policy does not frame (their origin left the list): the app links to them.
	Blocked []id.ID `json:"blocked"`
}

type createBody struct {
	// 1 to 48 lowercase letters, digits and single hyphens.
	Slug string `json:"slug"`
	// 1 to 60 characters after trimming.
	Name string  `json:"name"`
	Icon *string `json:"icon"`
	// An https URL that the policy allows, not on Orbit's own origin.
	URL        string `json:"url"`
	AdminsOnly bool   `json:"admins_only" default:""`
}

type updateBody struct {
	ExpectedVersion uint64  `json:"expected_version"`
	Slug            *string `json:"slug"`
	Name            *string `json:"name"`
	// Absent: unchanged. null: cleared.
	Icon       httpx.Patch[string] `json:"icon"`
	URL        *string             `json:"url"`
	AdminsOnly *bool               `json:"admins_only"`
}

type mutationQuery struct {
	ExpectedVersion uint64 `json:"expected_version"`
}

func (h *routes) list(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	items, canManage, err := h.store.Pages(c.Context(), workspaceID, actorID)
	if err != nil {
		return problem(err)
	}
	policy, err := h.store.Policy(c.Context())
	if err != nil {
		return problem(err)
	}
	if policy.Mode == ModeOff {
		items = []Page{}
	}
	blocked := []id.ID{}
	for _, page := range items {
		if _, ok := framedOrigin(policy, page.URL, h.store.publicOrigin); !ok {
			blocked = append(blocked, page.ID)
		}
	}
	shown := view(policy)
	if !canManage {
		shown.Origins = []string{}
	}
	return c.OK(List{Items: items, CanManage: canManage, Policy: shown, Blocked: blocked})
}

func (h *routes) create(c *httpx.Ctx) error {
	var body createBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	page := NewPage{AdminsOnly: body.AdminsOnly}
	if page.Slug, err = validSlug(body.Slug); err != nil {
		return err
	}
	if page.Name, err = validName(body.Name); err != nil {
		return err
	}
	if body.Icon != nil {
		icon, err := validIcon(*body.Icon)
		if err != nil {
			return err
		}
		page.Icon = &icon
	}
	if page.URL, err = h.pageURL(c, body.URL); err != nil {
		return err
	}
	created, err := h.store.Create(c.Context(), workspaceID, actorID, page, c.RequestID(), timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.Created(created)
}

func (h *routes) update(c *httpx.Ctx) error {
	var body updateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	pageID, err := httpx.ParseID(c.Path("page_id"), notFound())
	if err != nil {
		return err
	}
	changes := Changes{AdminsOnly: body.AdminsOnly}
	if body.Slug != nil {
		slug, err := validSlug(*body.Slug)
		if err != nil {
			return err
		}
		changes.Slug = &slug
	}
	if body.Name != nil {
		name, err := validName(*body.Name)
		if err != nil {
			return err
		}
		changes.Name = &name
	}
	if body.Icon.Set {
		changes.Icon.Set = true
		if body.Icon.Value != nil {
			icon, err := validIcon(*body.Icon.Value)
			if err != nil {
				return err
			}
			changes.Icon.Value = &icon
		}
	}
	if body.URL != nil {
		url, err := h.pageURL(c, *body.URL)
		if err != nil {
			return err
		}
		changes.URL = &url
	}
	page, err := h.store.Update(c.Context(), workspaceID, pageID, actorID, body.ExpectedVersion, changes,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.OK(page)
}

func (h *routes) delete(c *httpx.Ctx) error {
	var query mutationQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	pageID, err := httpx.ParseID(c.Path("page_id"), notFound())
	if err != nil {
		return err
	}
	if err := h.store.Delete(c.Context(), workspaceID, pageID, actorID, query.ExpectedVersion, c.RequestID(),
		timestamp.Now()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

// scope is the signed-in user (401 first) and the workspace of the path.
func (h *routes) scope(c *httpx.Ctx) (workspaceID, actorID id.ID, err error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return id.ID{}, id.ID{}, err
	}
	workspaceID, err = httpx.ParseID(c.Path("workspace_id"), notFound())
	return workspaceID, s.User.ID, err
}

func validSlug(value string) (string, error) {
	if !IsSlug(value) {
		return "", httpx.Validation("slug")
	}
	return value, nil
}

func validName(value string) (string, error) {
	return httpx.Text(value, 60, 240, "name")
}

func validIcon(value string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", httpx.Validation("icon")
	}
	return httpx.Bounded(value, 64, 256, "icon")
}

// pageURL is an https URL without credentials (HTTPSURL) that the policy allows.
func (h *routes) pageURL(c *httpx.Ctx, value string) (string, error) {
	url, ok := HTTPSURL(value)
	if !ok {
		return "", httpx.Validation("url")
	}
	policy, err := h.store.Policy(c.Context())
	if err != nil {
		return "", problem(err)
	}
	if _, ok := framedOrigin(policy, url, h.store.publicOrigin); !ok {
		detail := "A custom page cannot show Orbit itself."
		switch policy.Mode {
		case ModeOff:
			detail = "Custom pages are off on this server."
		case ModeListed:
			detail = "The URL's origin is not an allowed custom page origin. Ask the server administrator to add it in Admin."
		}
		return "", httpx.NewError(http.StatusUnprocessableEntity, "custom_page_origin_not_allowed",
			"Origin not allowed", detail)
	}
	return url, nil
}

func notFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "custom_page_not_found", "Custom page not found",
		"The requested custom page was not found.")
}

// problem maps a store error to its response (page_problem).
func problem(err error) error {
	var conflict *VersionConflictError
	switch {
	case errors.As(err, &conflict):
		return httpx.VersionConflict(conflict.Current)
	case errors.Is(err, ErrNotFound):
		return notFound()
	case errors.Is(err, ErrForbidden):
		return httpx.NewError(http.StatusForbidden, "workspace_action_forbidden", "Workspace action forbidden",
			"Only workspace owners and administrators may manage custom pages.")
	case errors.Is(err, ErrSlugTaken):
		return httpx.NewError(http.StatusConflict, "custom_page_slug_taken", "Address taken",
			"Another custom page already uses this address.")
	case errors.Is(err, ErrLimit):
		return httpx.NewError(http.StatusConflict, "custom_page_limit", "Too many custom pages",
			"A workspace can have at most 50 custom pages.")
	}
	return httpx.Internal(err)
}
