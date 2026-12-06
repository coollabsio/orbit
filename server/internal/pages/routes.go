package pages

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/collab"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

// Page requests carry a whole BlockNote document; cap them at 1 MiB.
const pageBodyLimit = 1024 * 1024

const base = "/api/v1/workspaces/{workspace_id}/pages"

type routes struct {
	auth  *session.Authenticator
	store *Store
}

// Register adds the page routes (page_router), without the co-editing socket (the collab package's).
func Register(r *httpx.Router, auth *session.Authenticator, store *Store) {
	h := &routes{auth: auth, store: store}
	r.Handle("GET "+base, h.list)
	r.Handle("POST "+base, h.create)
	r.Handle("GET "+base+"/trash", h.trash)
	r.Handle("POST "+base+"/trash/empty", h.emptyTrash)
	r.Handle("GET "+base+"/trash/{page_id}", h.trashedPage)
	r.Handle("GET "+base+"/search", h.search)
	r.Handle("GET "+base+"/favorites", h.favorites)
	r.Handle("POST "+base+"/favorites/{page_id}/move", h.moveFavorite)
	r.Handle("GET "+base+"/recent", h.recent)
	r.Handle("POST "+base+"/{page_id}/lock", h.lock)
	r.Handle("POST "+base+"/{page_id}/visit", h.visit)
	r.Handle("GET "+base+"/{page_id}", h.get)
	r.Handle("PATCH "+base+"/{page_id}", h.update)
	r.Handle("DELETE "+base+"/{page_id}", h.delete)
	r.Handle("POST "+base+"/{page_id}/move", h.move)
	r.Handle("GET "+base+"/{page_id}/descendants", h.descendants)
	r.Handle("POST "+base+"/{page_id}/restore", h.restore)
	r.Handle("DELETE "+base+"/{page_id}/permanent", h.purge)
	r.Handle("POST "+base+"/{page_id}/duplicate", h.duplicate)
	r.Handle("PUT "+base+"/{page_id}/favorite", h.addFavorite)
	r.Handle("DELETE "+base+"/{page_id}/favorite", h.removeFavorite)
	r.Handle("GET "+base+"/{page_id}/versions", h.versions)
	r.Handle("GET "+base+"/{page_id}/versions/{version_id}", h.version)
	r.Handle("POST "+base+"/{page_id}/versions/{version_id}/restore", h.restoreVersion)
}

// KindValue is the body's page kind; anything but "page" and "database" is an invalid body.
type KindValue Kind

func (k *KindValue) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	if _, err := parseKind(value); err != nil {
		return errors.New("unknown page kind")
	}
	*k = KindValue(value)
	return nil
}

type createBody struct {
	Kind        KindValue `json:"kind" default:""`
	ParentID    *string   `json:"parent_id"`
	TeamspaceID *string   `json:"teamspace_id"`
	Private     *bool     `json:"private"`
	Title       string    `json:"title" default:""`
	Icon        *string   `json:"icon"`
	Position    *int64    `json:"position"`
}

type updateBody struct {
	ExpectedVersion uint64              `json:"expected_version"`
	Title           *string             `json:"title"`
	Icon            httpx.Patch[string] `json:"icon"`
	CoverURL        httpx.Patch[string] `json:"cover_url"`
	CoverPosition   httpx.Patch[string] `json:"cover_position"`
	Content         *json.RawMessage    `json:"content"`
	FullWidth       *bool               `json:"full_width"`
}

type lockBody struct {
	Locked bool `json:"locked"`
}

type moveBody struct {
	ExpectedVersion uint64              `json:"expected_version"`
	ParentID        httpx.Patch[string] `json:"parent_id"` // required, nullable
	TeamspaceID     *string             `json:"teamspace_id"`
	Private         *bool               `json:"private"`
	Position        int64               `json:"position"`
	DryRun          bool                `json:"dry_run" default:""`
}

type moveFavoriteBody struct {
	Position int64 `json:"position"`
}

type duplicateBody struct {
	IncludeChildren bool `json:"include_children" default:""`
}

type restoreBody struct {
	ExpectedVersion uint64 `json:"expected_version"`
}

type mutationQuery struct {
	ExpectedVersion uint64 `json:"expected_version"`
}

type searchQuery struct {
	Q string `json:"q"`
}

type recentQuery struct {
	Limit *uint64 `json:"limit"`
}

type versionQuery struct {
	Cursor *string `json:"cursor"`
	Limit  *uint64 `json:"limit"`
}

// decode reads a JSON body of at most pageBodyLimit bytes (the router's DefaultBodyLimit).
func decode(c *httpx.Ctx, dst any) error {
	c.R.Body = http.MaxBytesReader(c.W, c.R.Body, pageBodyLimit)
	return c.DecodeJSON(dst)
}

func (h *routes) list(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	list, err := h.store.Pages(c.Context(), workspaceID, actorID)
	if err != nil {
		return Problem(err)
	}
	return c.OK(list)
}

func (h *routes) create(c *httpx.Ctx) error {
	body := createBody{Kind: KindValue(KindPage)}
	if err := decode(c, &body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	input := CreatePage{Kind: Kind(body.Kind)}
	if body.ParentID != nil {
		parentID, err := httpx.ParseID(*body.ParentID, NotFound())
		if err != nil {
			return err
		}
		input.ParentID = &parentID
	}
	if input.Space, err = SpaceRequestOf(body.TeamspaceID, body.Private); err != nil {
		return err
	}
	if input.Title, err = validTitle(body.Title); err != nil {
		return err
	}
	if body.Icon != nil {
		icon, err := validIcon(*body.Icon)
		if err != nil {
			return err
		}
		input.Icon = &icon
	}
	if body.Position != nil {
		if *body.Position < 0 {
			return httpx.Validation("position")
		}
		input.Position = body.Position
	}
	record, err := h.store.Create(c.Context(), workspaceID, actorID, input, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.Created(record)
}

func (h *routes) get(c *httpx.Ctx) error {
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	record, err := h.store.Get(c.Context(), workspaceID, pageID, actorID)
	if err != nil {
		return Problem(err)
	}
	return c.OK(record)
}

func (h *routes) descendants(c *httpx.Ctx) error {
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	list, err := h.store.Descendants(c.Context(), workspaceID, pageID, actorID)
	if err != nil {
		return Problem(err)
	}
	return c.OK(list)
}

func (h *routes) update(c *httpx.Ctx) error {
	var body updateBody
	if err := decode(c, &body); err != nil {
		return err
	}
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	changes := Changes{FullWidth: body.FullWidth}
	if body.Title != nil {
		title, err := validTitle(*body.Title)
		if err != nil {
			return err
		}
		changes.Title = &title
	}
	if changes.Icon, err = optional(body.Icon, validIcon); err != nil {
		return err
	}
	if changes.CoverURL, err = optional(body.CoverURL, func(value string) (string, error) {
		return validCoverURL(value, workspaceID, pageID)
	}); err != nil {
		return err
	}
	if changes.CoverPosition, err = optional(body.CoverPosition, validCoverPosition); err != nil {
		return err
	}
	if body.Content != nil {
		value, err := doc.Parse(*body.Content)
		blocks, isArray := value.([]any)
		if err != nil || !isArray {
			return httpx.Validation("content")
		}
		changes.Content, changes.HasContent = blocks, true
	}
	record, err := h.store.Update(c.Context(), workspaceID, pageID, actorID, body.ExpectedVersion, changes,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(record)
}

func optional(patch httpx.Patch[string], validate func(string) (string, error)) (Optional[string], error) {
	if !patch.Set {
		return Optional[string]{}, nil
	}
	if patch.Value == nil {
		return Optional[string]{Set: true}, nil
	}
	value, err := validate(*patch.Value)
	if err != nil {
		return Optional[string]{}, err
	}
	return Optional[string]{Set: true, Value: &value}, nil
}

func (h *routes) move(c *httpx.Ctx) error {
	var body moveBody
	if err := decode(c, &body); err != nil {
		return err
	}
	if !body.ParentID.Set {
		return invalidBody()
	}
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	var parentID *id.ID
	if body.ParentID.Value != nil {
		parsed, err := httpx.ParseID(*body.ParentID.Value, NotFound())
		if err != nil {
			return err
		}
		parentID = &parsed
	}
	space, err := SpaceRequestOf(body.TeamspaceID, body.Private)
	if err != nil {
		return err
	}
	if body.Position < 0 {
		return httpx.Validation("position")
	}
	moved, err := h.store.Move(c.Context(), workspaceID, pageID, actorID, body.ExpectedVersion, parentID, space,
		body.Position, body.DryRun, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(moved)
}

func (h *routes) delete(c *httpx.Ctx) error {
	var query mutationQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	if err := h.store.Delete(c.Context(), workspaceID, pageID, actorID, query.ExpectedVersion, c.RequestID(),
		timestamp.Now()); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}

func (h *routes) restore(c *httpx.Ctx) error {
	var body restoreBody
	if err := decode(c, &body); err != nil {
		return err
	}
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	page, _, err := h.store.Restore(c.Context(), workspaceID, pageID, actorID, body.ExpectedVersion, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(page)
}

func (h *routes) purge(c *httpx.Ctx) error {
	var query mutationQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	if err := h.store.Purge(c.Context(), workspaceID, pageID, actorID, query.ExpectedVersion, c.RequestID(),
		timestamp.Now()); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}

func (h *routes) emptyTrash(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	result, err := h.store.EmptyTrash(c.Context(), workspaceID, actorID, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(result)
}

func (h *routes) duplicate(c *httpx.Ctx) error {
	var body duplicateBody
	if err := decode(c, &body); err != nil {
		return err
	}
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	record, err := h.store.Duplicate(c.Context(), workspaceID, pageID, actorID, body.IncludeChildren, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.Created(record)
}

func (h *routes) trash(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	list, err := h.store.Trash(c.Context(), workspaceID, actorID, timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(list)
}

func (h *routes) trashedPage(c *httpx.Ctx) error {
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	detail, err := h.store.TrashedPage(c.Context(), workspaceID, pageID, actorID, timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(detail)
}

func (h *routes) search(c *httpx.Ctx) error {
	var query searchQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	q, err := httpx.Bounded(query.Q, 200, 800, "q")
	if err != nil {
		return err
	}
	result, err := h.store.Search(c.Context(), workspaceID, actorID, q)
	if err != nil {
		return Problem(err)
	}
	return c.OK(result)
}

func (h *routes) favorites(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	list, err := h.store.Favorites(c.Context(), workspaceID, actorID)
	if err != nil {
		return Problem(err)
	}
	return c.OK(list)
}

func (h *routes) addFavorite(c *httpx.Ctx) error {
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	favorite, err := h.store.AddFavorite(c.Context(), workspaceID, pageID, actorID, timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(favorite)
}

func (h *routes) removeFavorite(c *httpx.Ctx) error {
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	if err := h.store.RemoveFavorite(c.Context(), workspaceID, pageID, actorID); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}

func (h *routes) moveFavorite(c *httpx.Ctx) error {
	var body moveFavoriteBody
	if err := decode(c, &body); err != nil {
		return err
	}
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	if body.Position < 0 {
		return httpx.Validation("position")
	}
	list, err := h.store.MoveFavorite(c.Context(), workspaceID, pageID, actorID, body.Position)
	if err != nil {
		return Problem(err)
	}
	return c.OK(list)
}

func (h *routes) lock(c *httpx.Ctx) error {
	var body lockBody
	if err := decode(c, &body); err != nil {
		return err
	}
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	record, err := h.store.SetLock(c.Context(), workspaceID, pageID, actorID, body.Locked, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(record)
}

func (h *routes) visit(c *httpx.Ctx) error {
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	if err := h.store.RecordVisit(c.Context(), workspaceID, pageID, actorID, timestamp.Now()); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}

func (h *routes) recent(c *httpx.Ctx) error {
	var query recentQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	limit := uint64(RecentDefaultLimit)
	if query.Limit != nil {
		limit = *query.Limit
	}
	if limit < 1 || limit > RecentMaxLimit {
		return httpx.Validation("limit")
	}
	list, err := h.store.RecentPages(c.Context(), workspaceID, actorID, int(limit))
	if err != nil {
		return Problem(err)
	}
	return c.OK(list)
}

func (h *routes) versions(c *httpx.Ctx) error {
	var query versionQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	limit := uint64(DefaultVersionLimit)
	if query.Limit != nil {
		limit = *query.Limit
	}
	if limit < 1 || limit > MaxVersionLimit {
		return httpx.Validation("limit")
	}
	list, err := h.store.Versions(c.Context(), workspaceID, pageID, actorID, query.Cursor, int(limit))
	if err != nil {
		return Problem(err)
	}
	return c.OK(list)
}

func (h *routes) version(c *httpx.Ctx) error {
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	versionID, err := httpx.ParseID(c.Path("version_id"), versionNotFound())
	if err != nil {
		return err
	}
	version, err := h.store.Version(c.Context(), workspaceID, pageID, versionID, actorID)
	if err != nil {
		return Problem(err)
	}
	return c.OK(version)
}

func (h *routes) restoreVersion(c *httpx.Ctx) error {
	var body restoreBody
	if err := decode(c, &body); err != nil {
		return err
	}
	workspaceID, actorID, pageID, err := h.pageScope(c)
	if err != nil {
		return err
	}
	versionID, err := httpx.ParseID(c.Path("version_id"), versionNotFound())
	if err != nil {
		return err
	}
	record, err := h.store.RestoreVersion(c.Context(), workspaceID, pageID, versionID, actorID, body.ExpectedVersion,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(record)
}

// scope is the signed-in user (401 first) and the workspace of the path.
func (h *routes) scope(c *httpx.Ctx) (workspaceID, actorID id.ID, err error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return id.ID{}, id.ID{}, err
	}
	workspaceID, err = httpx.ParseID(c.Path("workspace_id"), NotFound())
	return workspaceID, s.User.ID, err
}

func (h *routes) pageScope(c *httpx.Ctx) (workspaceID, actorID, pageID id.ID, err error) {
	if workspaceID, actorID, err = h.scope(c); err != nil {
		return
	}
	pageID, err = httpx.ParseID(c.Path("page_id"), NotFound())
	return
}

// SpaceRequestOf is space_request: an unparseable teamspace id cannot name a teamspace of this workspace.
func SpaceRequestOf(teamspaceID *string, private *bool) (SpaceRequest, error) {
	request := SpaceRequest{Private: private}
	if teamspaceID != nil {
		parsed, err := httpx.ParseID(*teamspaceID, teamspaceNotFound())
		if err != nil {
			return SpaceRequest{}, err
		}
		request.TeamspaceID = &parsed
	}
	return request, nil
}

func validTitle(value string) (string, error) { return httpx.Bounded(value, 500, 2000, "title") }

func validIcon(value string) (string, error) { return httpx.Bounded(value, 64, 256, "icon") }

// validCoverURL: an http(s) URL, or the canonical download path of a file of this page (its existence is checked
// by the store).
func validCoverURL(value string, workspaceID, pageID id.ID) (string, error) {
	if !strings.HasPrefix(value, "/") {
		return HTTPURL(value, "cover_url")
	}
	if workspace, page, _, ok := pagefiles.ParseURL(value); ok && workspace == workspaceID && page == pageID {
		return value, nil
	}
	return "", httpx.Validation("cover_url")
}

// validCoverPosition: "x,y" where both are percentages from 0 to 100, e.g. "50,30" or "12.5,100".
func validCoverPosition(value string) (string, error) {
	percent := func(part string) bool {
		if part == "" || len(part) > 8 || strings.Count(part, ".") > 1 || part[0] == '.' || part[len(part)-1] == '.' {
			return false
		}
		for i := 0; i < len(part); i++ {
			if (part[i] < '0' || part[i] > '9') && part[i] != '.' {
				return false
			}
		}
		number, err := strconv.ParseFloat(part, 64)
		return err == nil && number >= 0 && number <= 100
	}
	x, y, found := strings.Cut(value, ",")
	if found && percent(x) && percent(y) {
		return value, nil
	}
	return "", httpx.Validation("cover_position")
}

// HTTPURL checks a URL: at most 2048 characters, an http(s) URL with a host (the WHATWG parser,
// approximated), and no whitespace.
func HTTPURL(value, field string) (string, error) {
	value, err := httpx.Bounded(value, 2048, 2048, field)
	if err != nil {
		return "", err
	}
	if !validHTTPURL(value) || strings.ContainsFunc(value, unicode.IsSpace) {
		return "", httpx.Validation(field)
	}
	return value, nil
}

// validHTTPURL approximates the WHATWG parser for http(s): the scheme and a non-empty, valid host.
func validHTTPURL(text string) bool {
	text = strings.TrimFunc(text, func(r rune) bool { return r <= ' ' })
	scheme, rest, ok := strings.Cut(text, ":")
	if !ok {
		return false
	}
	scheme = strings.ToLower(scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	rest = strings.TrimLeft(rest, "/\\")
	authority := rest
	if end := strings.IndexAny(rest, "/?#\\"); end >= 0 {
		authority = rest[:end]
	}
	if at := strings.LastIndex(authority, "@"); at >= 0 {
		authority = authority[at+1:]
	}
	host := authority
	if strings.HasPrefix(host, "[") {
		closing := strings.Index(host, "]")
		if closing < 0 {
			return false
		}
		port := host[closing+1:]
		if port != "" && (!strings.HasPrefix(port, ":") || !validPort(port[1:])) {
			return false
		}
		return closing > 1
	}
	if colon := strings.LastIndex(host, ":"); colon >= 0 {
		if !validPort(host[colon+1:]) {
			return false
		}
		host = host[:colon]
	}
	if host == "" {
		return false
	}
	for _, r := range host {
		if strings.ContainsRune(" #%/:<>?@[\\]^|", r) || r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func validPort(port string) bool {
	if port == "" {
		return true
	}
	value, err := strconv.ParseUint(port, 10, 32)
	return err == nil && value <= 65535 && !strings.HasPrefix(port, "+")
}

func invalidBody() *httpx.Error {
	return httpx.NewError(http.StatusBadRequest, "invalid_request", "Invalid request",
		"The request body is not valid for this endpoint.")
}

// NotFound is the 404 page_not_found.
func NotFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "page_not_found", "Page not found", "The requested page was not found.")
}

func versionNotFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "page_version_not_found", "Page version not found",
		"The requested page version was not found.")
}

func teamspaceNotFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "teamspace_not_found", "Teamspace not found",
		"The requested teamspace was not found.")
}

// Problem maps a store error to its response (page_problem). The token API's doc routes share it.
func Problem(err error) error {
	var (
		routeErr *httpx.Error
		invalidE *InvalidError
		conflict *VersionConflictError
		trial    *hooks.TrialLimitReached
	)
	switch {
	case errors.As(err, &routeErr):
		return routeErr
	case errors.Is(err, ErrNotFound), errors.Is(err, access.ErrNotFound), errors.Is(err, access.ErrForbidden),
		errors.Is(err, collab.ErrNotFound):
		return NotFound()
	case errors.Is(err, ErrVersionNotFound):
		return versionNotFound()
	case errors.Is(err, ErrInvalidCursor):
		return httpx.NewError(http.StatusBadRequest, "invalid_cursor", "Invalid cursor",
			"The cursor does not match this collection query.")
	case errors.Is(err, ErrTeamspaceNotFound):
		return teamspaceNotFound()
	case errors.As(err, &invalidE):
		return httpx.Validation(invalidE.Field)
	case errors.As(err, &conflict):
		return httpx.VersionConflict(conflict.Current)
	case errors.Is(err, ErrForbidden):
		return httpx.NewError(http.StatusForbidden, "workspace_action_forbidden", "Workspace action forbidden",
			"Only workspace owners and administrators may delete teamspace pages forever.")
	case errors.Is(err, ErrMoveToPrivateForbidden):
		return httpx.NewError(http.StatusForbidden, "workspace_action_forbidden", "Workspace action forbidden",
			"Only workspace owners and administrators may move teamspace pages that others created into a private space.")
	case errors.Is(err, ErrNotTrashed):
		return httpx.NewError(http.StatusConflict, "page_not_trashed", "Page not in the trash",
			"Only pages in the trash can be deleted forever.")
	case errors.Is(err, ErrLocked):
		return httpx.NewError(http.StatusLocked, "page_locked", "Page locked",
			"The page is locked. Unlock it to change its title, icon, cover or content.")
	case errors.Is(err, ErrDatabaseInDatabase):
		return httpx.NewError(http.StatusConflict, "database_in_database", "Database in a database",
			"A database cannot be a row.")
	case errors.Is(err, ErrDatabaseTrashed):
		return httpx.NewError(http.StatusConflict, "database_trashed", "Database in the trash",
			"Restore the database first.")
	case errors.Is(err, ErrRowLimit), errors.Is(err, databases.ErrRowLimit):
		return httpx.NewError(http.StatusConflict, "database_row_limit", "Database row limit",
			"A database holds at most 5,000 rows.")
	case errors.Is(err, ErrBusy), errors.Is(err, collab.ErrOverloaded), errors.Is(err, collab.ErrReset):
		return httpx.NewError(http.StatusServiceUnavailable, "page_busy", "Page busy",
			"The page's content is busy on the server. Try again in a moment.")
	case errors.As(err, &trial):
		return httpx.NewError(http.StatusPaymentRequired, "trial_limit_reached", "Trial limit reached", trial.Detail())
	case errors.Is(err, ErrTooLarge):
		// Only Markdown writes (token API) check it.
		return httpx.NewError(http.StatusRequestEntityTooLarge, "request_too_large", "Request too large",
			"The request exceeds the configured limit.")
	}
	return httpx.Internal(err)
}
