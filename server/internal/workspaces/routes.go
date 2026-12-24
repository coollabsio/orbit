package workspaces

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/importpeople"
	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/password"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
	"github.com/coollabsio/orbit/server/internal/session"
)

// Routes holds what the workspace routes use besides the store (WorkspaceState).
type Routes struct {
	Auth  *session.Authenticator
	Store *Store
	// Sends invitation emails; nil sends none.
	Mailer *mailer.Mailer
	// The daily caps of invitation emails.
	RateLimits config.RateLimitConfig
	// Without a trailing slash.
	PublicOrigin string
	Passwords    *password.Executor
	// Open registration is throttled like sign-in, on every server of the database.
	Registration *identity.Throttler
	Identity     *identity.Store
	// Stores agents' profile pictures; nil: they cannot be uploaded.
	Uploads *files.UploadService
}

// Register adds the workspace routes of workspace_router that D2 owns: workspaces, members, roles, project grants,
// invitations and the audit logs. Storage, API tokens and the admin settings are mounted by their own packages.
func Register(r *httpx.Router, h *Routes) {
	h.PublicOrigin = strings.TrimRight(h.PublicOrigin, "/")
	const w = "/api/v1/workspaces/{workspace_id}"
	r.Handle("GET /api/v1/workspaces", h.list)
	r.Handle("POST /api/v1/workspaces", h.create)
	r.Handle("GET /api/v1/workspaces/trash", h.trash)
	r.Handle("POST /api/v1/workspaces/invitations/preview", h.previewInvitation)
	r.Handle("POST /api/v1/workspaces/invitations/accept", h.acceptInvitation)
	r.Handle("GET "+w, h.get)
	r.Handle("PATCH "+w, h.rename)
	r.Handle("DELETE "+w, h.delete)
	r.Handle("PUT "+w+"/task-properties", h.setTaskProperties)
	r.Handle("POST "+w+"/restore", h.restore)
	r.Handle("GET "+w+"/members", h.members)
	r.Handle("GET "+w+"/profile", h.ownProfile)
	r.Handle("PUT "+w+"/profile", h.putOwnProfile)
	r.Handle("DELETE "+w+"/profile", h.removeOwnProfile)
	r.Handle("GET "+w+"/profiles/{user_id}", h.profile)
	r.Handle("PUT "+w+"/profiles/{user_id}/note", h.putNote)
	r.Handle("PATCH "+w+"/members/{membership_id}", h.changeRole)
	r.Handle("DELETE "+w+"/members/{membership_id}", h.removeMember)
	r.Handle("PUT "+w+"/members/{membership_id}/custom-role", h.setCustomRole)
	r.Handle("POST "+w+"/agents", h.createAgent)
	r.Handle("PATCH "+w+"/agents/{user_id}", h.updateAgent)
	r.Handle("PUT "+w+"/agents/{user_id}/avatar", h.uploadAgentAvatar)
	r.Handle("DELETE "+w+"/agents/{user_id}/avatar", h.removeAgentAvatar)
	r.Handle("GET "+w+"/roles", h.roles)
	r.Handle("POST "+w+"/roles", h.createRole)
	r.Handle("PATCH "+w+"/roles/{role_id}", h.updateRole)
	r.Handle("DELETE "+w+"/roles/{role_id}", h.deleteRole)
	r.Handle("GET "+w+"/project-grants", h.projectGrants)
	r.Handle("PUT "+w+"/project-grants", h.setProjectGrant)
	r.Handle("DELETE "+w+"/project-grants/{project_id}/{user_id}", h.revokeProjectGrant)
	r.Handle("POST "+w+"/transfer-ownership", h.transferOwnership)
	r.Handle("GET "+w+"/invitations", h.invitations)
	r.Handle("POST "+w+"/invitations", h.invite)
	r.Handle("DELETE "+w+"/invitations/{invitation_id}", h.revokeInvitation)
	r.Handle("GET "+w+"/audit", h.audit)
	r.Handle("GET /api/v1/admin/audit", h.globalAudit)
	r.Handle("GET /api/v1/admin/audit/export", h.exportGlobalAudit)
}

// ---- request types -----------------------------------------------------------------------------------------

type nameBody struct {
	Name string `json:"name"`
}

type renameBody struct {
	Name            string `json:"name"`
	ExpectedVersion uint64 `json:"expected_version"`
}

type taskPropertiesBody struct {
	// Every built-in task property the workspace hides; the others show.
	Hidden []TaskProperty `json:"hidden"`
}

type pageQuery struct {
	Cursor *string `json:"cursor"`
	Limit  uint64  `json:"limit" default:"50"`
}

type mutationQuery struct {
	ExpectedVersion uint64 `json:"expected_version"`
}

type restoreBody struct {
	ExpectedVersion uint64 `json:"expected_version"`
}

type workspaceProfileBody struct {
	// Each part is optional; an empty or absent part stays empty in this workspace.
	Title    string `json:"title" default:""`
	Pronouns string `json:"pronouns" default:""`
	Bio      string `json:"bio" default:""`
	Phone    string `json:"phone" default:""`
}

type noteBody struct {
	// The note; an empty text removes it.
	Body string `json:"body"`
}

// roleBody is RoleBody: lowercase owner, admin, member or guest.
type roleBody policy.WorkspaceRole

func (r *roleBody) UnmarshalText(text []byte) error {
	role, ok := policy.ParseWorkspaceRole(string(text))
	if !ok {
		return fmt.Errorf("unknown role %q", text)
	}
	*r = roleBody(role)
	return nil
}

type roleChangeBody struct {
	Role            roleBody `json:"role"`
	ExpectedVersion uint64   `json:"expected_version"`
}

type roleCreateBody struct {
	// 1–40 characters after trimming; not Owner, Admin, Member or Guest.
	Name        string              `json:"name"`
	Permissions []policy.Permission `json:"permissions"`
	// What the role also grants in single projects.
	ProjectGrants []ProjectGrant `json:"project_grants" default:""`
}

type roleUpdateBody struct {
	ExpectedVersion uint64               `json:"expected_version"`
	Name            *string              `json:"name"`
	Permissions     *[]policy.Permission `json:"permissions"`
	// Replaces the role's project grants; absent: unchanged.
	ProjectGrants *[]ProjectGrant `json:"project_grants"`
}

type projectGrantBody struct {
	ProjectID string `json:"project_id"`
	UserID    string `json:"user_id"`
	// Replaces what the member holds directly in the project. Only project-scoped permissions.
	Permissions []policy.Permission `json:"permissions"`
}

type customRoleBody struct {
	// The custom role to give, or null to take the member's custom role away.
	RoleID          *string `json:"role_id"`
	ExpectedVersion uint64  `json:"expected_version"`
}

type transferBody struct {
	MembershipID      string `json:"membership_id"`
	ExpectedVersion   uint64 `json:"expected_version"`
	MembershipVersion uint64 `json:"membership_version"`
}

// deliveryBody is DeliveryBody: manual, or smtp (alias email).
type deliveryBody Delivery

func (d *deliveryBody) UnmarshalText(text []byte) error {
	switch string(text) {
	case "manual":
		*d = deliveryBody(DeliveryManual)
	case "smtp", "email":
		*d = deliveryBody(DeliverySMTP)
	default:
		return fmt.Errorf("unknown delivery %q", text)
	}
	return nil
}

type invitationBody struct {
	Email    string       `json:"email"`
	Role     roleBody     `json:"role"`
	Delivery deliveryBody `json:"delivery"`
	// The private channels a guest joins; required (one or more) for guest, refused for other roles.
	ConversationIDs []string `json:"conversation_ids" default:""`
}

type invitationResponse struct {
	Invitation Invitation `json:"invitation"`
	URL        *string    `json:"url,omitempty"`
}

type tokenBody struct {
	Token string `json:"token"`
}

type acceptBody struct {
	Token       string  `json:"token"`
	Email       *string `json:"email"`
	DisplayName *string `json:"display_name"`
	Password    *string `json:"password"`
}

type adminAuditQuery struct {
	WorkspaceID *string `json:"workspace_id"`
	Action      *string `json:"action"`
	Cursor      *string `json:"cursor"`
	Limit       uint64  `json:"limit" default:"50"`
}

// page is Page<T>.
type page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor *id.ID `json:"next_cursor"`
}

type rolesResponse struct {
	Items []Role `json:"items"`
	// The permissions a custom role may carry, in display order.
	GrantablePermissions []policy.Permission `json:"grantable_permissions"`
	// The grantable permissions that a role may also hold for single projects.
	ProjectPermissions []policy.Permission `json:"project_permissions"`
}

// ---- workspaces --------------------------------------------------------------------------------------------

func (h *Routes) list(c *httpx.Ctx) error {
	s, err := h.Auth.Require(c)
	if err != nil {
		return err
	}
	list, err := h.Store.List(c.Context(), s.User.ID)
	if err != nil {
		return h.problem(c, err)
	}
	return c.OK(list)
}

func (h *Routes) create(c *httpx.Ctx) error {
	var body nameBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.Auth.Require(c)
	if err != nil {
		return err
	}
	name, err := nonemptyName(body.Name)
	if err != nil {
		return err
	}
	workspace, err := h.Store.Create(c.Context(), s.User.ID, name, c.RequestID(), timestamp.Now())
	if err != nil {
		return h.problem(c, err)
	}
	return c.Created(workspace)
}

func (h *Routes) trash(c *httpx.Ctx) error {
	s, err := h.Auth.Require(c)
	if err != nil {
		return err
	}
	list, err := h.Store.Trash(c.Context(), s.User.ID)
	if err != nil {
		return h.problem(c, err)
	}
	return c.OK(list)
}

func (h *Routes) get(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	workspace, err := h.Store.Get(c.Context(), workspaceID, actorID)
	if err != nil {
		return h.problem(c, err)
	}
	return c.OK(workspace)
}

func (h *Routes) rename(c *httpx.Ctx) error {
	var body renameBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	name, err := nonemptyName(body.Name)
	if err != nil {
		return err
	}
	workspace, err := h.Store.Rename(c.Context(), workspaceID, actorID, name, body.ExpectedVersion, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return h.problem(c, err)
	}
	return c.OK(workspace)
}

func (h *Routes) setTaskProperties(c *httpx.Ctx) error {
	var body taskPropertiesBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	workspace, err := h.Store.SetHiddenTaskProperties(c.Context(), workspaceID, actorID, body.Hidden, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return h.problem(c, err)
	}
	return c.OK(workspace)
}

func (h *Routes) delete(c *httpx.Ctx) error {
	var query mutationQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	return h.setDeleted(c, true, query.ExpectedVersion)
}

func (h *Routes) restore(c *httpx.Ctx) error {
	var body restoreBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	return h.setDeleted(c, false, body.ExpectedVersion)
}

func (h *Routes) setDeleted(c *httpx.Ctx, deleted bool, expectedVersion uint64) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	if err := h.Store.SetDeleted(c.Context(), workspaceID, actorID, deleted, expectedVersion, c.RequestID(),
		timestamp.Now()); err != nil {
		return h.problem(c, err)
	}
	return c.NoContent()
}

// ---- members -----------------------------------------------------------------------------------------------

func (h *Routes) members(c *httpx.Ctx) error {
	query := pageQuery{Limit: 50}
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	cursor, err := optionalID(query.Cursor)
	if err != nil {
		return err
	}
	items, next, err := h.Store.Members(c.Context(), workspaceID, actorID, cursor, query.Limit)
	if err != nil {
		return h.problem(c, err)
	}
	return c.OK(page[Member]{Items: items, NextCursor: next})
}

func (h *Routes) profile(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		return err
	}
	profile, err := h.Store.Profile(c.Context(), workspaceID, actorID, userID)
	if err != nil {
		return h.problem(c, err)
	}
	return c.OK(profile)
}

func (h *Routes) ownProfile(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	profile, err := h.Store.OwnProfile(c.Context(), workspaceID, actorID)
	if err != nil {
		return h.problem(c, err)
	}
	return c.OK(profile)
}

func (h *Routes) putOwnProfile(c *httpx.Ctx) error {
	var body workspaceProfileBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	// The same rules as the account profile.
	anything := func(string) bool { return true }
	profile := WorkspaceProfile{Enabled: true}
	ok := true
	for _, part := range []struct {
		dst    **string
		sent   string
		max    int
		shaped func(string) bool
	}{
		{&profile.Title, body.Title, identity.MaxTitleChars, anything},
		{&profile.Pronouns, body.Pronouns, identity.MaxPronounsChars, anything},
		{&profile.Bio, body.Bio, identity.MaxBioChars, anything},
		{&profile.Phone, body.Phone, identity.MaxPhoneChars, identity.PhoneShaped},
	} {
		change, valid := identity.ProfilePart(&part.sent, part.max, part.shaped)
		ok = ok && valid
		*part.dst = change.Value
	}
	if !ok {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_profile", "Invalid profile",
			"The title may have 80 characters, the pronouns 40, the bio 500 and the phone number 32 (digits, spaces and + - ( ) . only).")
	}
	if err := h.Store.SetOwnProfile(c.Context(), workspaceID, actorID, profile, c.RequestID(), timestamp.Now()); err != nil {
		return h.problem(c, err)
	}
	return c.OK(profile)
}

func (h *Routes) removeOwnProfile(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	if err := h.Store.RemoveOwnProfile(c.Context(), workspaceID, actorID, c.RequestID(), timestamp.Now()); err != nil {
		return h.problem(c, err)
	}
	return c.NoContent()
}

// maxNoteChars is MAX_NOTE_CHARS.
const maxNoteChars = 1000

func (h *Routes) putNote(c *httpx.Ctx) error {
	var body noteBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		return err
	}
	note := strings.TrimSpace(body.Body)
	if utf8.RuneCountInString(note) > maxNoteChars {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_note", "Invalid note",
			"A note may have 1000 characters.")
	}
	if err := h.Store.SetNote(c.Context(), workspaceID, actorID, userID, note, timestamp.Now()); err != nil {
		return h.problem(c, err)
	}
	return c.NoContent()
}

func (h *Routes) changeRole(c *httpx.Ctx) error {
	var body roleChangeBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	membershipID, err := pathID(c, "membership_id")
	if err != nil {
		return err
	}
	if err := h.Store.ChangeRole(c.Context(), workspaceID, membershipID, actorID, policy.WorkspaceRole(body.Role),
		body.ExpectedVersion, c.RequestID(), timestamp.Now()); err != nil {
		return h.problem(c, err)
	}
	return c.NoContent()
}

func (h *Routes) removeMember(c *httpx.Ctx) error {
	var query mutationQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	membershipID, err := pathID(c, "membership_id")
	if err != nil {
		return err
	}
	if err := h.Store.RemoveMember(c.Context(), workspaceID, membershipID, actorID, query.ExpectedVersion,
		c.RequestID(), timestamp.Now()); err != nil {
		return h.problem(c, err)
	}
	return c.NoContent()
}

func (h *Routes) setCustomRole(c *httpx.Ctx) error {
	var body customRoleBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	membershipID, err := pathID(c, "membership_id")
	if err != nil {
		return err
	}
	roleID, err := optionalID(body.RoleID)
	if err != nil {
		return err
	}
	if err := h.Store.SetMemberCustomRole(c.Context(), workspaceID, actorID, membershipID, roleID,
		body.ExpectedVersion, c.RequestID(), timestamp.Now()); err != nil {
		return h.problem(c, err)
	}
	return c.NoContent()
}

func (h *Routes) transferOwnership(c *httpx.Ctx) error {
	var body transferBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	membershipID, err := httpx.ParseID(body.MembershipID, notFound())
	if err != nil {
		return err
	}
	if err := h.Store.TransferOwnership(c.Context(), workspaceID, membershipID, actorID, body.ExpectedVersion,
		body.MembershipVersion, c.RequestID(), timestamp.Now()); err != nil {
		return h.problem(c, err)
	}
	return c.NoContent()
}

// ---- roles and project grants ------------------------------------------------------------------------------

func (h *Routes) roles(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	items, err := h.Store.Roles(c.Context(), workspaceID, actorID)
	if err != nil {
		return h.problem(c, err)
	}
	grantable := policy.GrantablePermissions()
	project := []policy.Permission{}
	for _, permission := range grantable {
		if permission.IsProjectScoped() {
			project = append(project, permission)
		}
	}
	return c.OK(rolesResponse{Items: items, GrantablePermissions: grantable, ProjectPermissions: project})
}

func (h *Routes) createRole(c *httpx.Ctx) error {
	body := roleCreateBody{ProjectGrants: []ProjectGrant{}}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	role, err := h.Store.CreateRole(c.Context(), workspaceID, actorID, body.Name, body.Permissions, body.ProjectGrants,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return h.problem(c, err)
	}
	return c.Created(role)
}

func (h *Routes) updateRole(c *httpx.Ctx) error {
	var body roleUpdateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	roleID, err := pathID(c, "role_id")
	if err != nil {
		return err
	}
	role, err := h.Store.UpdateRole(c.Context(), workspaceID, actorID, roleID, RoleChanges{
		Name: body.Name, Permissions: body.Permissions, ProjectGrants: body.ProjectGrants,
	}, body.ExpectedVersion, c.RequestID(), timestamp.Now())
	if err != nil {
		return h.problem(c, err)
	}
	return c.OK(role)
}

func (h *Routes) deleteRole(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	roleID, err := pathID(c, "role_id")
	if err != nil {
		return err
	}
	if err := h.Store.DeleteRole(c.Context(), workspaceID, actorID, roleID, c.RequestID(), timestamp.Now()); err != nil {
		return h.problem(c, err)
	}
	return c.NoContent()
}

func (h *Routes) projectGrants(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	list, err := h.Store.ProjectGrants(c.Context(), workspaceID, actorID)
	if err != nil {
		return h.problem(c, err)
	}
	return c.OK(list)
}

func (h *Routes) setProjectGrant(c *httpx.Ctx) error {
	var body projectGrantBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	projectID, err := httpx.ParseID(body.ProjectID, notFound())
	if err != nil {
		return err
	}
	userID, err := httpx.ParseID(body.UserID, notFound())
	if err != nil {
		return err
	}
	if err := h.Store.SetProjectGrant(c.Context(), workspaceID, actorID, projectID, userID, body.Permissions,
		c.RequestID(), timestamp.Now()); err != nil {
		return h.problem(c, err)
	}
	return c.NoContent()
}

func (h *Routes) revokeProjectGrant(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		return err
	}
	if err := h.Store.RevokeProjectGrant(c.Context(), workspaceID, actorID, projectID, userID, c.RequestID(),
		timestamp.Now()); err != nil {
		return h.problem(c, err)
	}
	return c.NoContent()
}

// ---- invitations -------------------------------------------------------------------------------------------

func (h *Routes) invitations(c *httpx.Ctx) error {
	query := pageQuery{Limit: 50}
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	cursor, err := optionalID(query.Cursor)
	if err != nil {
		return err
	}
	items, next, err := h.Store.Invitations(c.Context(), workspaceID, actorID, cursor, query.Limit, timestamp.Now())
	if err != nil {
		return h.problem(c, err)
	}
	return c.OK(page[Invitation]{Items: items, NextCursor: next})
}

func (h *Routes) invite(c *httpx.Ctx) error {
	body := invitationBody{ConversationIDs: []string{}}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	if strings.TrimSpace(body.Email) == "" || !strings.Contains(body.Email, "@") {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_email", "Invalid email",
			"A valid invitation email address is required.")
	}
	conversationIDs := make([]id.ID, 0, len(body.ConversationIDs))
	for _, value := range body.ConversationIDs {
		conversationID, err := id.Parse(value)
		if err != nil {
			return h.problem(c, ErrGuestChannels)
		}
		conversationIDs = append(conversationIDs, conversationID)
	}
	delivery := Delivery(body.Delivery)
	ctx := c.Context()
	if delivery == DeliverySMTP && !h.mailEnabled(ctx) {
		return httpx.NewError(http.StatusConflict, "email_not_configured", "Email not configured",
			"Save a mail server in Admin → Settings first.")
	}
	invitation, token, err := h.Store.Invite(ctx, workspaceID, actorID, strings.TrimSpace(body.Email),
		policy.WorkspaceRole(body.Role), conversationIDs, delivery, c.RequestID(), timestamp.Now())
	if err != nil {
		return h.problem(c, err)
	}
	link := h.PublicOrigin + "/accept-invitation?token=" + token
	if delivery == DeliverySMTP {
		now := timestamp.Now()
		if err := h.sendInvitation(c, workspaceID, actorID, invitation, token, link, now); err != nil {
			// Nobody can use an invitation whose link never arrived: take it back, so the admin can retry.
			_ = h.Store.RevokeInvitation(ctx, workspaceID, invitation.ID, actorID, c.RequestID(), now)
			return err
		}
		return c.Created(invitationResponse{Invitation: invitation})
	}
	return c.Created(invitationResponse{Invitation: invitation, URL: &link})
}

func (h *Routes) mailEnabled(ctx context.Context) bool {
	if h.Mailer == nil {
		return false
	}
	enabled, err := h.Mailer.Enabled(ctx)
	return err == nil && enabled
}

// sendInvitation counts the email against the invitation quotas and sends it.
func (h *Routes) sendInvitation(c *httpx.Ctx, workspaceID, inviterID id.ID, invitation Invitation, token, link string,
	now timestamp.Millis) error {
	ctx := c.Context()
	// Counted after the invitation was made, so a member who may not invite cannot use up the workspace's emails.
	wait, err := identity.TakeEmailQuotaWait(ctx, h.Store.db, []identity.EmailQuota{
		{Scope: "invitation_workspace", Subject: workspaceID.String(), PerDay: h.RateLimits.InvitationEmailsPerWorkspacePerDay},
		{Scope: "invitation_inviter", Subject: inviterID.String(), PerDay: h.RateLimits.InvitationEmailsPerInviterPerDay},
	}, now)
	if err != nil {
		return httpx.Internal(err)
	}
	if wait > 0 {
		retryAfter(c, wait)
		return httpx.NewError(http.StatusTooManyRequests, "invitation_email_limit", "Invitation email limit reached",
			"This workspace or you sent the most invitation emails allowed in 24 hours. Try again later, or copy an "+
				"invitation link instead.")
	}
	workspaceName, channels := "Orbit", []string{}
	if preview, err := h.Store.PreviewInvitation(ctx, token, now); err == nil {
		workspaceName, channels = preview.WorkspaceName, preview.Channels
	}
	if err := h.Mailer.Send(ctx, mailer.Invitation(invitation.Email, workspaceName, channels, link)); err != nil {
		return emailFailed(c, err)
	}
	return nil
}

func emailFailed(c *httpx.Ctx, err error) error {
	c.Log().Warn("email could not be sent", "error", err.Error())
	// The SMTP server's own text stays in the log.
	var smtpErr *mailer.SMTPError
	var addressErr *mailer.AddressError
	cause := err.Error()
	switch {
	case errors.As(err, &smtpErr):
		cause = "the SMTP connection or delivery failed"
	case errors.As(err, &addressErr):
		cause = "an email address is invalid"
	}
	return httpx.NewError(http.StatusBadGateway, "email_failed", "Email failed",
		"The email could not be sent: "+cause)
}

func (h *Routes) revokeInvitation(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	invitationID, err := pathID(c, "invitation_id")
	if err != nil {
		return err
	}
	if err := h.Store.RevokeInvitation(c.Context(), workspaceID, invitationID, actorID, c.RequestID(),
		timestamp.Now()); err != nil {
		return h.problem(c, err)
	}
	return c.NoContent()
}

func (h *Routes) previewInvitation(c *httpx.Ctx) error {
	c.W.Header().Set("Cache-Control", "no-store")
	var body tokenBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	preview, err := h.Store.PreviewInvitation(c.Context(), body.Token, timestamp.Now())
	if err != nil {
		return h.problem(c, err)
	}
	return c.OK(preview)
}

func (h *Routes) acceptInvitation(c *httpx.Ctx) error {
	var body acceptBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	ctx := c.Context()
	if _, _, ok := h.Auth.Mode().Credential(c.R.Header); ok {
		s, err := h.Auth.Require(c)
		if err != nil {
			return err
		}
		accepted, err := h.Store.AcceptInvitation(ctx, body.Token, s.User.ID, s.User.Email, c.RequestID(),
			timestamp.Now())
		if err != nil {
			return h.problem(c, err)
		}
		importpeople.MapJoinedMember(ctx, h.Store.db, accepted.MembershipID, c.RequestID())
		return c.OK(accepted)
	}
	if body.Email == nil || body.DisplayName == nil || body.Password == nil {
		return invalidRegistration()
	}
	email, displayName := *body.Email, *body.DisplayName
	if strings.TrimSpace(email) == "" || !strings.Contains(email, "@") || strings.TrimSpace(displayName) == "" {
		return invalidRegistration()
	}
	ip := netip.IPv4Unspecified()
	if c.Info.ClientIP.IsValid() {
		ip = c.Info.ClientIP.Unmap()
	}
	reservation, wait := h.Registration.Reserve(ctx, email, ip, timestamp.Now())
	if wait > 0 {
		retryAfter(c, wait)
		return httpx.NewError(http.StatusTooManyRequests, "invitation_registration_throttled", "Too many attempts",
			"Too many invitation registration attempts were made. Try again later.")
	}
	if err := h.Store.ValidateInvitedRegistration(ctx, body.Token, email, c.RequestID(), timestamp.Now()); err != nil {
		h.Registration.Failure(ctx, reservation, timestamp.Now())
		return h.problem(c, err)
	}
	hash, err := h.Passwords.Hash(ctx, *body.Password)
	if err != nil {
		h.Registration.Failure(ctx, reservation, timestamp.Now())
		return passwordProblem(err)
	}
	acceptance, issued, err := h.Store.RegisterInvitedAccount(ctx, body.Token, strings.TrimSpace(email),
		strings.TrimSpace(displayName), hash, c.RequestID(), timestamp.Now())
	if err != nil {
		h.Registration.Failure(ctx, reservation, timestamp.Now())
		return h.problem(c, err)
	}
	h.Registration.Success(ctx, reservation)
	importpeople.MapJoinedMember(ctx, h.Store.db, acceptance.MembershipID, c.RequestID())
	remaining := max(issued.AbsoluteExpiresAt.Int64()-timestamp.Now().Int64(), 0)
	c.W.Header().Set("Set-Cookie", h.Auth.Mode().Cookie(issued.Token, uint64((remaining+999)/1000)))
	return c.Created(acceptance)
}

func invalidRegistration() error {
	return httpx.NewError(http.StatusUnprocessableEntity, "invalid_registration", "Invalid registration",
		"Email, display name, and a valid password are required.")
}

func passwordProblem(err error) error {
	switch {
	case errors.Is(err, password.ErrInvalidLength):
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_password", "Invalid password",
			"Password must contain between 12 and 128 characters.")
	case errors.Is(err, password.ErrCommonPassword):
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_password", "Invalid password",
			"Choose a password that is not commonly used.")
	}
	return httpx.Internal(err)
}

// ---- audit -------------------------------------------------------------------------------------------------

func (h *Routes) audit(c *httpx.Ctx) error {
	query := pageQuery{Limit: 50}
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	cursor, err := optionalID(query.Cursor)
	if err != nil {
		return err
	}
	items, next, err := h.Store.Audit(c.Context(), workspaceID, actorID, cursor, query.Limit)
	if err != nil {
		return h.problem(c, err)
	}
	return c.OK(page[audit.Event]{Items: items, NextCursor: next})
}

// adminAudit is the signed-in installation administrator and the parsed filter of an admin audit request.
func (h *Routes) adminAudit(c *httpx.Ctx) (query adminAuditQuery, workspaceID, cursor *id.ID, err error) {
	query = adminAuditQuery{Limit: 50}
	if err = c.DecodeQuery(&query); err != nil {
		return
	}
	s, err := h.Auth.Require(c)
	if err != nil {
		return
	}
	admin, err := h.Identity.IsInstallationAdmin(c.Context(), s.User.ID)
	if err != nil {
		err = httpx.Internal(err)
		return
	}
	if !admin {
		err = httpx.NewError(http.StatusForbidden, "installation_admin_required", "Installation administrator required",
			"Only an installation administrator may do this.")
		return
	}
	if workspaceID, err = optionalID(query.WorkspaceID); err != nil {
		return
	}
	cursor, err = optionalID(query.Cursor)
	return
}

func (h *Routes) globalAudit(c *httpx.Ctx) error {
	query, workspaceID, cursor, err := h.adminAudit(c)
	if err != nil {
		return err
	}
	items, next, err := audit.ListGlobal(c.Context(), h.Store.db.Pool(), workspaceID, query.Action, cursor,
		pageSize(query.Limit))
	if err != nil {
		return h.problem(c, err)
	}
	return c.OK(page[audit.Event]{Items: items, NextCursor: next})
}

// exportGlobalAudit streams the filtered audit log as CSV, one page per read.
func (h *Routes) exportGlobalAudit(c *httpx.Ctx) error {
	query, workspaceID, cursor, err := h.adminAudit(c)
	if err != nil {
		return err
	}
	ctx := c.Context()
	q := h.Store.db.Pool()
	limit := pageSize(query.Limit)
	items, next, err := audit.ListGlobal(ctx, q, workspaceID, query.Action, cursor, limit)
	if err != nil {
		return h.problem(c, err)
	}
	c.W.Header().Set("Content-Type", "text/csv; charset=utf-8")
	c.W.WriteHeader(http.StatusOK)
	if _, err := c.W.Write([]byte(auditCSVPage(items, true))); err != nil {
		return nil
	}
	flush(c.W)
	for next != nil {
		items, next, err = audit.ListGlobal(ctx, q, workspaceID, query.Action, next, limit)
		if err != nil {
			// The status is sent, so the stream just ends early.
			c.Log().Warn("audit export failed", "error", err.Error())
			panic(http.ErrAbortHandler)
		}
		if _, err := c.W.Write([]byte(auditCSVPage(items, false))); err != nil {
			return nil
		}
		flush(c.W)
	}
	return nil
}

func flush(w http.ResponseWriter) {
	_ = http.NewResponseController(w).Flush()
}

func auditCSVPage(events []audit.Event, header bool) string {
	var csv strings.Builder
	if header {
		csv.WriteString("id,workspace_id,actor_id,action,outcome,resource_type,resource_id,request_id,occurred_at\n")
	}
	optional := func(value *id.ID) string {
		if value == nil {
			return ""
		}
		return value.String()
	}
	for _, event := range events {
		fields := []string{event.ID.String(), optional(event.WorkspaceID), optional(event.ActorID), event.Action,
			event.Outcome, event.ResourceType, optional(event.ResourceID), event.RequestID, event.OccurredAt.String()}
		for i, field := range fields {
			if i > 0 {
				csv.WriteByte(',')
			}
			csv.WriteString(csvField(field))
		}
		csv.WriteByte('\n')
	}
	return csv.String()
}

// csvField quotes a field; a field that a spreadsheet would run as a formula gets a leading quote.
func csvField(value string) string {
	if value != "" && strings.ContainsRune("=+-@", rune(value[0])) {
		value = "'" + value
	}
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

// ---- helpers -----------------------------------------------------------------------------------------------

// scope is the signed-in user (401 first) and the workspace of the path.
func (h *Routes) scope(c *httpx.Ctx) (workspaceID, actorID id.ID, err error) {
	s, err := h.Auth.Require(c)
	if err != nil {
		return id.ID{}, id.ID{}, err
	}
	workspaceID, err = pathID(c, "workspace_id")
	return workspaceID, s.User.ID, err
}

func pathID(c *httpx.Ctx, name string) (id.ID, error) {
	return httpx.ParseID(c.Path(name), notFound())
}

// optionalID parses an optional id of the query or body; a bad one is 400 (optional_id).
func optionalID(value *string) (*id.ID, error) {
	if value == nil {
		return nil, nil
	}
	parsed, err := id.Parse(*value)
	if err != nil {
		return nil, httpx.NewError(http.StatusBadRequest, "invalid_request", "Invalid request",
			"The request query is not valid for this endpoint.")
	}
	return &parsed, nil
}

func nonemptyName(value string) (string, error) {
	name := strings.TrimSpace(value)
	if name == "" || utf8.RuneCountInString(name) > 200 {
		return "", httpx.NewError(http.StatusUnprocessableEntity, "invalid_workspace_name", "Invalid workspace name",
			"Workspace names must contain between 1 and 200 characters.")
	}
	return name, nil
}

func retryAfter(c *httpx.Ctx, wait time.Duration) {
	c.W.Header().Set("Retry-After", strconv.FormatInt(max(int64(wait/time.Second), 1), 10))
}

func notFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "workspace_resource_not_found", "Workspace resource not found",
		"The requested workspace resource was not found.")
}

// problem maps a store error to its response (workspace_problem).
func (h *Routes) problem(c *httpx.Ctx, err error) error {
	var invalid *InvalidRoleError
	var conflict *VersionConflictError
	var limit *OwnedWorkspaceLimitError
	var trial *hooks.TrialLimitReached
	switch {
	case errors.Is(err, ErrNotFound):
		return notFound()
	case errors.Is(err, ErrForbidden):
		return httpx.NewError(http.StatusForbidden, "workspace_action_forbidden", "Workspace action forbidden",
			"Your workspace role does not permit this action.")
	case errors.Is(err, ErrTransferRequired):
		return httpx.NewError(http.StatusConflict, "ownership_transfer_required", "Ownership transfer required",
			"Transfer workspace ownership before altering or removing the owner.")
	case errors.Is(err, ErrTransferUnavailable):
		return httpx.NewError(http.StatusConflict, "transfer_unavailable", "Transfer unavailable",
			"Ownership transfer is not available on Orbit Cloud yet.")
	case errors.Is(err, ErrInvalidInvitation):
		return httpx.NewError(http.StatusNotFound, "invitation_not_found", "Invitation not found",
			"The invitation is invalid, expired, or no longer pending.")
	case errors.Is(err, ErrEmailMismatch):
		return httpx.NewError(http.StatusForbidden, "invitation_email_mismatch", "Invitation email mismatch",
			"Sign in with the account matching the invitation email.")
	case errors.Is(err, ErrRegistrationRequiresSignIn):
		return httpx.NewError(http.StatusUnauthorized, "authentication_required", "Authentication required",
			"The invited account already exists. Sign in to accept this invitation.")
	case errors.Is(err, ErrGuestChannels):
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_guest_channels", "Invalid guest channels",
			"A guest needs one or more open private channels that you manage; other roles take none.")
	case errors.Is(err, ErrConflict):
		return httpx.NewError(http.StatusConflict, "workspace_conflict", "Workspace conflict",
			"The workspace operation conflicts with its current state.")
	case errors.As(err, &invalid):
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_role", "Invalid role", invalid.Detail)
	case errors.Is(err, ErrAgentNameTaken):
		return httpx.NewError(http.StatusConflict, "agent_name_taken", "Name taken",
			"An integration in this workspace already uses this name. Choose another name.")
	case errors.Is(err, ErrRoleNameTaken):
		return httpx.NewError(http.StatusConflict, "role_name_taken", "Role name taken",
			"A role with that name exists in this workspace.")
	case errors.As(err, &conflict):
		current := int64(conflict.Current)
		instance := c.Instance()
		e := httpx.NewError(http.StatusConflict, "conflict", "Conflict",
			"The resource changed after it was read. Refresh and retry.")
		e.Conflict = &httpx.Conflict{CurrentVersion: &current, Refresh: &instance}
		return e
	case errors.As(err, &limit):
		noun := "workspaces"
		if limit.Limit == 1 {
			noun = "workspace"
		}
		return httpx.NewError(http.StatusConflict, "workspace_limit_reached", "Workspace limit reached",
			fmt.Sprintf("An account can own at most %d %s, and this account already owns that many. Delete a "+
				"workspace you own, or ask the administrator of this Orbit for a higher limit.", limit.Limit, noun))
	case errors.As(err, &trial):
		return httpx.NewError(http.StatusPaymentRequired, "trial_limit_reached", "Trial limit reached", trial.Detail())
	}
	return httpx.Internal(err)
}
