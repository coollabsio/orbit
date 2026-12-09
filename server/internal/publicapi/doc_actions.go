package publicapi

// doc_actions.go: doc search, recents, favorites, copies, locks, version restores,
// permanent deletes, teamspace writes and doc comment thread edits. Every call acts as the token's creator, so a
// service-account token gets 404.

import (
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "GET "+ws+"/docs/search", h.searchDocs)
		h.handle(r, "GET "+ws+"/docs/recent", h.recentDocs)
		h.handle(r, "GET "+ws+"/docs/favorites", h.favoriteDocs)
		h.handle(r, "PUT "+ws+"/docs/{page_id}/favorite", h.addFavoriteDoc)
		h.handle(r, "DELETE "+ws+"/docs/{page_id}/favorite", h.removeFavoriteDoc)
		h.handle(r, "POST "+ws+"/docs/favorites/{page_id}/move", h.moveFavoriteDoc)
		h.handle(r, "GET "+ws+"/docs/{page_id}/descendants", h.docDescendants)
		h.handle(r, "POST "+ws+"/docs/{page_id}/duplicate", h.duplicateDoc)
		h.handle(r, "POST "+ws+"/docs/{page_id}/lock", h.lockDoc)
		h.handle(r, "POST "+ws+"/docs/{page_id}/versions/{version_id}/restore", h.restoreDocVersion)
		h.handle(r, "DELETE "+ws+"/docs/{page_id}/permanent", h.purgeDoc)
		h.handle(r, "POST "+ws+"/docs/trash/empty", h.emptyDocTrash)
		h.handle(r, "POST "+ws+"/teamspaces", h.createTeamspace)
		h.handle(r, "PATCH "+ws+"/teamspaces/{teamspace_id}", h.updateTeamspace)
		h.handle(r, "DELETE "+ws+"/teamspaces/{teamspace_id}", h.deleteTeamspace)
		h.handle(r, "POST "+ws+"/teamspaces/{teamspace_id}/move", h.moveTeamspace)
		h.handle(r, "PATCH "+ws+"/docs/{page_id}/threads/{thread_id}/comments/{comment_id}", h.updateDocComment)
		h.handle(r, "DELETE "+ws+"/docs/{page_id}/threads/{thread_id}/comments/{comment_id}", h.deleteDocComment)
		h.handle(r, "POST "+ws+"/docs/{page_id}/threads/{thread_id}/resolve", h.resolveDocThread)
		h.handle(r, "POST "+ws+"/docs/{page_id}/threads/{thread_id}/reopen", h.reopenDocThread)
		h.handle(r, "DELETE "+ws+"/docs/{page_id}/threads/{thread_id}", h.deleteDocThread)
	})
}

type searchQuery struct {
	Q string `json:"q"`
}

type recentQuery struct {
	Limit *uint `json:"limit"`
}

type moveFavoriteBody struct {
	Position int64 `json:"position"`
}

type duplicateDocBody struct {
	IncludeChildren bool `json:"include_children" default:""`
}

type lockDocBody struct {
	Locked bool `json:"locked"`
}

type restoreDocVersionBody struct {
	ExpectedVersion uint64 `json:"expected_version"`
}

type createTeamspaceBody struct {
	Name string  `json:"name"`
	Icon *string `json:"icon"`
}

type updateTeamspaceBody struct {
	ExpectedVersion uint64              `json:"expected_version"`
	Name            *string             `json:"name"`
	Icon            httpx.Patch[string] `json:"icon"`
	ProjectID       httpx.Patch[id.ID]  `json:"project_id"`
}

type moveTeamspaceBody struct {
	ExpectedVersion uint64 `json:"expected_version"`
	Position        int64  `json:"position"`
}

type updateDocCommentBody struct {
	Body string `json:"body"`
}

func (h *routes) searchDocs(c *httpx.Ctx, p *apitokens.Principal) error {
	var q searchQuery
	if err := h.query(c, p, apitokens.DocsRead, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	found, err := api.SearchDocs(c.Context(), q.Q)
	if err != nil {
		return err
	}
	return c.OK(List[pages.SearchResult]{Items: found.Items})
}

func (h *routes) recentDocs(c *httpx.Ctx, p *apitokens.Principal) error {
	var q recentQuery
	if err := h.query(c, p, apitokens.DocsRead, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	recent, err := api.RecentDocs(c.Context(), q.Limit)
	if err != nil {
		return err
	}
	return c.OK(List[pages.RecentPage]{Items: recent.Items})
}

func (h *routes) favoriteDocs(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	favorites, err := api.FavoriteDocs(c.Context())
	if err != nil {
		return err
	}
	return c.OK(List[pages.Favorite]{Items: favorites.Items})
}

func (h *routes) addFavoriteDoc(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	favorite, err := api.AddFavoriteDoc(c.Context(), pageID)
	if err != nil {
		return err
	}
	return c.OK(favorite)
}

func (h *routes) removeFavoriteDoc(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.RemoveFavoriteDoc(c.Context(), pageID); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) moveFavoriteDoc(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var body moveFavoriteBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	favorites, err := api.MoveFavoriteDoc(c.Context(), pageID, body.Position)
	if err != nil {
		return err
	}
	return c.OK(List[pages.Favorite]{Items: favorites.Items})
}

func (h *routes) docDescendants(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	list, err := api.DocDescendants(c.Context(), pageID)
	if err != nil {
		return err
	}
	return c.OK(List[pages.Summary]{Items: list.Items})
}

func (h *routes) duplicateDoc(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var body duplicateDocBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	copied, err := api.DuplicateDoc(c.Context(), pageID, body.IncludeChildren)
	if err != nil {
		return err
	}
	return c.Created(copied)
}

func (h *routes) lockDoc(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var body lockDocBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	doc, err := api.SetDocLock(c.Context(), pageID, body.Locked)
	if err != nil {
		return err
	}
	return c.OK(doc)
}

func (h *routes) restoreDocVersion(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	versionID, err := pathID(c, "version_id")
	if err != nil {
		return err
	}
	var body restoreDocVersionBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	doc, err := api.RestoreDocVersion(c.Context(), pageID, versionID, body.ExpectedVersion)
	if err != nil {
		return err
	}
	return c.OK(doc)
}

func (h *routes) purgeDoc(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var q expectedVersionQuery
	if err := h.query(c, p, apitokens.DocsWrite, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.PurgeDoc(c.Context(), pageID, q.ExpectedVersion); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) emptyDocTrash(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	emptied, err := api.EmptyDocTrash(c.Context())
	if err != nil {
		return err
	}
	return c.OK(emptied)
}

func (h *routes) createTeamspace(c *httpx.Ctx, p *apitokens.Principal) error {
	var body createTeamspaceBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	teamspace, err := api.CreateTeamspace(c.Context(), body.Name, body.Icon)
	if err != nil {
		return err
	}
	return c.Created(teamspace)
}

func (h *routes) updateTeamspace(c *httpx.Ctx, p *apitokens.Principal) error {
	teamspaceID, err := pathID(c, "teamspace_id")
	if err != nil {
		return err
	}
	var body updateTeamspaceBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	teamspace, err := api.UpdateTeamspace(c.Context(), teamspaceID, body.ExpectedVersion, tokenapi.TeamspacePatch{
		Name:      body.Name,
		Icon:      body.Icon,
		ProjectID: body.ProjectID,
	})
	if err != nil {
		return err
	}
	return c.OK(teamspace)
}

func (h *routes) deleteTeamspace(c *httpx.Ctx, p *apitokens.Principal) error {
	teamspaceID, err := pathID(c, "teamspace_id")
	if err != nil {
		return err
	}
	var q expectedVersionQuery
	if err := h.query(c, p, apitokens.DocsWrite, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteTeamspace(c.Context(), teamspaceID, q.ExpectedVersion); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) moveTeamspace(c *httpx.Ctx, p *apitokens.Principal) error {
	teamspaceID, err := pathID(c, "teamspace_id")
	if err != nil {
		return err
	}
	var body moveTeamspaceBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	teamspaces, err := api.MoveTeamspace(c.Context(), teamspaceID, body.ExpectedVersion, body.Position)
	if err != nil {
		return err
	}
	return c.OK(List[tokenapi.TeamspaceView]{Items: teamspaces})
}

func (h *routes) updateDocComment(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, threadID, err := threadPath(c)
	if err != nil {
		return err
	}
	commentID, err := pathID(c, "comment_id")
	if err != nil {
		return err
	}
	var body updateDocCommentBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	comment, err := api.UpdateDocComment(c.Context(), pageID, threadID, commentID, body.Body)
	if err != nil {
		return err
	}
	return c.OK(comment)
}

func (h *routes) deleteDocComment(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, threadID, err := threadPath(c)
	if err != nil {
		return err
	}
	commentID, err := pathID(c, "comment_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteDocComment(c.Context(), pageID, threadID, commentID); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) resolveDocThread(c *httpx.Ctx, p *apitokens.Principal) error {
	return h.setDocThreadResolved(c, p, true)
}

func (h *routes) reopenDocThread(c *httpx.Ctx, p *apitokens.Principal) error {
	return h.setDocThreadResolved(c, p, false)
}

func (h *routes) setDocThreadResolved(c *httpx.Ctx, p *apitokens.Principal, resolved bool) error {
	pageID, threadID, err := threadPath(c)
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	thread, err := api.SetDocThreadResolved(c.Context(), pageID, threadID, resolved)
	if err != nil {
		return err
	}
	return c.OK(thread)
}

func (h *routes) deleteDocThread(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, threadID, err := threadPath(c)
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteDocThread(c.Context(), pageID, threadID); err != nil {
		return err
	}
	return c.NoContent()
}

// threadPath is the page_id and thread_id of a thread route, in path order.
func threadPath(c *httpx.Ctx) (pageID, threadID id.ID, err error) {
	if pageID, err = pathID(c, "page_id"); err != nil {
		return id.ID{}, id.ID{}, err
	}
	threadID, err = pathID(c, "thread_id")
	return pageID, threadID, err
}
