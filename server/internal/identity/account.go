package identity

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Deleting your own account and changing its email.

const (
	meInstance            = "/api/v1/auth/me"
	changeEmailInstance   = "/api/v1/auth/me/email"
	confirmEmailInstance  = "/api/v1/auth/email-change/confirm"
	emailChangeLifetimeMs = 60 * 60 * 1_000
	// DeletedUserName is the name a deleted account shows wherever it authored something.
	DeletedUserName = "Deleted user"
)

// OwnedWorkspace is a workspace outside the trash that the account owns, which blocks deleting the account.
type OwnedWorkspace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

var (
	errRootAccount  = errors.New("the root account cannot be deleted")
	errInvalidToken = errors.New("the email change link is invalid, used or expired")
	errEmailTaken   = errors.New("another account has this email")
)

type ownsWorkspacesError struct{ workspaces []OwnedWorkspace }

func (e *ownsWorkspacesError) Error() string { return "the account owns workspaces" }

// EmailChanged is a confirmed email change.
type EmailChanged struct {
	UserID   id.ID
	OldEmail string
	NewEmail string
}

func (h *routes) registerAccount(r *httpx.Router) {
	r.Handle("DELETE /api/v1/auth/me", h.deleteAccount)
	r.Handle("POST /api/v1/auth/me/email", h.requestEmailChange)
	r.Handle("POST /api/v1/auth/email-change/confirm", h.confirmEmailChange)
}

// ownsWorkspacesProblem is the 409 owns_workspaces problem with its `workspaces` member.
type ownsWorkspacesProblem struct {
	httpx.Problem
	Workspaces []OwnedWorkspace `json:"workspaces"`
}

func (h *routes) deleteAccount(c *httpx.Ctx) error {
	var body struct {
		Email    string  `json:"email"`
		Password *string `json:"password"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	if NormalizeEmail(body.Email) != NormalizeEmail(s.User.Email) {
		return httpx.NewError(http.StatusUnprocessableEntity, "confirmation_mismatch", "Confirmation does not match",
			"Type your account's email to confirm.").WithInstance(meInstance)
	}
	if err := h.confirmIdentity(c, s, body.Password); err != nil {
		return err
	}
	err = h.store.DeleteAccount(c.Context(), s.User.ID, c.RequestID(), timestamp.Now())
	var owns *ownsWorkspacesError
	switch {
	case errors.Is(err, errRootAccount):
		return httpx.NewError(http.StatusConflict, "root_account", "Root account",
			"The root account cannot be deleted. Make another account the root user first.").WithInstance(meInstance)
	case errors.As(err, &owns):
		problem := httpx.NewProblem(http.StatusConflict, "owns_workspaces", "You own workspaces",
			"Delete the workspaces you own first.", meInstance, c.RequestID())
		body, err := httpx.MarshalJSON(ownsWorkspacesProblem{Problem: problem, Workspaces: owns.workspaces})
		if err != nil {
			return httpx.Internal(err)
		}
		c.W.Header().Set("Content-Type", "application/problem+json")
		c.W.WriteHeader(http.StatusConflict)
		_, _ = c.W.Write(body)
		return nil
	case err != nil:
		return httpx.Internal(err).WithInstance(meInstance)
	}
	if _, ok := h.cookieCredential(c); ok {
		c.W.Header().Set("Set-Cookie", h.Auth.Mode().ClearCookie())
	}
	return c.NoContent()
}

func (h *routes) requestEmailChange(c *httpx.Ctx) error {
	var body struct {
		Email    string  `json:"email"`
		Password *string `json:"password"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	email := trimSpace(body.Email)
	if !mailer.ValidAddress(email) {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_email", "Invalid email",
			"Enter a valid email address.").WithInstance(changeEmailInstance)
	}
	if NormalizeEmail(email) == NormalizeEmail(s.User.Email) {
		return httpx.NewError(http.StatusUnprocessableEntity, "same_email", "Same email",
			"This is already your email.").WithInstance(changeEmailInstance)
	}
	ctx := c.Context()
	m := h.mailerOn(ctx)
	if m == nil {
		return httpx.NewError(http.StatusConflict, "mail_unavailable", "Email is not set up",
			"This Orbit cannot send email, so the email cannot be changed. Ask an administrator.").
			WithInstance(changeEmailInstance)
	}
	if err := h.confirmIdentity(c, s, body.Password); err != nil {
		return err
	}
	taken, err := h.store.count(ctx, "SELECT COUNT(*) FROM users WHERE normalized_email = $1 AND id <> $2",
		NormalizeEmail(email), s.User.ID)
	if err != nil {
		return httpx.Internal(err).WithInstance(changeEmailInstance)
	}
	// The email limit, link and email run in the background, so a free address does not answer later than one
	// another account uses.
	if taken == 0 {
		userID, requestID := s.User.ID, c.RequestID()
		go func() {
			ctx := context.Background()
			allowed, err := h.accountEmailAllowed(ctx, email)
			if err != nil {
				slog.Warn("email change link not issued", "error", err)
				return
			}
			if !allowed {
				return
			}
			token := GenerateOpaqueToken()
			now := timestamp.Now()
			if err := h.store.StoreEmailChangeToken(ctx, userID, email, token, now+emailChangeLifetimeMs, requestID,
				now); err != nil {
				slog.Warn("email change link not issued", "error", err)
				return
			}
			m.SendLater(mailer.EmailChange(email, m.Link("/confirm-email?token="+token)))
		}()
	}
	return c.JSON(http.StatusAccepted, detailResponse{
		"We sent a link to the new address. Open it within 60 minutes to finish the change."})
}

func (h *routes) confirmEmailChange(c *httpx.Ctx) error {
	var body struct {
		Token string `json:"token"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	var keep *id.ID
	if s := h.Auth.Request(c.R); s != nil {
		keep = &s.ID
	}
	ctx := c.Context()
	changed, err := h.store.ConfirmEmailChange(ctx, body.Token, keep, c.RequestID(), timestamp.Now())
	switch {
	case errors.Is(err, errInvalidToken):
		return httpx.NewError(http.StatusBadRequest, "invalid_email_change_token", "Invalid link",
			"This link is invalid, used or expired. Ask for a new one in your account settings.").
			WithInstance(confirmEmailInstance)
	case errors.Is(err, errEmailTaken):
		return httpx.NewError(http.StatusConflict, "email_taken", "Email taken",
			"Another account has this email now. Choose another address.").WithInstance(confirmEmailInstance)
	case err != nil:
		return httpx.Internal(err).WithInstance(confirmEmailInstance)
	}
	if m := h.mailerOn(ctx); m != nil {
		m.SendLater(mailer.EmailChanged(changed.OldEmail, changed.NewEmail))
	}
	return c.OK(struct {
		Email string `json:"email"`
	}{changed.NewEmail})
}

// ---- repository ---------------------------------------------------------------------------------------------

// DeleteAccount erases the account in one global transaction (delete_account). The row stays, so authored
// records keep their author, now "Deleted user"; everything that signs in or holds personal data goes.
func (s *Store) DeleteAccount(ctx context.Context, userID id.ID, requestID string, now timestamp.Millis) error {
	// Open co-editing sockets re-check their access right away.
	defer hooks.RevalidateDocs(nil)
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var live int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM users WHERE id = $1 AND deleted_at IS NULL", userID).
		Scan(&live); err != nil {
		return err
	}
	if live == 0 {
		return errors.New("the account does not exist or was deleted")
	}
	var root int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM installation_state WHERE id = 1 AND root_user_id = $1",
		userID).Scan(&root); err != nil {
		return err
	}
	if root != 0 {
		return errRootAccount
	}
	owned, err := ownedWorkspaces(ctx, tx, userID)
	if err != nil {
		return err
	}
	if len(owned) > 0 {
		return &ownsWorkspacesError{owned}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM memberships WHERE user_id = $1 AND id NOT IN "+
		"(SELECT owner_membership_id FROM workspaces WHERE owner_membership_id IS NOT NULL)", userID); err != nil {
		return err
	}
	if err := hooks.RememberTrial(ctx, tx, userID); err != nil {
		return err
	}
	email := "deleted-" + userID.String() + "@deleted.invalid"
	if _, err := tx.ExecContext(ctx, "UPDATE users SET display_name = $1, email = $2, normalized_email = $2, "+
		"password_hash = $3, title = NULL, pronouns = NULL, timezone = NULL, bio = NULL, phone = NULL, "+
		"installation_admin = 0, email_verified_at = NULL, suspended_at = COALESCE(suspended_at, $4), "+
		"deleted_at = $4, version = version + 1, updated_at = $4 WHERE id = $5",
		DeletedUserName, email, NoPassword, now, userID); err != nil {
		return err
	}
	for _, statement := range []string{
		"DELETE FROM push_subscriptions WHERE user_id = $1",
		"DELETE FROM apns_devices WHERE user_id = $1",
		"DELETE FROM fcm_devices WHERE user_id = $1",
		"DELETE FROM sessions WHERE user_id = $1",
		"DELETE FROM recovery_tokens WHERE user_id = $1",
		"DELETE FROM email_change_tokens WHERE user_id = $1",
		"DELETE FROM user_totp WHERE user_id = $1",
		"DELETE FROM user_recovery_codes WHERE user_id = $1",
		"DELETE FROM user_passkeys WHERE user_id = $1",
		"DELETE FROM user_identities WHERE user_id = $1",
		"DELETE FROM oauth_requests WHERE user_id = $1",
		"DELETE FROM oauth_grants WHERE user_id = $1",
		"DELETE FROM user_avatars WHERE user_id = $1",
		"DELETE FROM user_status WHERE user_id = $1",
		"DELETE FROM user_shortcuts WHERE user_id = $1",
		"DELETE FROM user_home_layouts WHERE user_id = $1",
		"DELETE FROM notification_prefs WHERE user_id = $1",
		"DELETE FROM user_notes WHERE author_id = $1 OR subject_id = $1",
		"DELETE FROM member_profiles WHERE user_id = $1",
		"DELETE FROM view_preferences WHERE user_id = $1",
		"DELETE FROM page_favorites WHERE user_id = $1",
		"DELETE FROM page_visits WHERE user_id = $1",
		"DELETE FROM search_visits WHERE user_id = $1",
		"DELETE FROM saved_view_favorites WHERE user_id = $1",
		"DELETE FROM project_positions WHERE user_id = $1",
		"DELETE FROM notifications WHERE recipient_user_id = $1",
		// The assistant's private data. Conversations, with their messages and runs, are only marked deleted long
		// ago: the assistant's hourly purge deletes them in small batches, not under this transaction's lock.
		"UPDATE assistant_conversations SET deleted_at = 1 WHERE user_id = $1 AND (deleted_at IS NULL OR deleted_at > 1)",
		"DELETE FROM assistant_memories WHERE user_id = $1",
		"DELETE FROM assistant_files WHERE user_id = $1",
		"DELETE FROM assistant_automations WHERE user_id = $1",
		"DELETE FROM assistant_credentials WHERE user_id = $1",
		"DELETE FROM assistant_member_settings WHERE user_id = $1",
	} {
		if _, err := tx.ExecContext(ctx, statement, userID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE api_tokens SET revoked_at = $1 WHERE created_by = $2 "+
		"AND service_account_id IS NULL AND revoked_at IS NULL", now, userID); err != nil {
		return err
	}
	// workspace_export::expire_for_user with no workspace.
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_exports SET status = 'failed' WHERE requested_by = $1 "+
		"AND status IN ('queued', 'running')", userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_exports SET expires_at = $1 WHERE requested_by = $2 "+
		"AND expires_at > $1", now, userID); err != nil {
		return err
	}
	if err := global(ctx, tx, &userID, "account.deleted", audit.Success, "user", &userID, requestID, empty(),
		now); err != nil {
		return err
	}
	return tx.Commit()
}

func ownedWorkspaces(ctx context.Context, tx *sql.Tx, userID id.ID) ([]OwnedWorkspace, error) {
	rows, err := tx.QueryContext(ctx, "SELECT workspaces.id, workspaces.name FROM workspaces "+
		"JOIN memberships ON memberships.id = workspaces.owner_membership_id "+
		"WHERE memberships.user_id = $1 AND workspaces.deleted_at IS NULL ORDER BY workspaces.name, workspaces.id",
		userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var owned []OwnedWorkspace
	for rows.Next() {
		var w OwnedWorkspace
		if err := rows.Scan(&w.ID, &w.Name); err != nil {
			return nil, err
		}
		owned = append(owned, w)
	}
	return owned, rows.Err()
}

// StoreEmailChangeToken stores the link for changing the account's email, replacing an older request.
func (s *Store) StoreEmailChangeToken(ctx context.Context, userID id.ID, email, token string, expiresAt timestamp.Millis,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM email_change_tokens WHERE expires_at <= $1 OR user_id = $2",
		now, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO email_change_tokens (token_hash, user_id, email, normalized_email, "+
		"expires_at, created_at) VALUES ($1, $2, $3, $4, $5, $6)", tokenHash(token), userID, trimSpace(email),
		NormalizeEmail(email), expiresAt, now); err != nil {
		return err
	}
	if err := global(ctx, tx, &userID, "account.email_change_requested", audit.Success, "user", &userID, requestID,
		empty(), now); err != nil {
		return err
	}
	return tx.Commit()
}

// ConfirmEmailChange uses up an email change link and applies the change; keepSession stays signed in.
func (s *Store) ConfirmEmailChange(ctx context.Context, token string, keepSession *id.ID, requestID string,
	now timestamp.Millis) (EmailChanged, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return EmailChanged{}, err
	}
	defer tx.Rollback()
	var change EmailChanged
	err = tx.QueryRowContext(ctx, "SELECT email_change_tokens.user_id, email_change_tokens.email, users.email AS old_email "+
		"FROM email_change_tokens JOIN users ON users.id = email_change_tokens.user_id "+
		"WHERE email_change_tokens.token_hash = $1 AND email_change_tokens.expires_at > $2 "+
		"AND users.suspended_at IS NULL", tokenHash(token), now).Scan(&change.UserID, &change.NewEmail, &change.OldEmail)
	if errors.Is(err, sql.ErrNoRows) {
		return EmailChanged{}, errInvalidToken
	}
	if err != nil {
		return EmailChanged{}, err
	}
	applied, err := ApplyEmailChange(ctx, tx, change, keepSession, nil, requestID, now)
	if err != nil {
		return EmailChanged{}, err
	}
	if !applied {
		if _, err := tx.ExecContext(ctx, "DELETE FROM email_change_tokens WHERE user_id = $1", change.UserID); err != nil {
			return EmailChanged{}, err
		}
		if err := tx.Commit(); err != nil {
			return EmailChanged{}, err
		}
		return EmailChanged{}, errEmailTaken
	}
	return change, tx.Commit()
}

// ApplyEmailChange makes change.NewEmail the account's email, verified (apply_email_change). Pending email change
// and recovery links are deleted, and every session except keepSession is revoked. byAdmin is the admin who
// changed it, nil for the owner. False, having written nothing, when another account has the address.
func ApplyEmailChange(ctx context.Context, tx *sql.Tx, change EmailChanged, keepSession, byAdmin *id.ID,
	requestID string, now timestamp.Millis) (bool, error) {
	normalized := NormalizeEmail(change.NewEmail)
	var taken int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM users WHERE normalized_email = $1 AND id <> $2",
		normalized, change.UserID).Scan(&taken); err != nil {
		return false, err
	}
	if taken != 0 {
		return false, nil
	}
	if err := hooks.RememberTrial(ctx, tx, change.UserID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE users SET email = $1, normalized_email = $2, email_verified_at = $3, "+
		"version = version + 1, updated_at = $3 WHERE id = $4", change.NewEmail, normalized, now, change.UserID); err != nil {
		return false, err
	}
	var err error
	if keepSession != nil {
		_, err = tx.ExecContext(ctx, "UPDATE sessions SET revoked_at = $1 WHERE user_id = $2 AND id <> $3 "+
			"AND revoked_at IS NULL", now, change.UserID, *keepSession)
	} else {
		_, err = tx.ExecContext(ctx, "UPDATE sessions SET revoked_at = $1 WHERE user_id = $2 AND revoked_at IS NULL",
			now, change.UserID)
	}
	if err != nil {
		return false, err
	}
	for _, statement := range []string{
		"DELETE FROM email_change_tokens WHERE user_id = $1",
		"DELETE FROM recovery_tokens WHERE user_id = $1",
	} {
		if _, err := tx.ExecContext(ctx, statement, change.UserID); err != nil {
			return false, err
		}
	}
	if err := hooks.EnqueueCustomerEmails(ctx, tx, change.UserID, change.NewEmail, now); err != nil {
		return false, err
	}
	actor, changedBy := change.UserID, "self"
	if byAdmin != nil {
		actor, changedBy = *byAdmin, "admin"
	}
	if err := global(ctx, tx, &actor, "account.email_changed", audit.Success, "user", &change.UserID, requestID,
		map[string]any{"changed_by": changedBy}, now); err != nil {
		return false, err
	}
	return true, nil
}
