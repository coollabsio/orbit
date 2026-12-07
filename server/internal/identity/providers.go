package identity

// Sign in with Google, GitHub and OpenID Connect: start, the provider's callback, and
// the exchange where Orbit decides. The callback never signs anyone in: it parks the outcome behind a one-time
// handoff code bound to the client that started (the S256 challenge of a verifier only that client holds).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// providerAuthorizationLifetimeMillis: consent at the provider can take longer than five minutes.
	providerAuthorizationLifetimeMillis = 10 * 60 * 1000
	// webReturnPath is the web page that reads the handoff code from the fragment and calls the exchange.
	webReturnPath    = "/login/callback"
	providerStart    = "/api/v1/auth/providers/{provider}/start"
	providerExchange = "/api/v1/auth/providers/exchange"
	providerLink     = "/api/v1/auth/providers/link"
)

// ProviderProfile is what a provider proved about a person.
type ProviderProfile struct {
	Provider instance.Provider `json:"provider"`
	// Google sub, GitHub id, "{issuer} {sub}" for OpenID Connect: the identity key. Never the email.
	Subject string `json:"subject"`
	// Normalized, and present only when the provider vouches for it. Linking and sign-up need it.
	VerifiedEmail *string `json:"verified_email"`
	// For Connected accounts: the verified email, else what the provider reported.
	Email       *string `json:"email"`
	DisplayName string  `json:"display_name"`
}

// ---- pending payloads (the stored JSON shapes of the provider flow and the pending kinds) -------------------------------

type providerIntent struct {
	Kind      string `json:"kind"` // sign_in, connect, confirm
	SessionID *id.ID `json:"session_id,omitempty"`
	UserID    *id.ID `json:"user_id,omitempty"`
}

type providerRedirect struct {
	Kind string  `json:"kind"` // web, native
	URI  *string `json:"uri,omitempty"`
}

type providerFlow struct {
	Provider        instance.Provider `json:"provider"`
	Intent          providerIntent    `json:"intent"`
	ClientChallenge string            `json:"client_challenge"`
	Redirect        providerRedirect  `json:"redirect"`
	ReturnTo        *string           `json:"return_to"`
}

func (f *providerFlow) valid() bool {
	if _, ok := instance.ParseProvider(string(f.Provider)); !ok {
		return false
	}
	switch f.Intent.Kind {
	case "sign_in":
	case "connect", "confirm":
		if f.Intent.SessionID == nil || f.Intent.UserID == nil {
			return false
		}
	default:
		return false
	}
	return f.Redirect.Kind == "web" || f.Redirect.Kind == "native" && f.Redirect.URI != nil
}

type pendingProviderAuthorization struct {
	Kind         string       `json:"kind"`
	Flow         providerFlow `json:"flow"`
	PKCEVerifier string       `json:"pkce_verifier"`
}

// providerOutcome is a profile or a failure, stored as {"Ok": …} or {"Err": "denied"}.
type providerOutcome struct {
	Ok  *ProviderProfile `json:"Ok,omitempty"`
	Err *ProviderFailure `json:"Err,omitempty"`
}

type pendingProviderHandoff struct {
	Kind    string          `json:"kind"`
	Flow    providerFlow    `json:"flow"`
	Outcome providerOutcome `json:"outcome"`
}

type pendingProviderLink struct {
	Kind     string          `json:"kind"`
	User     User            `json:"user"`
	Profile  ProviderProfile `json:"profile"`
	Attempts uint8           `json:"attempts"`
}

// ---- service -----------------------------------------------------------------------------------------------

type providerService struct {
	h      *routes
	client *providerClient
}

func newProviderService(h *routes) *providerService {
	return &providerService{h: h, client: newProviderClient(h.ProviderEndpoints)}
}

// credentials is the decrypted OAuth client; nil when it is not configured or the app key cannot open it.
func (h *routes) providerCredentials(ctx context.Context, provider instance.Provider) (*providerCredentials, error) {
	if h.AppKey == nil {
		return nil, nil
	}
	saved, err := h.settings.SignInProvider(ctx, provider)
	if err != nil || saved == nil {
		return nil, err
	}
	secret, err := secretbox.DecryptSecret(h.AppKey, saved.ClientSecret)
	if err != nil {
		return nil, nil
	}
	credentials := &providerCredentials{ClientID: saved.ClientID, ClientSecret: secret}
	if saved.OIDC != nil {
		credentials.Issuer = saved.OIDC.Issuer
	}
	return credentials, nil
}

// registerProviders adds the provider sign-in and connected-account routes.
func (h *routes) registerProviders(r *httpx.Router) {
	r.Handle("POST /api/v1/auth/providers/{provider}/start", h.startProviderSignIn)
	r.Handle("GET /api/v1/auth/providers/{provider}/callback", h.providerCallback)
	r.Handle("POST /api/v1/auth/providers/exchange", h.exchangeProviderSignIn)
	r.Handle("POST /api/v1/auth/providers/link", h.linkProviderSignIn)
	r.Handle("GET /api/v1/auth/connected-accounts", h.listConnectedAccounts)
	r.Handle("DELETE /api/v1/auth/connected-accounts/{provider}", h.disconnectConnectedAccount)
}

func providerNotConfigured() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "provider_not_configured", "Provider not available",
		"This sign-in provider is not set up on this server.").WithInstance(providerStart)
}

func providerUnprocessable(code, detail string) *httpx.Error {
	return httpx.NewError(http.StatusUnprocessableEntity, code, "Invalid provider sign-in", detail).WithInstance(providerStart)
}

// at gives a route error the fixed instance of its handler.
func at(err error, instance string) error {
	if err == nil {
		return nil
	}
	return httpx.AsError(err).WithInstance(instance)
}

// validReturnTo: a path inside Orbit to open after the sign-in, never another origin.
func validReturnTo(value string) bool {
	return len(value) <= 2048 && strings.HasPrefix(value, "/") && !strings.HasPrefix(value, "//") &&
		!strings.Contains(value, `\`) && strings.IndexFunc(value, unicode.IsControl) < 0
}

// signInIntent is the start body's `intent`: sign_in, connect or confirm.
type signInIntent string

func (i *signInIntent) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	switch value {
	case "sign_in", "connect", "confirm":
		*i = signInIntent(value)
		return nil
	}
	return errors.New("unknown variant")
}

// startProviderSignIn starts a provider flow and answers the URL the browser opens.
func (h *routes) startProviderSignIn(c *httpx.Ctx) error {
	var body struct {
		Intent        signInIntent `json:"intent"`
		CodeChallenge string       `json:"code_challenge"`
		Redirect      string       `json:"redirect"`
		ReturnTo      *string      `json:"return_to"`
		Password      *string      `json:"password"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	ctx := c.Context()
	provider, ok := instance.ParseProvider(c.Path("provider"))
	if !ok {
		return providerNotConfigured()
	}
	credentials, err := h.providerCredentials(ctx, provider)
	if err != nil {
		return httpx.Internal(err).WithInstance(providerStart)
	}
	if credentials == nil {
		return providerNotConfigured()
	}
	if !isPKCEChallenge(body.CodeChallenge) {
		return providerUnprocessable("invalid_code_challenge",
			"code_challenge must be the base64url SHA-256 of the code verifier.")
	}
	redirect := providerRedirect{Kind: "web"}
	if body.Redirect != "web" {
		if !h.nativeRedirectAllowed(body.Redirect) {
			return providerUnprocessable("invalid_redirect", "This redirect URI is not allowed.")
		}
		uri := body.Redirect
		redirect = providerRedirect{Kind: "native", URI: &uri}
	}
	if body.ReturnTo != nil && !validReturnTo(*body.ReturnTo) {
		return providerUnprocessable("invalid_return_to", "return_to must be a path in Orbit.")
	}
	intent := providerIntent{Kind: string(body.Intent)}
	if body.Intent != "sign_in" {
		s, err := h.authenticate(c)
		if err != nil {
			return at(err, providerStart)
		}
		if body.Intent == "connect" {
			if err := h.confirmIdentity(c, s, body.Password); err != nil {
				return at(err, providerStart)
			}
		}
		intent.SessionID, intent.UserID = &s.ID, &s.User.ID
	}
	fresh := freshAny
	if intent.Kind == "confirm" {
		fresh = freshForceLogin
	}
	verifier := GenerateOpaqueToken()
	flow := providerFlow{Provider: provider, Intent: intent, ClientChallenge: body.CodeChallenge, Redirect: redirect,
		ReturnTo: body.ReturnTo}
	state, err := h.pending.InsertFor(ctx, pendingProviderAuthorization{Kind: KindProviderAuthorization, Flow: flow,
		PKCEVerifier: verifier}, providerAuthorizationLifetimeMillis)
	if err != nil {
		return httpx.Internal(err).WithInstance(providerStart)
	}
	if state == "" {
		return busy().WithInstance(providerStart)
	}
	authorize, err := h.providers.client.authorizationURL(ctx, provider, *credentials,
		callbackURL(provider, h.PublicOrigin), state, pkceChallenge(verifier), fresh)
	if err != nil {
		_, _ = h.pending.Take(ctx, state)
		return httpx.NewError(http.StatusBadGateway, "provider_unavailable", "Provider not available",
			"The sign-in provider did not answer. Try again later.").WithInstance(providerStart)
	}
	return c.OK(map[string]string{"authorize_url": authorize})
}

// seeOther is the callback's 303: no-store, no Referer to wherever it goes.
func seeOther(c *httpx.Ctx, location string) error {
	header := c.W.Header()
	if !strings.ContainsFunc(location, func(r rune) bool { return r < 0x20 && r != '\t' || r == 0x7f }) {
		header.Set("Location", location)
	}
	header.Set("Cache-Control", "no-store")
	header.Set("Referrer-Policy", "no-referrer")
	return c.Status(http.StatusSeeOther)
}

// callbackQuery reads state, code and error as a query does: other parameters are ignored, a repeated one is
// a plain-text 400.
func callbackQuery(raw string) (map[string]string, string) {
	values := map[string]string{}
	for _, pair := range strings.Split(raw, "&") {
		if pair == "" {
			continue
		}
		name, value, _ := strings.Cut(pair, "=")
		name = httpx.FormDecode(name)
		if name != "state" && name != "code" && name != "error" {
			continue
		}
		if _, seen := values[name]; seen {
			return nil, "Failed to deserialize query string: duplicate field `" + name + "`"
		}
		values[name] = httpx.FormDecode(value)
	}
	return values, ""
}

// providerCallback is where the provider sends the browser back. It talks to the provider and sends the browser
// on to the client that started, with a one-time handoff code.
func (h *routes) providerCallback(c *httpx.Ctx) error {
	query, rejection := callbackQuery(c.R.URL.RawQuery)
	if rejection != "" {
		httpx.PlainText(c.W, http.StatusBadRequest, rejection)
		return nil
	}
	ctx := c.Context()
	expired := func() error { return seeOther(c, h.PublicOrigin+"/login?sign_in_error=provider_expired") }
	stateToken, ok := query["state"]
	if !ok || len(stateToken) > 256 {
		return expired()
	}
	taken, err := h.pending.Take(ctx, stateToken)
	var authorization pendingProviderAuthorization
	if err != nil || !taken.Decode(KindProviderAuthorization, &authorization) || !authorization.Flow.valid() {
		return expired()
	}
	flow := authorization.Flow
	if provider, ok := instance.ParseProvider(c.Path("provider")); !ok || provider != flow.Provider {
		return expired()
	}
	var outcome providerOutcome
	code, hasCode := query["code"]
	_, hasError := query["error"]
	failure := ProviderDenied
	if !hasError && hasCode {
		failure = ProviderUnavailable
		credentials, err := h.providerCredentials(ctx, flow.Provider)
		if err == nil && credentials != nil {
			profile, err := h.providers.client.profile(ctx, flow.Provider, *credentials,
				callbackURL(flow.Provider, h.PublicOrigin), code, authorization.PKCEVerifier)
			if err == nil {
				outcome.Ok = profile
			}
		}
	}
	if outcome.Ok == nil {
		outcome.Err = &failure
	}
	handoff, err := h.pending.Insert(ctx, pendingProviderHandoff{Kind: KindProviderHandoff, Flow: flow, Outcome: outcome})
	if err != nil || handoff == "" {
		return expired()
	}
	parameters := "handoff=" + formEncode(handoff)
	if flow.ReturnTo != nil {
		parameters += "&return_to=" + formEncode(*flow.ReturnTo)
	}
	if flow.Redirect.Kind == "web" {
		return seeOther(c, h.PublicOrigin+webReturnPath+"#"+parameters)
	}
	uri := *flow.Redirect.URI
	separator := "?"
	if strings.Contains(uri, "?") {
		separator = "&"
	}
	return seeOther(c, uri+separator+parameters)
}

func (h *routes) recordProviderFailure(c *httpx.Ctx, userID *id.ID, provider instance.Provider, reason string) {
	// The sign-in is refused either way; a failed audit write only loses the record.
	_ = h.store.RecordSecurityEvent(c.Context(), userID, "authentication.login", audit.Failure, "authentication",
		userID, c.RequestID(), map[string]any{"method": string(provider), "reason": reason}, timestamp.Now())
}

func invalidHandoff() *httpx.Error {
	return httpx.NewError(http.StatusBadRequest, "invalid_handoff", "Sign-in expired",
		"This sign-in has expired or was already used. Start again.").WithInstance(providerExchange)
}

func refusalProblem(refusal SignInRefusal) *httpx.Error {
	var status int
	var code, title, detail string
	switch refusal {
	case RefusedEmailUnverified:
		status, code, title, detail = http.StatusUnprocessableEntity, "provider_email_unverified", "Email not verified",
			"The provider has not verified the email address of this account. Verify it there, or sign in another way."
	case RefusedRegistrationClosed:
		status, code, title, detail = http.StatusForbidden, "registration_closed", "Registration closed",
			"There is no Orbit account for this email, and this server does not accept new accounts."
	case RefusedIdentityConflict:
		status, code, title, detail = http.StatusConflict, "identity_conflict", "Another account is connected",
			"The Orbit account with this email is connected to another account at this provider."
	case RefusedAccountEmailUnverified:
		status, code, title, detail = http.StatusForbidden, "account_email_unverified", "Email not confirmed",
			"The Orbit account with this email has not confirmed it yet. Sign in with your password, then connect this provider in Account settings → Security."
	case RefusedSuspended:
		status, code, title, detail = http.StatusForbidden, "account_suspended", "Account suspended",
			"This account is suspended."
	default:
		return invalidHandoff()
	}
	return httpx.NewError(status, code, title, detail).WithInstance(providerExchange)
}

// exchangeProviderSignIn trades a handoff code and the starting verifier for the outcome: a session (like
// /api/v1/auth/login), a two-factor or password challenge (202), or 204 for connect and confirm.
func (h *routes) exchangeProviderSignIn(c *httpx.Ctx) error {
	var body struct {
		Handoff      string `json:"handoff"`
		CodeVerifier string `json:"code_verifier"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	ctx := c.Context()
	taken, err := h.pending.Take(ctx, body.Handoff)
	if err != nil {
		return httpx.Internal(err).WithInstance(providerExchange)
	}
	var handoff pendingProviderHandoff
	if !taken.Decode(KindProviderHandoff, &handoff) || !handoff.Flow.valid() ||
		!startedBy(body.CodeVerifier, handoff.Flow.ClientChallenge) {
		// The app's passkey sign-in (/api/v1/auth/passkey/app/start): the browser step proved the passkey.
		handled, err := h.exchangePasskeyHandoff(c, taken, body.CodeVerifier)
		if handled {
			return at(err, providerExchange)
		}
		return invalidHandoff()
	}
	flow := handoff.Flow
	provider := flow.Provider
	if handoff.Outcome.Ok == nil {
		if handoff.Outcome.Err != nil && *handoff.Outcome.Err == ProviderDenied {
			h.recordProviderFailure(c, nil, provider, "denied")
			return httpx.NewError(http.StatusBadRequest, "provider_denied", "Sign-in cancelled",
				"The sign-in was cancelled at the provider.").WithInstance(providerExchange)
		}
		h.recordProviderFailure(c, nil, provider, "provider_failed")
		return httpx.NewError(http.StatusBadGateway, "provider_failed", "Provider unavailable",
			"The provider did not confirm the sign-in. Try again in a moment.").WithInstance(providerExchange)
	}
	profile := *handoff.Outcome.Ok
	switch flow.Intent.Kind {
	case "sign_in":
		return h.providerSignIn(c, profile)
	case "connect":
		if err := h.sameSession(c, *flow.Intent.SessionID); err != nil {
			return err
		}
		if err := h.store.ConnectIdentity(ctx, *flow.Intent.UserID, profile, c.RequestID(), timestamp.Now()); err != nil {
			return identityChangeProblem(err)
		}
		return c.NoContent()
	default:
		if err := h.sameSession(c, *flow.Intent.SessionID); err != nil {
			return err
		}
		if err := h.store.ConfirmWithProvider(ctx, *flow.Intent.SessionID, *flow.Intent.UserID, profile,
			c.RequestID(), timestamp.Now()); err != nil {
			return identityChangeProblem(err)
		}
		return c.NoContent()
	}
}

func (h *routes) providerSignIn(c *httpx.Ctx, profile ProviderProfile) error {
	account, err := h.store.ProviderAccount(c.Context(), profile, c.RequestID(), timestamp.Now())
	var refused *RefusedError
	if errors.As(err, &refused) {
		h.recordProviderFailure(c, nil, profile.Provider, refused.Refusal.reason())
		return refusalProblem(refused.Refusal)
	}
	if err != nil {
		return httpx.Internal(err).WithInstance(providerExchange)
	}
	if account.Link {
		return h.passwordChallenge(c, account.User, profile)
	}
	return h.finishProviderSignIn(c, account.User, profile, false, providerExchange)
}

func (h *routes) finishProviderSignIn(c *httpx.Ctx, user User, profile ProviderProfile, link bool, instance string) error {
	ctx := c.Context()
	status, err := h.store.TwoFactorStatus(ctx, user.ID)
	if err != nil {
		return httpx.Internal(err).WithInstance(instance)
	}
	if status.TOTPEnabled {
		return at(h.challenge(c, user, FirstFactor{Kind: "provider", Profile: &profile, Link: &link}), instance)
	}
	issued, err := h.store.CreateProviderSessionAudited(ctx, user, profile, link, c.RequestID(), timestamp.Now())
	var refused *RefusedError
	if errors.As(err, &refused) {
		h.recordProviderFailure(c, &user.ID, profile.Provider, refused.Refusal.reason())
		return refusalProblem(refused.Refusal)
	}
	if err != nil {
		return httpx.Internal(err).WithInstance(instance)
	}
	return h.signedIn(c, user, issued)
}

// passwordChallenge: the provider account connects to an existing account, whose password must come first.
func (h *routes) passwordChallenge(c *httpx.Ctx, user User, profile ProviderProfile) error {
	ctx := c.Context()
	identity, err := h.store.FindByEmail(ctx, user.Email)
	if err != nil {
		return httpx.Internal(err).WithInstance(providerExchange)
	}
	if identity == nil || identity.PasswordHash == nil {
		h.recordProviderFailure(c, &user.ID, profile.Provider, "link_needs_sign_in")
		return httpx.NewError(http.StatusForbidden, "link_needs_sign_in", "Account already exists",
			"An Orbit account with this email already exists. Sign in to it another way, then connect this provider in Account settings → Security.").
			WithInstance(providerExchange)
	}
	token, err := h.pending.Insert(ctx, pendingProviderLink{Kind: KindProviderLink, User: user, Profile: profile})
	if err != nil {
		return httpx.Internal(err).WithInstance(providerExchange)
	}
	if token == "" {
		return busy().WithInstance(providerExchange)
	}
	return c.JSON(http.StatusAccepted, struct {
		PasswordToken string            `json:"password_token"`
		Provider      instance.Provider `json:"provider"`
		Email         string            `json:"email"`
	}{token, profile.Provider, user.Email})
}

// linkProviderSignIn takes the existing account's password after a provider sign-in matched its email.
func (h *routes) linkProviderSignIn(c *httpx.Ctx) error {
	var body struct {
		PasswordToken string `json:"password_token"`
		Password      string `json:"password"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	ctx := c.Context()
	expired := func() error {
		return httpx.NewError(http.StatusBadRequest, "invalid_password_token", "Sign-in expired",
			"This sign-in has expired. Start again.").WithInstance(providerLink)
	}
	taken, err := h.pending.Take(ctx, body.PasswordToken)
	if err != nil {
		return httpx.Internal(err).WithInstance(providerLink)
	}
	var link pendingProviderLink
	if !taken.Decode(KindProviderLink, &link) {
		return expired()
	}
	restore := func(attempts uint8) error {
		link.Attempts = attempts
		return h.pending.Restore(ctx, body.PasswordToken, taken.ExpiresAt, link)
	}
	reservation, delay := h.throttler.Reserve(ctx, link.User.Email, clientIP(c), timestamp.Now())
	if delay != 0 {
		if err := restore(link.Attempts); err != nil {
			return httpx.Internal(err).WithInstance(providerLink)
		}
		return at(throttled(c, delay), providerLink)
	}
	identity, err := h.store.FindByEmail(ctx, link.User.Email)
	if err != nil {
		return httpx.Internal(err).WithInstance(providerLink)
	}
	if identity == nil || identity.ID != link.User.ID || identity.PasswordHash == nil {
		// The password was removed or the email changed after the exchange.
		h.throttler.Success(ctx, reservation)
		return expired()
	}
	verification, err := h.passwords.Verify(ctx, body.Password, *identity.PasswordHash)
	if err != nil {
		return httpx.Internal(err).WithInstance(providerLink)
	}
	if !verification.Valid {
		h.throttler.Failure(ctx, reservation, timestamp.Now())
		h.recordProviderFailure(c, &link.User.ID, link.Profile.Provider, "invalid_password")
		if int(link.Attempts)+1 < MaxCodeAttempts {
			if err := restore(link.Attempts + 1); err != nil {
				return httpx.Internal(err).WithInstance(providerLink)
			}
		}
		return invalidCredentials("The password is incorrect.").WithInstance(providerLink)
	}
	h.throttler.Success(ctx, reservation)
	return h.finishProviderSignIn(c, link.User, link.Profile, true, providerLink)
}

// sameSession: a connect or confirm lands only on the session that asked for it.
func (h *routes) sameSession(c *httpx.Ctx, sessionID id.ID) error {
	s, err := h.authenticate(c)
	if err != nil {
		return at(err, providerExchange)
	}
	if s.ID != sessionID {
		return httpx.NewError(http.StatusForbidden, "session_mismatch", "Different session",
			"Finish the connection in the window where you started it.").WithInstance(providerExchange)
	}
	return nil
}

func identityChangeProblem(err error) error {
	switch {
	case errors.Is(err, errIdentityInUse):
		return httpx.NewError(http.StatusConflict, "identity_in_use", "Account in use",
			"This provider account is connected to another Orbit account.").WithInstance(providerExchange)
	case errors.Is(err, errProviderAlreadyConnected):
		return httpx.NewError(http.StatusConflict, "provider_already_connected", "Already connected",
			"Another account at this provider is already connected. Disconnect it first.").WithInstance(providerExchange)
	case errors.Is(err, errIdentityMismatch), errors.Is(err, errIdentityNotConnected):
		return httpx.NewError(http.StatusForbidden, "identity_mismatch", "Different account",
			"Sign in with the provider account that is connected to your Orbit account.").WithInstance(providerExchange)
	case errors.Is(err, errLastSignInMethod):
		return lastSignInMethod().WithInstance(providerExchange)
	}
	return httpx.Internal(err).WithInstance(providerExchange)
}

func (h *routes) listConnectedAccounts(c *httpx.Ctx) error {
	const instance = "/api/v1/auth/connected-accounts"
	s, err := h.authenticate(c)
	if err != nil {
		return at(err, instance)
	}
	accounts, err := h.store.ConnectedAccounts(c.Context(), s.User.ID)
	if err != nil {
		return httpx.Internal(err).WithInstance(instance)
	}
	return c.OK(accounts)
}

func (h *routes) disconnectConnectedAccount(c *httpx.Ctx) error {
	const path = "/api/v1/auth/connected-accounts/{provider}"
	s, err := h.authenticate(c)
	if err != nil {
		return at(err, path)
	}
	notFound := httpx.NewError(http.StatusNotFound, "identity_not_found", "Not connected",
		"This provider is not connected to your account.").WithInstance(path)
	provider, ok := instance.ParseProvider(c.Path("provider"))
	if !ok {
		return notFound
	}
	err = h.store.DisconnectIdentity(c.Context(), s.User.ID, provider, c.RequestID(), timestamp.Now())
	switch {
	case err == nil:
		return c.NoContent()
	case errors.Is(err, errIdentityNotConnected):
		return notFound
	case errors.Is(err, errLastSignInMethod):
		return lastSignInMethod().WithInstance(path)
	}
	return httpx.Internal(err).WithInstance(path)
}
