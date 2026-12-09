package drive

// The Drive API under /api/v1/workspaces/{workspace_id}/drive: drives, their members, their items, shares, the
// trash and the admin routes; and its part of the public API under /api/public/v1/workspaces/{workspace_id}/drive
// (API tokens with drive:read or drive:write).
//
// The upload (tus), download, ZIP and Save to Drive routes are not here yet: register them next to Register's
// routes with the same helpers (scope, sessionScope, problem).

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/billing"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
	"github.com/coollabsio/orbit/server/internal/session"
)

const (
	sessionPrefix = "/api/v1/workspaces/{workspace_id}/drive"
	publicPrefix  = "/api/public/v1/workspaces/{workspace_id}/drive"
)

// Routes serves the Drive API. Exported for the upload and download code, which adds its routes with the same
// authentication.
type Routes struct {
	auth   *session.Authenticator
	store  *Store
	tokens *apitokens.Store
}

// Register adds the Drive routes. tokens lets API tokens with drive:read or drive:write use the public routes.
func Register(r *httpx.Router, auth *session.Authenticator, store *Store, tokens *apitokens.Store) *Routes {
	h := &Routes{auth: auth, store: store, tokens: tokens}
	const s = sessionPrefix
	r.Handle("GET "+s+"/drives", h.listDrives)
	r.Handle("POST "+s+"/drives", h.createDrive)
	r.Handle("GET "+s+"/drives/personal", h.personalDrive)
	r.Handle("PATCH "+s+"/drives/{drive_id}", h.updateDrive)
	r.Handle("DELETE "+s+"/drives/{drive_id}", h.trashDrive)
	r.Handle("GET "+s+"/drives/{drive_id}/members", h.listMembers)
	r.Handle("PUT "+s+"/drives/{drive_id}/members/{user_id}", h.setMember)
	r.Handle("DELETE "+s+"/drives/{drive_id}/members/{user_id}", h.removeMember)
	r.Handle("GET "+s+"/drives/{drive_id}/items", h.listItems)
	r.Handle("GET "+s+"/drives/{drive_id}/trash", h.listTrash)
	r.Handle("DELETE "+s+"/drives/{drive_id}/trash", h.emptyTrash)
	r.Handle("POST "+s+"/folders", h.createFolder)
	r.Handle("POST "+s+"/items/move", h.moveItems)
	r.Handle("POST "+s+"/items/trash", h.trashItems)
	r.Handle("GET "+s+"/items/{item_id}", h.getItem)
	r.Handle("PATCH "+s+"/items/{item_id}", h.renameItem)
	r.Handle("DELETE "+s+"/items/{item_id}", h.deleteItemForever)
	r.Handle("POST "+s+"/items/{item_id}/copy", h.copyItem)
	r.Handle("PUT "+s+"/items/{item_id}/star", h.starItem)
	r.Handle("DELETE "+s+"/items/{item_id}/star", h.unstarItem)
	r.Handle("POST "+s+"/items/{item_id}/view", h.viewItem)
	r.Handle("POST "+s+"/items/{item_id}/restore", h.restoreItem)
	r.Handle("GET "+s+"/items/{item_id}/access", h.itemAccess)
	r.Handle("PUT "+s+"/items/{item_id}/shares/{user_id}", h.setShare)
	r.Handle("DELETE "+s+"/items/{item_id}/shares/{user_id}", h.removeShare)
	r.Handle("GET "+s+"/shared-with-me", h.sharedWithMe)
	r.Handle("GET "+s+"/search", h.searchItems)
	r.Handle("GET "+s+"/recent", h.recentItems)
	r.Handle("GET "+s+"/starred", h.starredItems)
	r.Handle("PATCH "+s+"/admin/drives/{drive_id}", h.adminUpdateDrive)
	r.Handle("PUT "+s+"/admin/drives/{drive_id}/members/{user_id}", h.adminSetMember)
	r.Handle("DELETE "+s+"/admin/drives/{drive_id}/members/{user_id}", h.adminRemoveMember)
	r.Handle("GET "+s+"/admin/drives", h.adminListDrives)
	r.Handle("GET "+s+"/admin/orphans", h.adminListOrphans)
	r.Handle("POST "+s+"/admin/orphans/{drive_id}/transfer", h.adminTransferOrphan)
	r.Handle("DELETE "+s+"/admin/orphans/{drive_id}", h.adminDeleteOrphan)

	// The public API: the same handlers, which tell the two apart by path. Reads need drive:read; every other
	// method needs drive:write. Not here (session only): drive settings and members, shares, the admin routes,
	// stars, views, deleting forever, emptying the trash and saving to Drive.
	const p = publicPrefix
	r.Handle("GET "+p+"/drives", h.listDrives)
	r.Handle("GET "+p+"/drives/personal", h.personalDrive)
	r.Handle("GET "+p+"/drives/{drive_id}/items", h.listItems)
	r.Handle("GET "+p+"/drives/{drive_id}/trash", h.listTrash)
	r.Handle("POST "+p+"/folders", h.createFolder)
	r.Handle("POST "+p+"/items/move", h.moveItems)
	r.Handle("POST "+p+"/items/trash", h.trashItems)
	r.Handle("GET "+p+"/items/{item_id}", h.getItem)
	r.Handle("PATCH "+p+"/items/{item_id}", h.renameItem)
	r.Handle("POST "+p+"/items/{item_id}/copy", h.copyItem)
	r.Handle("POST "+p+"/items/{item_id}/restore", h.restoreItem)
	r.Handle("GET "+p+"/search", h.searchItems)
	r.Handle("GET "+p+"/recent", h.recentItems)
	r.Handle("GET "+p+"/starred", h.starredItems)
	return h
}

// Store is the store behind the routes.
func (h *Routes) Store() *Store { return h.store }

// list is the {"items": [...]} wrapper of the list responses.
type list[T any] struct {
	Items []T `json:"items"`
}

func listOf[T any](items []T) list[T] {
	if items == nil {
		items = []T{}
	}
	return list[T]{Items: items}
}

func invalidBody() *httpx.Error {
	return httpx.NewError(http.StatusBadRequest, "invalid_request", "Invalid request",
		"The request body is not valid for this endpoint.")
}

func invalidQuery() *httpx.Error {
	return httpx.NewError(http.StatusBadRequest, "invalid_request", "Invalid request",
		"The request query is not valid for this endpoint.")
}

// isPublic: the request came in on the public API, which takes API tokens and never a cookie.
func isPublic(c *httpx.Ctx) bool { return strings.HasPrefix(c.R.URL.Path, "/api/public/") }

// instance is the problem instance of a Drive error: the session path, also for a request on the public API (as
// the Rust server answered).
func instance(c *httpx.Ctx) string {
	path := c.Instance()
	if rest, ok := strings.CutPrefix(path, "/api/public/v1/"); ok {
		return "/api/v1/" + rest
	}
	return path
}

// Problem is the problem response of an error of the store or of the authentication: 404, 403, 409, 422, 413 and
// 500. Its instance is the session path (instance).
func (h *Routes) Problem(c *httpx.Ctx, err error) error {
	var routeError *httpx.Error
	var conflictError *ConflictError
	var unprocessableError *UnprocessableError
	var validationError *ValidationError
	var versionError *VersionConflictError
	switch {
	case errors.As(err, &routeError):
		copied := *routeError
		routeError = &copied
	case errors.Is(err, ErrNotFound):
		routeError = notFound()
	case errors.Is(err, ErrForbidden):
		routeError = httpx.NewError(http.StatusForbidden, "drive_forbidden", "Drive action forbidden",
			"Your role on this drive does not allow this.")
	case errors.As(err, &conflictError):
		routeError = httpx.NewError(http.StatusConflict, conflictError.Code, "Drive conflict",
			"The change conflicts with another drive or item.")
	case errors.As(err, &versionError):
		routeError = httpx.VersionConflict(versionError.Current)
	case errors.As(err, &unprocessableError):
		routeError = httpx.NewError(http.StatusUnprocessableEntity, unprocessableError.Code,
			"Drive request cannot be done", "The request cannot be done with the current state of the drive.")
	case errors.As(err, &validationError):
		routeError = httpx.Validation(validationError.Field)
	case errors.Is(err, ErrQuotaExceeded):
		routeError = attachments.StorageQuotaExceeded()
	case errors.Is(err, ErrTooLarge):
		routeError = httpx.NewError(http.StatusRequestEntityTooLarge, "drive_file_too_large", "File too large",
			"The file is larger than the upload limit of this Orbit.")
	default:
		routeError = httpx.Internal(err)
	}
	return routeError.WithInstance(instance(c))
}

func notFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "drive_not_found", "Drive item not found",
		"The requested drive or item was not found.")
}

// parseID is a path id; anything else is the 404 of a missing drive or item.
func parseID(value string) (id.ID, error) {
	parsed, err := id.Parse(value)
	if err != nil {
		return id.ID{}, ErrNotFound
	}
	return parsed, nil
}

// identity is the user behind a request, and the session when it came with one.
type identity struct {
	userID  id.ID
	session *session.Session
}

// identify authenticates the request: a session on /api/v1, an API token with drive:read (drive:write for a
// write, or when write is set) on /api/public/v1. Everything after this (the member check, access) is the same for
// both, so a token never sees more than its user does.
func (h *Routes) identify(c *httpx.Ctx, write bool) (identity, error) {
	if !isPublic(c) {
		s, err := h.auth.Require(c)
		if err != nil {
			return identity{}, err
		}
		return identity{userID: s.User.ID, session: s}, nil
	}
	unauthorized := httpx.NewError(http.StatusUnauthorized, "unauthorized", "Unauthorized",
		"Send a valid, unexpired API token as `Authorization: Bearer <token>`.")
	token, ok := bearerToken(c.R.Header)
	if !ok || h.tokens == nil {
		return identity{}, unauthorized
	}
	scope := apitokens.DriveRead
	if write || needsWrite(c.R.Method) {
		scope = apitokens.DriveWrite
	}
	ctx := c.Context()
	principal, err := h.tokens.Authenticate(ctx, token, &scope, timestamp.Now())
	switch {
	case errors.Is(err, apitokens.ErrNotFound):
		return identity{}, unauthorized
	case errors.Is(err, apitokens.ErrForbidden):
		return identity{}, httpx.NewError(http.StatusForbidden, "insufficient_scope", "Insufficient scope",
			"The API token does not have the scope that this request needs.")
	case err != nil:
		return identity{}, httpx.Internal(err)
	}
	// A token belongs to one workspace; another one is as good as missing. A service account never holds a drive
	// scope, but a stored one would act as the workspace owner, which Drive does not allow.
	workspaceID, err := id.Parse(c.Path("workspace_id"))
	if principal.ServiceAccount != nil || err != nil || workspaceID != principal.WorkspaceID {
		return identity{}, ErrNotFound
	}
	if scope == apitokens.DriveWrite {
		access, err := hooks.WriteAccess(ctx, principal.WorkspaceID)
		if err != nil {
			return identity{}, httpx.NewError(http.StatusServiceUnavailable, "service_unavailable",
				"Service unavailable", "Billing is unavailable. Try again later.").WithCause(err)
		}
		if access == hooks.AccessReadOnly {
			return identity{}, httpx.NewError(http.StatusPaymentRequired, "workspace_read_only",
				"Workspace is read-only", billing.ReadOnlyDetail)
		}
	}
	return identity{userID: principal.ActorID}, nil
}

// bearerToken is the token of the only Authorization header when it reads "Bearer <token>" (any case of the
// scheme); the token is trimmed.
func bearerToken(header http.Header) (string, bool) {
	values := header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	for i := 0; i < len(values[0]); i++ {
		if b := values[0][i]; (b < 0x20 && b != '\t') || b >= 0x7f {
			return "", false
		}
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "bearer") || token == "" {
		return "", false
	}
	return strings.TrimSpace(token), true
}

// needsWrite: reads (and the tus OPTIONS) need drive:read; every other method needs drive:write.
func needsWrite(method string) bool {
	return method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions
}

// Scope is the workspace id of the path and the non-guest member who sends the request, after identify.
func (h *Routes) Scope(c *httpx.Ctx) (id.ID, *policy.Actor, error) {
	who, err := h.identify(c, false)
	if err != nil {
		return id.ID{}, nil, err
	}
	return h.member(c, who)
}

func (h *Routes) member(c *httpx.Ctx, who identity) (id.ID, *policy.Actor, error) {
	workspaceID, err := parseID(c.Path("workspace_id"))
	if err != nil {
		return id.ID{}, nil, err
	}
	actor, err := h.store.Actor(c.Context(), workspaceID, who.userID)
	if err != nil {
		return id.ID{}, nil, err
	}
	return workspaceID, actor, nil
}

// adminScope is Scope for the admin routes: only a workspace owner or admin passes; a member gets 403. Admin
// powers never give access to the content of a drive: that stays with access.go. The public API has no admin
// routes.
func (h *Routes) adminScope(c *httpx.Ctx) (id.ID, *policy.Actor, error) {
	if isPublic(c) {
		return id.ID{}, nil, ErrNotFound
	}
	workspaceID, actor, err := h.Scope(c)
	if err != nil {
		return id.ID{}, nil, err
	}
	if actor.Role != policy.Owner && actor.Role != policy.Admin {
		return id.ID{}, nil, ErrForbidden
	}
	return workspaceID, actor, nil
}

// SessionScope is Scope that also returns the session, for a route that runs the download check of another
// feature. A session only: the public API does not have these routes.
func (h *Routes) SessionScope(c *httpx.Ctx) (id.ID, *policy.Actor, *session.Session, error) {
	if isPublic(c) {
		return id.ID{}, nil, nil, ErrNotFound
	}
	who, err := h.identify(c, false)
	if err != nil {
		return id.ID{}, nil, nil, err
	}
	if who.session == nil {
		return id.ID{}, nil, nil, ErrNotFound
	}
	workspaceID, actor, err := h.member(c, who)
	if err != nil {
		return id.ID{}, nil, nil, err
	}
	return workspaceID, actor, who.session, nil
}

// pathScope is Scope and the id of the path parameter name (404 when it is not an id).
func (h *Routes) pathScope(c *httpx.Ctx, name string) (id.ID, *policy.Actor, id.ID, error) {
	workspaceID, actor, err := h.Scope(c)
	if err != nil {
		return id.ID{}, nil, id.ID{}, err
	}
	value, err := parseID(c.Path(name))
	if err != nil {
		return id.ID{}, nil, id.ID{}, err
	}
	return workspaceID, actor, value, nil
}

// answer writes value with status, or the problem of err.
func (h *Routes) answer(c *httpx.Ctx, status int, value any, err error) error {
	if err != nil {
		return h.Problem(c, err)
	}
	if status == http.StatusNoContent {
		return c.NoContent()
	}
	return c.JSON(status, value)
}

// Drives.

type createDriveBody struct {
	// 1 to 100 characters after trimming.
	Name string  `json:"name"`
	Icon *string `json:"icon"`
	// Link the drive to this project (needs the manager role, which the creator has).
	ProjectID *id.ID `json:"project_id"`
}

type updateDriveBody struct {
	ExpectedVersion uint64 `json:"expected_version"`
	// 1 to 100 characters after trimming.
	Name *string `json:"name"`
	// Absent: unchanged. null: cleared.
	Icon httpx.Patch[string] `json:"icon"`
	// Absent: unchanged. null: unlinked. A project links to at most one drive.
	ProjectID httpx.Patch[id.ID] `json:"project_id"`
}

type setMemberBody struct {
	Role string `json:"role"`
}

type mutationQuery struct {
	ExpectedVersion uint64 `json:"expected_version"`
}

func (h *Routes) listDrives(c *httpx.Ctx) error {
	workspaceID, actor, err := h.Scope(c)
	if err != nil {
		return h.Problem(c, err)
	}
	drives, err := h.store.Drives(c.Context(), workspaceID, actor)
	return h.answer(c, http.StatusOK, listOf(drives), err)
}

func (h *Routes) personalDrive(c *httpx.Ctx) error {
	workspaceID, actor, err := h.Scope(c)
	if err != nil {
		return h.Problem(c, err)
	}
	drive, err := h.store.Personal(c.Context(), workspaceID, actor)
	return h.answer(c, http.StatusOK, drive, err)
}

func (h *Routes) createDrive(c *httpx.Ctx) error {
	var body createDriveBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actor, err := h.Scope(c)
	if err != nil {
		return h.Problem(c, err)
	}
	drive, err := h.store.CreateShared(c.Context(), workspaceID, actor,
		CreateDrive{Name: body.Name, Icon: body.Icon, ProjectID: body.ProjectID}, c.RequestID())
	return h.answer(c, http.StatusCreated, drive, err)
}

func (h *Routes) updateDrive(c *httpx.Ctx) error { return h.updateDriveAs(c, false) }

func (h *Routes) adminUpdateDrive(c *httpx.Ctx) error { return h.updateDriveAs(c, true) }

// updateDriveAs: admin, a workspace owner or admin changes any shared drive, without a role on it.
func (h *Routes) updateDriveAs(c *httpx.Ctx, admin bool) error {
	var body updateDriveBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actor, err := h.scopeAs(c, admin)
	if err != nil {
		return h.Problem(c, err)
	}
	driveID, err := parseID(c.Path("drive_id"))
	if err != nil {
		return h.Problem(c, err)
	}
	drive, err := h.store.Update(c.Context(), workspaceID, actor, driveID, UpdateDrive{
		ExpectedVersion: body.ExpectedVersion, Name: body.Name, Icon: body.Icon, ProjectID: body.ProjectID,
	}, c.RequestID(), admin)
	return h.answer(c, http.StatusOK, drive, err)
}

func (h *Routes) scopeAs(c *httpx.Ctx, admin bool) (id.ID, *policy.Actor, error) {
	if admin {
		return h.adminScope(c)
	}
	return h.Scope(c)
}

func (h *Routes) trashDrive(c *httpx.Ctx) error {
	var query mutationQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actor, driveID, err := h.pathScope(c, "drive_id")
	if err != nil {
		return h.Problem(c, err)
	}
	err = h.store.TrashDrive(c.Context(), workspaceID, actor, driveID, query.ExpectedVersion, c.RequestID())
	return h.answer(c, http.StatusNoContent, nil, err)
}

func (h *Routes) listMembers(c *httpx.Ctx) error {
	workspaceID, actor, driveID, err := h.pathScope(c, "drive_id")
	if err != nil {
		return h.Problem(c, err)
	}
	members, err := h.store.Members(c.Context(), workspaceID, actor, driveID)
	return h.answer(c, http.StatusOK, listOf(members), err)
}

func (h *Routes) setMember(c *httpx.Ctx) error { return h.setMemberAs(c, false) }

func (h *Routes) adminSetMember(c *httpx.Ctx) error { return h.setMemberAs(c, true) }

func (h *Routes) setMemberAs(c *httpx.Ctx, admin bool) error {
	var body setMemberBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	switch body.Role {
	case "manager", "editor", "commenter", "viewer":
	default:
		return invalidBody()
	}
	workspaceID, actor, err := h.scopeAs(c, admin)
	if err != nil {
		return h.Problem(c, err)
	}
	driveID, err := parseID(c.Path("drive_id"))
	if err != nil {
		return h.Problem(c, err)
	}
	// An id that is not a user cannot be a member: a validation error, not a missing route.
	userID, err := id.Parse(c.Path("user_id"))
	if err != nil {
		return h.Problem(c, invalid("user_id"))
	}
	role := MemberRole(body.Role)
	member, err := h.store.SetMember(c.Context(), workspaceID, actor, driveID, userID, &role, c.RequestID(), admin)
	if err == nil && member == nil {
		err = ErrNotFound
	}
	return h.answer(c, http.StatusOK, member, err)
}

func (h *Routes) removeMember(c *httpx.Ctx) error { return h.removeMemberAs(c, false) }

func (h *Routes) adminRemoveMember(c *httpx.Ctx) error { return h.removeMemberAs(c, true) }

func (h *Routes) removeMemberAs(c *httpx.Ctx, admin bool) error {
	workspaceID, actor, err := h.scopeAs(c, admin)
	if err != nil {
		return h.Problem(c, err)
	}
	driveID, err := parseID(c.Path("drive_id"))
	if err != nil {
		return h.Problem(c, err)
	}
	userID, err := parseID(c.Path("user_id"))
	if err != nil {
		return h.Problem(c, err)
	}
	_, err = h.store.SetMember(c.Context(), workspaceID, actor, driveID, userID, nil, c.RequestID(), admin)
	return h.answer(c, http.StatusNoContent, nil, err)
}

// Items.

type itemsQuery struct {
	ParentID *id.ID  `json:"parent_id"`
	Cursor   *string `json:"cursor"`
	Sort     *string `json:"sort"`
	Desc     *bool   `json:"desc"`
	Limit    *uint64 `json:"limit"`
}

type createFolderBody struct {
	DriveID id.ID `json:"drive_id"`
	// null: the drive root.
	ParentID *id.ID `json:"parent_id"`
	// 1 to 255 characters, no "/". A name that is taken gets a " (1)" suffix.
	Name string `json:"name"`
}

type renameBody struct {
	ExpectedVersion uint64 `json:"expected_version"`
	// 1 to 255 characters, no "/". A name that a sibling holds is a 409 name_taken.
	Name string `json:"name"`
}

type moveBody struct {
	ItemIDs []id.ID `json:"item_ids"`
	DriveID id.ID   `json:"drive_id"`
	// null: the drive root.
	ParentID *id.ID `json:"parent_id"`
}

type copyBody struct {
	DriveID id.ID `json:"drive_id"`
	// null: the drive root.
	ParentID *id.ID `json:"parent_id"`
}

type trashBody struct {
	// 1 to 100 items; a folder takes its subtree with it.
	ItemIDs []id.ID `json:"item_ids"`
}

func (h *Routes) listItems(c *httpx.Ctx) error {
	var query itemsQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	list := ListQuery{Cursor: query.Cursor, Limit: defaultPage, Sort: SortName}
	if query.Sort != nil {
		if err := list.Sort.UnmarshalText([]byte(*query.Sort)); err != nil {
			return invalidQuery()
		}
	}
	if query.Limit != nil {
		list.Limit = *query.Limit
	}
	if query.Desc != nil {
		list.Desc = *query.Desc
	}
	workspaceID, actor, driveID, err := h.pathScope(c, "drive_id")
	if err != nil {
		return h.Problem(c, err)
	}
	page, err := h.store.Children(c.Context(), workspaceID, actor, driveID, query.ParentID, list)
	return h.answer(c, http.StatusOK, page, err)
}

func (h *Routes) getItem(c *httpx.Ctx) error {
	workspaceID, actor, itemID, err := h.pathScope(c, "item_id")
	if err != nil {
		return h.Problem(c, err)
	}
	view, err := h.store.Get(c.Context(), workspaceID, actor, itemID)
	return h.answer(c, http.StatusOK, view, err)
}

func (h *Routes) createFolder(c *httpx.Ctx) error {
	var body createFolderBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actor, err := h.Scope(c)
	if err != nil {
		return h.Problem(c, err)
	}
	item, err := h.store.CreateFolder(c.Context(), workspaceID, actor, body.DriveID, body.ParentID, body.Name,
		c.RequestID())
	return h.answer(c, http.StatusCreated, item, err)
}

func (h *Routes) renameItem(c *httpx.Ctx) error {
	var body renameBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actor, itemID, err := h.pathScope(c, "item_id")
	if err != nil {
		return h.Problem(c, err)
	}
	item, err := h.store.Rename(c.Context(), workspaceID, actor, itemID, body.ExpectedVersion, body.Name, c.RequestID())
	return h.answer(c, http.StatusOK, item, err)
}

func (h *Routes) moveItems(c *httpx.Ctx) error {
	var body moveBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actor, err := h.Scope(c)
	if err != nil {
		return h.Problem(c, err)
	}
	items, err := h.store.Move(c.Context(), workspaceID, actor, body.ItemIDs, body.DriveID, body.ParentID,
		c.RequestID())
	return h.answer(c, http.StatusOK, listOf(items), err)
}

func (h *Routes) copyItem(c *httpx.Ctx) error {
	var body copyBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actor, itemID, err := h.pathScope(c, "item_id")
	if err != nil {
		return h.Problem(c, err)
	}
	item, err := h.store.Copy(c.Context(), workspaceID, actor, itemID, body.DriveID, body.ParentID, c.RequestID())
	return h.answer(c, http.StatusCreated, item, err)
}

func (h *Routes) starItem(c *httpx.Ctx) error { return h.star(c, true) }

func (h *Routes) unstarItem(c *httpx.Ctx) error { return h.star(c, false) }

func (h *Routes) star(c *httpx.Ctx, on bool) error {
	workspaceID, actor, itemID, err := h.pathScope(c, "item_id")
	if err != nil {
		return h.Problem(c, err)
	}
	err = h.store.Star(c.Context(), workspaceID, actor, itemID, on)
	return h.answer(c, http.StatusNoContent, nil, err)
}

func (h *Routes) viewItem(c *httpx.Ctx) error {
	workspaceID, actor, itemID, err := h.pathScope(c, "item_id")
	if err != nil {
		return h.Problem(c, err)
	}
	err = h.store.RecordView(c.Context(), workspaceID, actor, itemID)
	return h.answer(c, http.StatusNoContent, nil, err)
}

// Trash.

func (h *Routes) trashItems(c *httpx.Ctx) error {
	var body trashBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actor, err := h.Scope(c)
	if err != nil {
		return h.Problem(c, err)
	}
	items, err := h.store.Trash(c.Context(), workspaceID, actor, body.ItemIDs, c.RequestID())
	return h.answer(c, http.StatusOK, listOf(items), err)
}

func (h *Routes) restoreItem(c *httpx.Ctx) error {
	workspaceID, actor, itemID, err := h.pathScope(c, "item_id")
	if err != nil {
		return h.Problem(c, err)
	}
	item, err := h.store.Restore(c.Context(), workspaceID, actor, itemID, c.RequestID())
	return h.answer(c, http.StatusOK, item, err)
}

func (h *Routes) deleteItemForever(c *httpx.Ctx) error {
	workspaceID, actor, itemID, err := h.pathScope(c, "item_id")
	if err != nil {
		return h.Problem(c, err)
	}
	err = h.store.DeleteForever(c.Context(), workspaceID, actor, itemID, c.RequestID())
	return h.answer(c, http.StatusNoContent, nil, err)
}

func (h *Routes) listTrash(c *httpx.Ctx) error {
	workspaceID, actor, driveID, err := h.pathScope(c, "drive_id")
	if err != nil {
		return h.Problem(c, err)
	}
	items, err := h.store.TrashList(c.Context(), workspaceID, actor, driveID)
	return h.answer(c, http.StatusOK, listOf(items), err)
}

func (h *Routes) emptyTrash(c *httpx.Ctx) error {
	workspaceID, actor, driveID, err := h.pathScope(c, "drive_id")
	if err != nil {
		return h.Problem(c, err)
	}
	_, err = h.store.EmptyTrash(c.Context(), workspaceID, actor, driveID, c.RequestID())
	return h.answer(c, http.StatusNoContent, nil, err)
}

// Search, Recent and Starred.

type searchParams struct {
	Q       *string `json:"q"`
	Kind    *string `json:"kind"`
	DriveID *id.ID  `json:"drive_id"`
	Cursor  *string `json:"cursor"`
	Limit   *uint64 `json:"limit"`
}

type limitParams struct {
	Limit *uint64 `json:"limit"`
}

func (h *Routes) searchItems(c *httpx.Ctx) error {
	var params searchParams
	if err := c.DecodeQuery(&params); err != nil {
		return err
	}
	query := SearchQuery{Kind: params.Kind, DriveID: params.DriveID, Cursor: params.Cursor}
	if params.Q != nil {
		query.Q = *params.Q
	}
	if params.Limit != nil {
		query.Limit = *params.Limit
	}
	workspaceID, actor, err := h.Scope(c)
	if err != nil {
		return h.Problem(c, err)
	}
	page, err := h.store.Search(c.Context(), workspaceID, actor, query)
	return h.answer(c, http.StatusOK, page, err)
}

func (h *Routes) recentItems(c *httpx.Ctx) error {
	return h.limited(c, h.store.Recent)
}

func (h *Routes) starredItems(c *httpx.Ctx) error {
	return h.limited(c, h.store.Starred)
}

func (h *Routes) limited(c *httpx.Ctx, run func(ctx context.Context, workspaceID id.ID, actor *policy.Actor,
	limit uint64) (HitPage, error)) error {
	var params limitParams
	if err := c.DecodeQuery(&params); err != nil {
		return err
	}
	var limit uint64
	if params.Limit != nil {
		limit = *params.Limit
	}
	workspaceID, actor, err := h.Scope(c)
	if err != nil {
		return h.Problem(c, err)
	}
	page, err := run(c.Context(), workspaceID, actor, limit)
	return h.answer(c, http.StatusOK, page, err)
}

// Shares.

type setShareBody struct {
	Role string `json:"role"`
}

type sharedParams struct {
	Cursor *string `json:"cursor"`
	Limit  *uint64 `json:"limit"`
}

func (h *Routes) itemAccess(c *httpx.Ctx) error {
	workspaceID, actor, itemID, err := h.pathScope(c, "item_id")
	if err != nil {
		return h.Problem(c, err)
	}
	access, err := h.store.Shares(c.Context(), workspaceID, actor, itemID)
	return h.answer(c, http.StatusOK, access, err)
}

func (h *Routes) setShare(c *httpx.Ctx) error {
	var body setShareBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	switch body.Role {
	case "editor", "commenter", "viewer":
	default:
		return invalidBody()
	}
	workspaceID, actor, itemID, err := h.pathScope(c, "item_id")
	if err != nil {
		return h.Problem(c, err)
	}
	userID, err := id.Parse(c.Path("user_id"))
	if err != nil {
		return h.Problem(c, invalid("user_id"))
	}
	role := ShareRole(body.Role)
	share, err := h.store.SetShare(c.Context(), workspaceID, actor, itemID, userID, &role, c.RequestID())
	if err == nil && share == nil {
		err = ErrNotFound
	}
	return h.answer(c, http.StatusOK, share, err)
}

func (h *Routes) removeShare(c *httpx.Ctx) error {
	workspaceID, actor, itemID, err := h.pathScope(c, "item_id")
	if err != nil {
		return h.Problem(c, err)
	}
	userID, err := parseID(c.Path("user_id"))
	if err != nil {
		return h.Problem(c, err)
	}
	_, err = h.store.SetShare(c.Context(), workspaceID, actor, itemID, userID, nil, c.RequestID())
	return h.answer(c, http.StatusNoContent, nil, err)
}

func (h *Routes) sharedWithMe(c *httpx.Ctx) error {
	var params sharedParams
	if err := c.DecodeQuery(&params); err != nil {
		return err
	}
	var limit uint64
	if params.Limit != nil {
		limit = *params.Limit
	}
	workspaceID, actor, err := h.Scope(c)
	if err != nil {
		return h.Problem(c, err)
	}
	page, err := h.store.SharedWithMe(c.Context(), workspaceID, actor, params.Cursor, limit)
	return h.answer(c, http.StatusOK, page, err)
}

// Admin.

type transferBody struct {
	To transferToBody `json:"to"`
}

// transferToBody is exactly one of the two.
type transferToBody struct {
	// A current non-guest member: the files go into a new folder in their My Drive.
	UserID *id.ID `json:"user_id"`
	// A shared drive of the workspace: the files go into its root.
	DriveID *id.ID `json:"drive_id"`
}

func (h *Routes) adminListDrives(c *httpx.Ctx) error {
	workspaceID, _, err := h.adminScope(c)
	if err != nil {
		return h.Problem(c, err)
	}
	drives, err := h.store.SharedDrives(c.Context(), workspaceID)
	return h.answer(c, http.StatusOK, listOf(drives), err)
}

func (h *Routes) adminListOrphans(c *httpx.Ctx) error {
	workspaceID, _, err := h.adminScope(c)
	if err != nil {
		return h.Problem(c, err)
	}
	orphans, err := h.store.Orphans(c.Context(), workspaceID)
	return h.answer(c, http.StatusOK, listOf(orphans), err)
}

func (h *Routes) adminTransferOrphan(c *httpx.Ctx) error {
	var body transferBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actor, err := h.adminScope(c)
	if err != nil {
		return h.Problem(c, err)
	}
	driveID, err := parseID(c.Path("drive_id"))
	if err != nil {
		return h.Problem(c, err)
	}
	if (body.To.UserID == nil) == (body.To.DriveID == nil) {
		return h.Problem(c, invalid("to"))
	}
	err = h.store.Transfer(c.Context(), workspaceID, actor, driveID,
		TransferTarget{User: body.To.UserID, Drive: body.To.DriveID}, c.RequestID())
	return h.answer(c, http.StatusNoContent, nil, err)
}

func (h *Routes) adminDeleteOrphan(c *httpx.Ctx) error {
	workspaceID, actor, err := h.adminScope(c)
	if err != nil {
		return h.Problem(c, err)
	}
	driveID, err := parseID(c.Path("drive_id"))
	if err != nil {
		return h.Problem(c, err)
	}
	err = h.store.DeleteOrphan(c.Context(), workspaceID, actor, driveID, c.RequestID())
	return h.answer(c, http.StatusNoContent, nil, err)
}
