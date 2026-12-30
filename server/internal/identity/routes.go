package identity

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/password"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

const (
	genericLoginDetail    = "Email or password is incorrect."
	genericRecoveryDetail = "Contact your installation administrator to request a password recovery link."
	emailedRecoveryDetail = "If an account exists for that address, we sent a link to set a new password."
)

// Options are what the auth routes need besides the database (AuthState).
type Options struct {
	Auth *session.Authenticator
	// Mailer sends registration and recovery links; nil sends nothing.
	Mailer     *mailer.Mailer
	RateLimits config.RateLimitConfig
	// AppKey encrypts authenticator app secrets and signs socket tickets; nil: those features are off.
	AppKey *[32]byte
	// Uploads stores profile pictures; nil: they cannot be uploaded or read.
	Uploads        *files.UploadService
	BillingEnabled bool
	// PublicOrigin is where people open Orbit (passkeys, provider callbacks).
	PublicOrigin string
	// NativeRedirects are ORBIT_DEV_NATIVE_REDIRECTS.
	NativeRedirects []string
	// Version is the release this server runs (auth options).
	Version string
	// ProviderEndpoints points Google and GitHub elsewhere (tests); nil is production.
	ProviderEndpoints *ProviderEndpoints
}

// routes is AuthState.
type routes struct {
	Options
	store     *Store
	settings  *instance.Store
	pending   *PendingStore
	throttler *Throttler
	passwords *password.Executor
	dummyHash string
	passkeys  *passkeyService
	providers *providerService
}

// Register adds the auth routes (auth_router).
func Register(r *httpx.Router, store *Store, options Options) {
	passwords := password.NewService()
	executor, err := password.NewExecutor(passwords, 2)
	if err != nil {
		panic(err)
	}
	dummy, err := passwords.Hash("not a real account password")
	if err != nil {
		panic(err)
	}
	h := &routes{Options: options, store: store, settings: instance.NewStore(store.db),
		pending: NewPendingStore(store.db), throttler: NewThrottler("login", store.db), passwords: executor,
		dummyHash: dummy}
	h.passkeys = newPasskeyService(options.PublicOrigin)
	h.providers = newProviderService(h)

	r.Handle("GET /api/v1/setup/status", h.setupStatus)
	r.Handle("POST /api/v1/setup/complete", h.setupComplete)
	r.Handle("POST /api/v1/auth/login", h.login)
	r.Handle("POST /api/v1/auth/login/two-factor", h.loginSecondFactor)
	r.Handle("GET /api/v1/auth/two-factor", h.getTwoFactor)
	r.Handle("POST /api/v1/auth/two-factor/totp/setup", h.setupTOTP)
	r.Handle("POST /api/v1/auth/two-factor/totp/enable", h.enableTOTP)
	r.Handle("POST /api/v1/auth/two-factor/disable", h.disableTwoFactor)
	r.Handle("POST /api/v1/auth/two-factor/recovery-codes", h.regenerateRecoveryCodes)
	r.Handle("POST /api/v1/auth/logout", h.logout)
	r.Handle("POST /api/v1/auth/socket-ticket", h.socketTicket)
	r.Handle("GET /api/v1/auth/me", h.me)
	r.Handle("PATCH /api/v1/auth/me", h.updateMe)
	r.Handle("PUT /api/v1/auth/status", h.putStatus)
	r.Handle("GET /api/v1/auth/shortcuts", h.getShortcuts)
	r.Handle("PUT /api/v1/auth/shortcuts", h.putShortcuts)
	r.Handle("GET /api/v1/auth/home-layout", h.getHomeLayout)
	r.Handle("PUT /api/v1/auth/home-layout", h.putHomeLayout)
	r.Handle("POST /api/v1/auth/password", h.changePassword)
	r.Handle("GET /api/v1/auth/options", h.authOptions)
	r.Handle("POST /api/v1/auth/register/request", h.registrationRequest)
	r.Handle("POST /api/v1/auth/register/complete", h.registrationComplete)
	r.Handle("POST /api/v1/auth/recovery/request", h.recoveryRequest)
	r.Handle("POST /api/v1/auth/recovery/complete", h.recoveryComplete)
	r.Handle("GET /api/v1/auth/sessions", h.listSessions)
	r.Handle("DELETE /api/v1/auth/sessions/{id}", h.revokeSession)
	h.registerMore(r)
}

// ---- shared helpers ----------------------------------------------------------------------------------------

func (h *routes) authenticate(c *httpx.Ctx) (*session.Session, error) { return h.Auth.Require(c) }

func clientIP(c *httpx.Ctx) netip.Addr {
	if ip := c.Info.ClientIP; ip.IsValid() {
		return ip.Unmap()
	}
	return netip.IPv4Unspecified()
}

func throttled(c *httpx.Ctx, delay time.Duration) error {
	c.W.Header().Set("Retry-After", strconv.FormatInt(max(int64(delay/time.Second), 1), 10))
	return httpx.NewError(http.StatusTooManyRequests, "authentication_throttled", "Too many attempts",
		"Too many authentication attempts were made. Try again later.")
}

func invalidCredentials(detail string) *httpx.Error {
	return httpx.NewError(http.StatusUnauthorized, "invalid_credentials", "Authentication failed", detail)
}

func busy() *httpx.Error {
	return httpx.NewError(http.StatusServiceUnavailable, "authentication_busy", "Too many sign-ins in progress",
		"Too many sign-ins are in progress. Try again in a few minutes.")
}

func passwordProblem(err error) *httpx.Error {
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

func lastSignInMethod() *httpx.Error {
	return httpx.NewError(http.StatusConflict, "last_sign_in_method", "Last sign-in method",
		"This is the only way to sign in to your account. Add a password, a passkey or another connected account first.")
}

// maxAgeUntil is the cookie Max-Age (seconds, rounded up) of a session that ends at expiresAt.
func maxAgeUntil(expiresAt timestamp.Millis) uint64 {
	remaining := max(expiresAt.Int64()-timestamp.Now().Int64(), 0)
	return uint64((remaining + 999) / 1000)
}

func (h *routes) setSessionCookie(c *httpx.Ctx, token string, absoluteExpiresAt timestamp.Millis) {
	c.W.Header().Set("Set-Cookie", h.Auth.Mode().Cookie(token, maxAgeUntil(absoluteExpiresAt)))
}

// cookieCredential is the session token of the request's cookie, if it carries one.
func (h *routes) cookieCredential(c *httpx.Ctx) (string, bool) {
	token, fromCookie, ok := h.Auth.Mode().Credential(c.R.Header)
	return token, ok && fromCookie
}

// AvatarURL is where a user's profile picture is served; nil while there is none.
func AvatarURL(userID id.ID, updatedAt *int64) *string {
	if updatedAt == nil {
		return nil
	}
	url := "/api/v1/users/" + userID.String() + "/avatar?v=" + strconv.FormatInt(*updatedAt, 10)
	return &url
}

// AuthUserResponse is the signed-in user as the web app reads it.
type AuthUserResponse struct {
	ID                string     `json:"id"`
	Email             string     `json:"email"`
	DisplayName       string     `json:"display_name"`
	InstallationAdmin bool       `json:"installation_admin"`
	Root              bool       `json:"root"`
	HasPassword       bool       `json:"has_password"`
	AvatarURL         *string    `json:"avatar_url"`
	Status            UserStatus `json:"status"`
	ProfileFields
}

func (h *routes) userResponse(ctx context.Context, user User) (*AuthUserResponse, error) {
	admin, err := h.store.IsInstallationAdmin(ctx, user.ID)
	if err != nil {
		return nil, httpx.Internal(err)
	}
	root, err := h.store.IsRoot(ctx, user.ID)
	if err != nil {
		return nil, httpx.Internal(err)
	}
	avatar, err := h.store.AvatarUpdatedAt(ctx, user.ID)
	if err != nil {
		return nil, httpx.Internal(err)
	}
	status, err := h.store.Status(ctx, user.ID, timestamp.Now())
	if err != nil {
		return nil, httpx.Internal(err)
	}
	profile, err := h.store.ProfileFields(ctx, user.ID)
	if err != nil {
		return nil, httpx.Internal(err)
	}
	hasPassword, err := h.store.HasPassword(ctx, user.ID)
	if err != nil {
		return nil, httpx.Internal(err)
	}
	return &AuthUserResponse{ID: user.ID.String(), Email: user.Email, DisplayName: user.DisplayName,
		InstallationAdmin: admin, Root: root, HasPassword: hasPassword, AvatarURL: AvatarURL(user.ID, avatar),
		Status: status, ProfileFields: profile}, nil
}

// LoginResponse is the answer to a finished sign-in.
type LoginResponse struct {
	User      AuthUserResponse `json:"user"`
	SessionID string           `json:"session_id"`
	// Only for native clients (requests without Origin).
	SessionToken *string `json:"session_token,omitempty"`
}

// signedIn answers a sign-in that created session: the user and the session, as a cookie (browsers send Origin)
// or as a token in the body. Nothing here may fail: a failed read leaves the part at its default.
func (h *routes) signedIn(c *httpx.Ctx, user User, s IssuedSession) error {
	ctx := c.Context()
	avatar, _ := h.store.AvatarUpdatedAt(ctx, user.ID)
	status, err := h.store.Status(ctx, user.ID, timestamp.Now())
	if err != nil {
		status = UserStatus{Presence: Online}
	}
	profile, _ := h.store.ProfileFields(ctx, user.ID)
	admin, _ := h.store.IsInstallationAdmin(ctx, user.ID)
	root, _ := h.store.IsRoot(ctx, user.ID)
	hasPassword, err := h.store.HasPassword(ctx, user.ID)
	if err != nil {
		hasPassword = true
	}
	response := LoginResponse{User: AuthUserResponse{ID: user.ID.String(), Email: user.Email,
		DisplayName: user.DisplayName, InstallationAdmin: admin, Root: root, HasPassword: hasPassword,
		AvatarURL: AvatarURL(user.ID, avatar), Status: status, ProfileFields: profile}, SessionID: s.ID.String()}
	if c.R.Header.Get("Origin") != "" {
		h.setSessionCookie(c, s.Token, s.AbsoluteExpiresAt)
	} else {
		response.SessionToken = &s.Token
	}
	return c.OK(response)
}

func userOf(s *session.Session) User {
	return User{ID: s.User.ID, Email: s.User.Email, DisplayName: s.User.DisplayName}
}

// ---- setup -------------------------------------------------------------------------------------------------

type setupResponse struct {
	UserID    string `json:"user_id"`
	SessionID string `json:"session_id"`
}

func (h *routes) setupStatus(c *httpx.Ctx) error {
	complete, err := h.store.SetupComplete(c.Context())
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(map[string]bool{"complete": complete})
}

func invalidSetupToken() *httpx.Error {
	return httpx.NewError(http.StatusUnauthorized, "invalid_setup_token", "Invalid setup token",
		"The setup token is invalid or expired.")
}

func (h *routes) setupComplete(c *httpx.Ctx) error {
	var body struct {
		Token       string `json:"token"`
		Email       string `json:"email"`
		DisplayName string `json:"display_name"`
		Password    string `json:"password"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	ctx := c.Context()
	valid, err := h.store.SetupTokenValid(ctx, body.Token, timestamp.Now())
	if err != nil {
		return httpx.Internal(err)
	}
	if !valid {
		if err := h.store.RecordSecurityEvent(ctx, nil, "setup.complete", audit.Failure, "installation", nil,
			c.RequestID(), map[string]any{"reason": "invalid_token"}, timestamp.Now()); err != nil {
			return httpx.Internal(err)
		}
		return invalidSetupToken()
	}
	hash, err := h.passwords.Hash(ctx, body.Password)
	if err != nil {
		return passwordProblem(err)
	}
	userID, s, err := h.store.CompleteSetupAudited(ctx, RootAccountRequest{Token: body.Token, Email: body.Email,
		DisplayName: body.DisplayName, PasswordHash: hash}, c.RequestID(), timestamp.Now())
	switch {
	case errors.Is(err, ErrSetupComplete):
		return httpx.NewError(http.StatusConflict, "setup_unavailable", "Setup unavailable",
			"This installation has already been initialized.")
	case errors.Is(err, ErrInvalidSetupToken):
		return invalidSetupToken()
	case err != nil:
		return httpx.Internal(err)
	}
	h.setSessionCookie(c, s.Token, s.AbsoluteExpiresAt)
	return c.Created(setupResponse{UserID: userID.String(), SessionID: s.ID.String()})
}

// ---- sign-in and sign-out ----------------------------------------------------------------------------------

func (h *routes) login(c *httpx.Ctx) error {
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	ctx := c.Context()
	reservation, delay := h.throttler.Reserve(ctx, body.Email, clientIP(c), timestamp.Now())
	if delay != 0 {
		if err := h.store.RecordSecurityEvent(ctx, nil, "authentication.throttled", audit.Failure, "authentication",
			nil, c.RequestID(), empty(), timestamp.Now()); err != nil {
			return httpx.Internal(err)
		}
		return throttled(c, delay)
	}
	identity, _ := h.store.FindByEmail(ctx, body.Email)
	// An unknown email and an account without a password cost the same verification as a wrong password.
	hash := h.dummyHash
	if identity != nil && identity.PasswordHash != nil {
		hash = *identity.PasswordHash
	}
	verification, verifyErr := h.passwords.Verify(ctx, body.Password, hash)
	valid := identity != nil && !identity.Suspended && identity.PasswordHash != nil && verifyErr == nil && verification.Valid
	if !valid {
		h.throttler.Failure(ctx, reservation, timestamp.Now())
		var actor *id.ID
		if identity != nil {
			actor = &identity.ID
		}
		if err := h.store.RecordSecurityEvent(ctx, actor, "authentication.login", audit.Failure, "authentication",
			actor, c.RequestID(), empty(), timestamp.Now()); err != nil {
			return httpx.Internal(err)
		}
		return invalidCredentials(genericLoginDetail)
	}
	user := User{ID: identity.ID, Email: identity.Email, DisplayName: identity.DisplayName}
	status, err := h.store.TwoFactorStatus(ctx, user.ID)
	if err != nil {
		return httpx.Internal(err)
	}
	if status.TOTPEnabled {
		h.throttler.Success(ctx, reservation)
		return h.challenge(c, user, FirstFactor{Kind: "password", PasswordHash: *identity.PasswordHash,
			ReplacementHash: nullableString(verification.ReplacementHash)})
	}
	s, err := h.store.CreateSessionAudited(ctx, user, *identity.PasswordHash, verification.ReplacementHash,
		c.RequestID(), timestamp.Now())
	switch {
	case errors.Is(err, ErrInvalidCredential):
		h.throttler.Failure(ctx, reservation, timestamp.Now())
		return invalidCredentials(genericLoginDetail)
	case err != nil:
		return httpx.Internal(err)
	}
	h.throttler.Success(ctx, reservation)
	return h.signedIn(c, user, s)
}

func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (h *routes) logout(c *httpx.Ctx) error {
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	revoked, err := h.store.RevokeSessionAudited(c.Context(), s.ID, s.User.ID, "session.logout", c.RequestID(),
		timestamp.Now())
	if err != nil {
		return httpx.Internal(err)
	}
	if !revoked {
		return httpx.Internal(errors.New("session was not revoked"))
	}
	if _, ok := h.cookieCredential(c); ok {
		c.W.Header().Set("Set-Cookie", h.Auth.Mode().ClearCookie())
	}
	return c.NoContent()
}

func (h *routes) me(c *httpx.Ctx) error {
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	response, err := h.userResponse(c.Context(), userOf(s))
	if err != nil {
		return err
	}
	// Rewrite the cookie on each profile read, so a browser keeps it with the right expiry.
	if token, ok := h.cookieCredential(c); ok {
		h.setSessionCookie(c, token, s.AbsoluteExpiresAt)
	}
	return c.OK(response)
}

// ---- socket tickets ----------------------------------------------------------------------------------------

type docKind session.DocKind

func (k *docKind) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case `"page"`:
		*k = docKind(session.DocPage)
	case `"task"`:
		*k = docKind(session.DocTask)
	default:
		return errors.New("unknown document kind")
	}
	return nil
}

func (h *routes) socketTicket(c *httpx.Ctx) error {
	var body struct {
		Kind docKind `json:"kind"`
		ID   id.ID   `json:"id"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	if h.AppKey == nil {
		return httpx.Internal(errors.New("app key missing"))
	}
	expiresAt := timestamp.Now() + session.TicketLifetimeMillis
	ticket := session.NewSocketTickets(h.AppKey).Issue(s.ID, session.DocKind(body.Kind), body.ID, expiresAt)
	return c.OK(struct {
		Ticket    string           `json:"ticket"`
		ExpiresAt timestamp.Millis `json:"expires_at"`
	}{ticket, expiresAt})
}

// ---- sessions ----------------------------------------------------------------------------------------------

func (h *routes) listSessions(c *httpx.Ctx) error {
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	list, err := h.store.ListSessions(c.Context(), s.User.ID, timestamp.Now())
	if err != nil {
		return httpx.Internal(err)
	}
	for i := range list {
		list[i].Current = list[i].ID == s.ID
	}
	return c.OK(list)
}

func (h *routes) revokeSession(c *httpx.Ctx) error {
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	notFound := httpx.NewError(http.StatusNotFound, "session_not_found", "Session not found",
		"The requested session was not found.").WithInstance("/api/v1/auth/sessions/{id}")
	sessionID, err := httpx.ParseID(c.Path("id"), notFound)
	if err != nil {
		return err
	}
	revoked, err := h.store.RevokeSessionAudited(c.Context(), sessionID, s.User.ID, "session.revoked", c.RequestID(),
		timestamp.Now())
	if err != nil {
		return httpx.Internal(err)
	}
	if !revoked {
		return notFound
	}
	if _, ok := h.cookieCredential(c); ok && sessionID == s.ID {
		c.W.Header().Set("Set-Cookie", h.Auth.Mode().ClearCookie())
	}
	return c.NoContent()
}

// ---- password, recovery and registration -------------------------------------------------------------------

func (h *routes) changePassword(c *httpx.Ctx) error {
	var body struct {
		CurrentPassword *string `json:"current_password"`
		NewPassword     string  `json:"new_password"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	ctx := c.Context()
	identity, err := h.store.FindByEmail(ctx, s.User.Email)
	if err != nil {
		return httpx.Internal(err)
	}
	if identity == nil {
		return httpx.Internal(errors.New("signed-in user's identity missing"))
	}
	valid := true
	if identity.PasswordHash != nil {
		// Throttled like sign-in, so a stolen session cannot guess the password here.
		reservation, delay := h.throttler.Reserve(ctx, s.User.Email, clientIP(c), timestamp.Now())
		if delay != 0 {
			return throttled(c, delay)
		}
		current := ""
		if body.CurrentPassword != nil {
			current = *body.CurrentPassword
		}
		verification, err := h.passwords.Verify(ctx, current, *identity.PasswordHash)
		if err != nil {
			return httpx.Internal(err)
		}
		valid = verification.Valid
		if valid {
			h.throttler.Success(ctx, reservation)
		} else {
			h.throttler.Failure(ctx, reservation, timestamp.Now())
		}
	} else if err := h.confirmIdentity(c, s, nil); err != nil {
		return err
	}
	if !valid {
		if err := h.store.RecordSecurityEvent(ctx, &s.User.ID, "account.password_changed", audit.Failure, "user",
			&s.User.ID, c.RequestID(), empty(), timestamp.Now()); err != nil {
			return httpx.Internal(err)
		}
		return invalidCredentials("Current password is incorrect.")
	}
	hash, err := h.passwords.Hash(ctx, body.NewPassword)
	if err != nil {
		return passwordProblem(err)
	}
	if err := h.store.ChangePasswordKeepingSession(ctx, s.User.ID, s.ID, hash, c.RequestID(), timestamp.Now()); err != nil {
		return httpx.Internal(err)
	}
	return c.NoContent()
}

type detailResponse struct {
	Detail string `json:"detail"`
}

// mailerOn is the mailer when a mail server is saved.
func (h *routes) mailerOn(ctx context.Context) *mailer.Mailer {
	if h.Mailer == nil {
		return nil
	}
	if on, err := h.Mailer.Enabled(ctx); err != nil || !on {
		return nil
	}
	return h.Mailer
}

// accountEmailAllowed: registration and reset emails share a per-address cooldown and daily cap.
func (h *routes) accountEmailAllowed(ctx context.Context, address string) (bool, error) {
	allowed, err := TakeEmailQuota(ctx, h.store.db, []EmailQuota{{Scope: "account_email",
		Subject: NormalizeEmail(address), PerDay: h.RateLimits.AccountEmailsPerDay,
		Cooldown: time.Duration(h.RateLimits.AccountEmailCooldownSeconds) * time.Second}}, timestamp.Now())
	if err == nil && !allowed {
		slog.Info("account email not sent: the address reached its email limit")
	}
	return allowed, err
}

func (h *routes) recoveryRequest(c *httpx.Ctx) error {
	var body struct {
		Email string `json:"email"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	ctx := c.Context()
	m := h.mailerOn(ctx)
	if m == nil {
		return c.JSON(http.StatusAccepted, detailResponse{genericRecoveryDetail})
	}
	account, err := h.store.FindByEmail(ctx, body.Email)
	if err != nil {
		return httpx.Internal(err)
	}
	// The answer is the same whether or not the account exists; its work runs in the background.
	if account != nil && !account.Suspended {
		requestID := c.RequestID()
		go func() {
			ctx := context.Background()
			allowed, err := h.accountEmailAllowed(ctx, account.Email)
			if err != nil {
				slog.Warn("password reset link not issued", "error", err)
				return
			}
			if !allowed {
				return
			}
			token := GenerateOpaqueToken()
			if err := h.store.StoreRecoveryTokenAudited(ctx, account.ID, token, timestamp.Now()+recoveryMillis,
				requestID); err != nil {
				slog.Warn("password reset link not issued", "error", err)
				return
			}
			m.SendLater(mailer.Recovery(account.Email, m.Link("/recovery?token="+token)))
		}()
	}
	return c.JSON(http.StatusAccepted, detailResponse{emailedRecoveryDetail})
}

func invalidRecoveryToken() *httpx.Error {
	return httpx.NewError(http.StatusBadRequest, "invalid_recovery_token", "Recovery failed",
		"The recovery token is invalid or expired.")
}

func (h *routes) recoveryComplete(c *httpx.Ctx) error {
	var body struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	ctx := c.Context()
	valid, err := h.store.RecoveryTokenValid(ctx, body.Token, timestamp.Now())
	if err != nil {
		return httpx.Internal(err)
	}
	if !valid {
		if err := h.store.RecordSecurityEvent(ctx, nil, "recovery.completed", audit.Failure, "user", nil,
			c.RequestID(), map[string]any{"reason": "invalid_token"}, timestamp.Now()); err != nil {
			return httpx.Internal(err)
		}
		return invalidRecoveryToken()
	}
	hash, err := h.passwords.Hash(ctx, body.Password)
	if err != nil {
		return passwordProblem(err)
	}
	_, err = h.store.CompleteRecoveryAudited(ctx, body.Token, hash, c.RequestID(), timestamp.Now())
	switch {
	case errors.Is(err, ErrInvalidCredential):
		return invalidRecoveryToken()
	case err != nil:
		return httpx.Internal(err)
	}
	return c.NoContent()
}

func registrationClosed() *httpx.Error {
	return httpx.NewError(http.StatusForbidden, "registration_closed", "Registration closed",
		"This Orbit does not accept new accounts. Ask an administrator for an invitation.")
}

func (h *routes) registrationRequest(c *httpx.Ctx) error {
	var body struct {
		Email string `json:"email"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	email := trimSpace(body.Email)
	if !mailer.ValidAddress(email) {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_email", "Invalid email",
			"Enter a valid email address.")
	}
	ctx := c.Context()
	settings, err := h.settings.Get(ctx)
	if err != nil {
		return httpx.Internal(err)
	}
	m := h.mailerOn(ctx)
	if m == nil || !settings.RegistrationOpen {
		return registrationClosed()
	}
	existing, err := h.store.FindByEmail(ctx, email)
	if err != nil {
		return httpx.Internal(err)
	}
	if existing == nil {
		go func() {
			ctx := context.Background()
			allowed, err := h.accountEmailAllowed(ctx, email)
			if err != nil {
				slog.Warn("registration link not issued", "error", err)
				return
			}
			if !allowed {
				return
			}
			token, now := GenerateOpaqueToken(), timestamp.Now()
			if err := h.store.StoreRegistrationToken(ctx, email, token, now+registrationMills, now); err != nil {
				slog.Warn("registration link not issued", "error", err)
				return
			}
			m.SendLater(mailer.Registration(email, m.Link("/register?token="+token)))
		}()
	}
	return c.JSON(http.StatusAccepted,
		detailResponse{"We sent a link to that address. Open it to finish creating your account."})
}

func (h *routes) registrationComplete(c *httpx.Ctx) error {
	var body struct {
		Token       string `json:"token"`
		DisplayName string `json:"display_name"`
		Password    string `json:"password"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	if trimSpace(body.DisplayName) == "" {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_display_name", "Invalid name", "Enter your name.")
	}
	ctx := c.Context()
	hash, err := h.passwords.Hash(ctx, body.Password)
	if err != nil {
		return passwordProblem(err)
	}
	userID, s, err := h.store.RegisterOpenAccount(ctx, h.registrationOpenIn, body.Token, body.DisplayName, hash,
		c.RequestID(), timestamp.Now())
	switch {
	case errors.Is(err, ErrRegistrationClose):
		return registrationClosed()
	case errors.Is(err, ErrInvalidRegToken):
		return httpx.NewError(http.StatusBadRequest, "invalid_registration_token", "Invalid registration link",
			"This link is invalid or expired. Ask for a new one.")
	case errors.Is(err, ErrAccountExists):
		return httpx.NewError(http.StatusConflict, "account_exists", "Account exists",
			"An account with this email already exists. Sign in instead.")
	case err != nil:
		return httpx.Internal(err)
	}
	h.setSessionCookie(c, s.Token, s.AbsoluteExpiresAt)
	return c.Created(setupResponse{UserID: userID.String(), SessionID: s.ID.String()})
}

// ---- options -----------------------------------------------------------------------------------------------

type authOptions struct {
	RegistrationOpen         bool                `json:"registration_open"`
	EmailEnabled             bool                `json:"email_enabled"`
	PasskeysEnabled          bool                `json:"passkeys_enabled"`
	BillingEnabled           bool                `json:"billing_enabled"`
	MailEnabled              bool                `json:"mail_enabled"`
	CallsEnabled             bool                `json:"calls_enabled"`
	Providers                []instance.Provider `json:"providers"`
	ProviderRegistrationOpen bool                `json:"provider_registration_open"`
	OIDCProvision            bool                `json:"oidc_provision"`
	OIDCName                 *string             `json:"oidc_name"`
	ChatMessageMaxChars      uint32              `json:"chat_message_max_chars"`
	Version                  string              `json:"version"`
}

func (h *routes) authOptions(c *httpx.Ctx) error {
	ctx := c.Context()
	emailEnabled := h.mailerOn(ctx) != nil
	settings, err := h.settings.Get(ctx)
	if err != nil {
		return httpx.Internal(err)
	}
	mailEnabled, err := h.settings.MailEnabled(ctx)
	if err != nil {
		return httpx.Internal(err)
	}
	callsEnabled, err := h.settings.CallsEnabled(ctx)
	if err != nil {
		return httpx.Internal(err)
	}
	providers, err := h.configuredProviders(ctx)
	if err != nil {
		return httpx.Internal(err)
	}
	limits, err := h.settings.Limits(ctx)
	if err != nil {
		return httpx.Internal(err)
	}
	options := authOptions{RegistrationOpen: emailEnabled && settings.RegistrationOpen, EmailEnabled: emailEnabled,
		PasskeysEnabled: h.passkeys != nil, BillingEnabled: h.BillingEnabled, MailEnabled: mailEnabled,
		CallsEnabled: callsEnabled, Providers: []instance.Provider{}, ProviderRegistrationOpen: settings.RegistrationOpen && len(providers) > 0,
		ChatMessageMaxChars: limits.ChatMessageMaxChars, Version: h.Version}
	for _, saved := range providers {
		options.Providers = append(options.Providers, saved.Provider)
		if saved.OIDC != nil && options.OIDCName == nil {
			name := saved.OIDC.DisplayName
			options.OIDCName = &name
		}
	}
	options.OIDCProvision = settings.OIDCProvision && options.OIDCName != nil
	return c.OK(options)
}

// configuredProviders are the saved providers whose secret this server's app key opens.
func (h *routes) configuredProviders(ctx context.Context) ([]instance.SavedSignInProvider, error) {
	if h.AppKey == nil {
		return nil, nil
	}
	all, err := h.settings.SignInProviders(ctx)
	if err != nil {
		return nil, err
	}
	var open []instance.SavedSignInProvider
	for _, saved := range all {
		if _, err := secretbox.DecryptSecret(h.AppKey, saved.ClientSecret); err == nil {
			open = append(open, saved)
		}
	}
	return open, nil
}
