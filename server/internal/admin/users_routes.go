package admin

import (
	"errors"
	"net/http"
	"strings"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func (h *routes) registerUsers(r *httpx.Router) {
	r.Handle("GET /api/v1/admin/users", h.listUsers)
	r.Handle("GET /api/v1/admin/users/summary", h.userSummary)
	r.Handle("GET /api/v1/admin/update", h.updateStatus)
	r.Handle("GET /api/v1/admin/alerts", h.listAlerts)
	r.Handle("POST /api/v1/admin/alerts/{kind}/dismiss", h.dismissAlert)
	r.Handle("POST /api/v1/admin/users/{user_id}/suspension", h.setSuspension)
	r.Handle("POST /api/v1/admin/users/{user_id}/recovery-link", h.createRecoveryLink)
	r.Handle("POST /api/v1/admin/users/{user_id}/two-factor/reset", h.resetTwoFactor)
	r.Handle("PUT /api/v1/admin/users/{user_id}/email", h.changeEmail)
	r.Handle("PUT /api/v1/admin/users/{user_id}/admin", h.setInstanceAdmin)
}

func resourceNotFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "workspace_resource_not_found", "Workspace resource not found",
		"The requested workspace resource was not found.")
}

// userID is the session (401) and the path's user (404 workspace_resource_not_found), as authenticate and
// parse_id.
func (h *routes) userID(c *httpx.Ctx) (actor id.ID, sessionID id.ID, userID id.ID, err error) {
	s, err := h.Auth.Require(c)
	if err != nil {
		return actor, sessionID, userID, err
	}
	userID, err = httpx.ParseID(c.Path("user_id"), resourceNotFound())
	return s.User.ID, s.ID, userID, err
}

// accountProblem is admin_account_problem.
func accountProblem(err error) error {
	switch {
	case errors.Is(err, ErrForbidden):
		return httpx.NewError(http.StatusForbidden, "installation_admin_required", "Installation administrator required",
			"Only an instance admin may manage accounts.")
	case errors.Is(err, ErrUserNotFound):
		return httpx.NewError(http.StatusNotFound, "user_not_found", "User not found",
			"The requested global user was not found.")
	case errors.Is(err, ErrRootAccount):
		return httpx.NewError(http.StatusConflict, "root_account", "Root account",
			"Nobody can suspend or reset the root account, and only the root user can change other admins.")
	case errors.Is(err, ErrRootRequired):
		return httpx.NewError(http.StatusForbidden, "root_required", "Root user required",
			"Only the root user can choose instance admins.")
	case errors.Is(err, ErrOwnAccount):
		return httpx.NewError(http.StatusConflict, "own_account", "Own account",
			"Change your own password in your profile instead.")
	case errors.Is(err, ErrSuspended):
		return httpx.NewError(http.StatusConflict, "account_suspended", "Account suspended",
			"Reinstate the account before you create a recovery link.")
	case errors.Is(err, ErrDeleted):
		return httpx.NewError(http.StatusConflict, "account_deleted", "Account deleted",
			"The person deleted this account. It cannot be changed or reinstated.")
	case errors.Is(err, ErrSameEmail):
		return httpx.NewError(http.StatusUnprocessableEntity, "same_email", "Same email",
			"This is already the account's email.")
	case errors.Is(err, ErrEmailTaken):
		return httpx.NewError(http.StatusConflict, "email_taken", "Email taken", "Another account has this email.")
	}
	return httpx.Internal(err)
}

type suspensionBody struct {
	Suspended bool `json:"suspended"`
}

func (h *routes) setSuspension(c *httpx.Ctx) error {
	var body suspensionBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actor, _, userID, err := h.userID(c)
	if err != nil {
		return err
	}
	if err := h.accounts.SetSuspended(c.Context(), actor, userID, body.Suspended, c.RequestID(),
		timestamp.Now()); err != nil {
		return accountProblem(err)
	}
	return c.NoContent()
}

type adminUserQuery struct {
	// Part of the display name or email, ignoring case.
	Q      *string `json:"q"`
	Cursor *string `json:"cursor"`
	Limit  uint64  `json:"limit" default:""`
}

type page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor *id.ID `json:"next_cursor"`
}

// listUsers is the accounts on this instance in cursor pages.
func (h *routes) listUsers(c *httpx.Ctx) error {
	query := adminUserQuery{Limit: 50}
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	s, err := h.Auth.Require(c)
	if err != nil {
		return err
	}
	if err := h.requireAdmin(c.Context(), s.User.ID); err != nil {
		return err
	}
	var cursor *id.ID
	if query.Cursor != nil {
		parsed, err := id.Parse(*query.Cursor)
		if err != nil {
			return httpx.NewError(http.StatusBadRequest, "invalid_request", "Invalid request",
				"The request query is not valid for this endpoint.")
		}
		cursor = &parsed
	}
	users, next, err := h.accounts.ListUsers(c.Context(), query.Q, cursor, query.Limit)
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(page[AdminUser]{Items: users, NextCursor: next})
}

type userSummary struct {
	// Accounts, deleted accounts excluded.
	Users int64 `json:"users"`
	// Accounts active in the last day, week and month.
	Active ActiveUserCounts `json:"active"`
	// Workspaces by trial state; null on a self-hosted server, which has no trials.
	Trials *hooks.TrialCounts `json:"trials"`
}

// userSummary is the number of accounts and of ongoing and expired trials.
func (h *routes) userSummary(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	ctx := c.Context()
	users, err := h.accounts.CountUsers(ctx)
	if err != nil {
		return httpx.Internal(err)
	}
	active, err := h.accounts.ActiveUserCounts(ctx)
	if err != nil {
		return httpx.Internal(err)
	}
	trials, err := hooks.CountTrials(ctx)
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(userSummary{Users: users, Active: active, Trials: trials})
}

type updateStatus struct {
	// The version this server runs.
	CurrentVersion string `json:"current_version"`
	// The newer release; null when the server runs the latest one, the check is off or the CDN did not answer.
	LatestVersion *string `json:"latest_version"`
	// The GitHub release page of latest_version.
	ReleaseURL *string `json:"release_url"`
}

// updateStatus is whether a newer Orbit release is out.
func (h *routes) updateStatus(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	status := updateStatus{CurrentVersion: h.Version}
	if h.UpdateCheck != nil {
		if latest := h.UpdateCheck.NewerVersion(c.Context()); latest != "" {
			url := "https://github.com/coollabsio/orbit/releases/tag/v" + latest
			status.LatestVersion, status.ReleaseURL = &latest, &url
		}
	}
	return c.OK(status)
}

// listAlerts is the open alerts of this server, newest first. Installation admins only.
func (h *routes) listAlerts(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	alerts, err := h.Alerts.Open(c.Context())
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(alerts)
}

// dismissAlert ends an open alert. A problem that is still there opens it again.
func (h *routes) dismissAlert(c *httpx.Ctx) error {
	return withInstance("/api/v1/admin/alerts/dismiss", h.dismissAlertChecked(c))
}

func (h *routes) dismissAlertChecked(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	notFound := httpx.NewError(http.StatusNotFound, "alert_not_found", "Alert not found", "No open alert of this kind.")
	kind, ok := ParseAlertKind(c.Path("kind"))
	if !ok {
		return notFound
	}
	resolved, err := h.Alerts.TryResolve(c.Context(), kind)
	if err != nil {
		return httpx.Internal(err)
	}
	if !resolved {
		return notFound
	}
	return c.NoContent()
}

type instanceAdminBody struct {
	Admin bool `json:"admin"`
}

// setInstanceAdmin makes an account an instance admin, or takes that back. Root only.
func (h *routes) setInstanceAdmin(c *httpx.Ctx) error {
	var body instanceAdminBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actor, _, userID, err := h.userID(c)
	if err != nil {
		return err
	}
	if err := h.accounts.SetInstanceAdmin(c.Context(), actor, userID, body.Admin, c.RequestID(),
		timestamp.Now()); err != nil {
		return accountProblem(err)
	}
	return c.NoContent()
}

// accountNotice is who hears about an admin action on someone else's account: on Orbit Cloud (cloud) the person
// is always emailed, so the action needs a mail server; self-hosted, only when one is saved (m nil: none).
type accountNotice struct {
	cloud bool
	m     *mailer.Mailer
}

func (h *routes) accountNotice(c *httpx.Ctx, actorID id.ID) (accountNotice, error) {
	m := h.enabledMailer(c.Context())
	if !h.Billing {
		return accountNotice{m: m}, nil
	}
	if m != nil {
		return accountNotice{cloud: true, m: m}, nil
	}
	if err := h.requireAdmin(c.Context(), actorID); err != nil {
		return accountNotice{}, err
	}
	return accountNotice{}, httpx.NewError(http.StatusConflict, "smtp_required", "Mail server required",
		"Orbit Cloud emails the person about this change. Save a mail server in Admin → Settings first.")
}

// recoveryLink: self-hosted returns the link (201); Orbit Cloud emails it and returns where (202).
type recoveryLink struct {
	URL       *string          `json:"url,omitempty"`
	SentTo    *string          `json:"sent_to,omitempty"`
	ExpiresAt timestamp.Millis `json:"expires_at"`
}

// createRecoveryLink is a one-time password recovery link for another account. It lasts 30 minutes.
func (h *routes) createRecoveryLink(c *httpx.Ctx) error {
	const lifetimeMillis = 30 * 60 * 1000
	actor, _, userID, err := h.userID(c)
	if err != nil {
		return err
	}
	notice, err := h.accountNotice(c, actor)
	if err != nil {
		return err
	}
	token := identity.GenerateOpaqueToken()
	expiresAt := timestamp.Millis(timestamp.Now().Int64() + lifetimeMillis)
	email, err := h.accounts.IssueRecoveryToken(c.Context(), actor, userID, token, expiresAt, c.RequestID())
	if err != nil {
		return accountProblem(err)
	}
	url := h.PublicOrigin + "/recovery?token=" + token
	if notice.cloud {
		notice.m.SendLater(mailer.AdminRecovery(email, url))
		return c.JSON(http.StatusAccepted, recoveryLink{SentTo: &email, ExpiresAt: expiresAt})
	}
	return c.Created(recoveryLink{URL: &url, ExpiresAt: expiresAt})
}

// resetTwoFactor turns another account's two-factor sign-in off.
func (h *routes) resetTwoFactor(c *httpx.Ctx) error {
	actor, _, userID, err := h.userID(c)
	if err != nil {
		return err
	}
	notice, err := h.accountNotice(c, actor)
	if err != nil {
		return err
	}
	email, err := h.accounts.ResetTwoFactor(c.Context(), actor, userID, c.RequestID())
	if err != nil {
		return accountProblem(err)
	}
	if notice.cloud {
		notice.m.SendLater(mailer.TwoFactorReset(email))
	}
	return c.NoContent()
}

type adminEmailBody struct {
	// The new address.
	Email string `json:"email"`
}

// changeEmail changes an account's email at once, verified, with no confirmation email.
func (h *routes) changeEmail(c *httpx.Ctx) error {
	var body adminEmailBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actor, sessionID, userID, err := h.userID(c)
	if err != nil {
		return err
	}
	notice, err := h.accountNotice(c, actor)
	if err != nil {
		return err
	}
	email := strings.TrimSpace(body.Email)
	if !mailer.ValidAddress(email) {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_email", "Invalid email",
			"Enter a valid email address.")
	}
	var keep *id.ID
	if actor == userID {
		keep = &sessionID
	}
	changed, err := h.accounts.ChangeEmail(c.Context(), actor, userID, email, keep, c.RequestID(), timestamp.Now())
	if err != nil {
		return accountProblem(err)
	}
	if notice.m != nil {
		notice.m.SendLater(mailer.EmailChanged(changed.OldEmail, changed.NewEmail))
		if notice.cloud {
			notice.m.SendLater(mailer.EmailSetByAdmin(changed.NewEmail))
		}
	}
	return c.NoContent()
}
