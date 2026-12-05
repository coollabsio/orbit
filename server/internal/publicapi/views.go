package publicapi

import (
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskfilter"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
	viewstore "github.com/coollabsio/orbit/server/internal/views"
)

// saved task views and the token user's favorites.

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "GET "+ws+"/views", h.savedViews)
		h.handle(r, "POST "+ws+"/views", h.createSavedView)
		h.handle(r, "GET "+ws+"/views/{view_id}", h.savedView)
		h.handle(r, "PATCH "+ws+"/views/{view_id}", h.updateSavedView)
		h.handle(r, "DELETE "+ws+"/views/{view_id}", h.deleteSavedView)
		h.handle(r, "PUT "+ws+"/views/{view_id}/favorite", h.favoriteView)
		h.handle(r, "DELETE "+ws+"/views/{view_id}/favorite", h.unfavoriteView)
		h.handle(r, "PUT "+ws+"/view-favorites/order", h.reorderViewFavorites)
	})
}

// viewOut is a saved view without its workspace (ViewOut).
type viewOut struct {
	ID                  id.ID                 `json:"id"`
	Owner               tokenapi.MemberView   `json:"owner"`
	Name                string                `json:"name"`
	Description         string                `json:"description"`
	Icon                *string               `json:"icon"`
	Color               *string               `json:"color"`
	Visibility          viewstore.Visibility  `json:"visibility"`
	State               *taskfilter.ViewState `json:"state"`
	StateError          *string               `json:"state_error"`
	Version             int64                 `json:"version"`
	IsFavorite          bool                  `json:"is_favorite"`
	FavoritePosition    *int64                `json:"favorite_position"`
	CanEdit             bool                  `json:"can_edit"`
	CanChangeVisibility bool                  `json:"can_change_visibility"`
	CreatedAt           timestamp.Millis      `json:"created_at"`
	UpdatedAt           timestamp.Millis      `json:"updated_at"`
}

func toViewOut(view viewstore.SavedViewRecord) viewOut {
	return viewOut{ID: view.ID, Owner: tokenapi.MemberView{UserID: view.Owner.UserID,
		DisplayName: view.Owner.DisplayName}, Name: view.Name, Description: view.Description, Icon: view.Icon,
		Color: view.Color, Visibility: view.Visibility, State: view.State, StateError: view.StateError,
		Version: view.Version, IsFavorite: view.IsFavorite, FavoritePosition: view.FavoritePosition,
		CanEdit: view.CanEdit, CanChangeVisibility: view.CanChangeVisibility, CreatedAt: view.CreatedAt,
		UpdatedAt: view.UpdatedAt}
}

type createViewBody struct {
	Name        string               `json:"name"`
	Description string               `json:"description" default:""`
	Icon        *string              `json:"icon"`
	Color       *string              `json:"color"`
	Visibility  viewstore.Visibility `json:"visibility"`
	State       taskfilter.ViewState `json:"state"`
}

type updateViewBody struct {
	ExpectedVersion int64                 `json:"expected_version"`
	Name            *string               `json:"name"`
	Description     *string               `json:"description"`
	Icon            httpx.Patch[string]   `json:"icon"`
	Color           httpx.Patch[string]   `json:"color"`
	Visibility      *viewstore.Visibility `json:"visibility"`
	State           *taskfilter.ViewState `json:"state"`
}

type favoritesOrderBody struct {
	ViewIDs []id.ID `json:"view_ids"`
}

func (h *routes) savedViews(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	saved, err := api.SavedViews(c.Context())
	if err != nil {
		return err
	}
	items := make([]viewOut, 0, len(saved))
	for _, view := range saved {
		items = append(items, toViewOut(view))
	}
	return c.OK(List[viewOut]{Items: items})
}

func (h *routes) createSavedView(c *httpx.Ctx, p *apitokens.Principal) error {
	var body createViewBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	view, err := api.CreateView(c.Context(), viewstore.ViewCreate{Name: body.Name, Description: body.Description,
		Icon: body.Icon, Color: body.Color, Visibility: body.Visibility, State: body.State})
	if err != nil {
		return err
	}
	return c.Created(toViewOut(view))
}

func (h *routes) savedView(c *httpx.Ctx, p *apitokens.Principal) error {
	viewID, err := pathID(c, "view_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	view, err := api.SavedView(c.Context(), viewID)
	if err != nil {
		return err
	}
	return c.OK(toViewOut(view))
}

func (h *routes) updateSavedView(c *httpx.Ctx, p *apitokens.Principal) error {
	viewID, err := pathID(c, "view_id")
	if err != nil {
		return err
	}
	var body updateViewBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	view, err := api.UpdateView(c.Context(), viewID, viewstore.ViewUpdate{ExpectedVersion: body.ExpectedVersion,
		Name: body.Name, Description: body.Description,
		Icon:       viewstore.Patch{Set: body.Icon.Set, Value: body.Icon.Value},
		Color:      viewstore.Patch{Set: body.Color.Set, Value: body.Color.Value},
		Visibility: body.Visibility, State: body.State})
	if err != nil {
		return err
	}
	return c.OK(toViewOut(view))
}

func (h *routes) deleteSavedView(c *httpx.Ctx, p *apitokens.Principal) error {
	viewID, err := pathID(c, "view_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteView(c.Context(), viewID); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) favoriteView(c *httpx.Ctx, p *apitokens.Principal) error {
	return h.setFavorite(c, p, true)
}

func (h *routes) unfavoriteView(c *httpx.Ctx, p *apitokens.Principal) error {
	return h.setFavorite(c, p, false)
}

func (h *routes) setFavorite(c *httpx.Ctx, p *apitokens.Principal, favorite bool) error {
	viewID, err := pathID(c, "view_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.SetViewFavorite(c.Context(), viewID, favorite); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) reorderViewFavorites(c *httpx.Ctx, p *apitokens.Principal) error {
	var body favoritesOrderBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.ReorderViewFavorites(c.Context(), body.ViewIDs); err != nil {
		return err
	}
	return c.NoContent()
}
