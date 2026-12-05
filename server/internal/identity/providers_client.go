package identity

// The HTTP side of Sign in with Google, GitHub and OpenID Connect: the
// authorization URL, then code → access token → profile.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/instance"
)

// ProviderEndpoints is where the providers are. The zero value is production; tests point every URL at one
// local fake server with LocalProviderEndpoints.
type ProviderEndpoints struct {
	GoogleAuthorize, GoogleToken, GoogleUserinfo string
	GithubAuthorize, GithubToken, GithubAPI      string
}

func defaultProviderEndpoints() ProviderEndpoints {
	return ProviderEndpoints{
		GoogleAuthorize: "https://accounts.google.com/o/oauth2/v2/auth",
		GoogleToken:     "https://oauth2.googleapis.com/token",
		GoogleUserinfo:  "https://openidconnect.googleapis.com/v1/userinfo",
		GithubAuthorize: "https://github.com/login/oauth/authorize",
		GithubToken:     "https://github.com/login/oauth/access_token",
		GithubAPI:       "https://api.github.com/",
	}
}

// LocalProviderEndpoints puts every endpoint under base: /google/authorize, /google/token, /google/userinfo,
// /github/authorize, /github/token, and the GitHub API at /github/api/.
func LocalProviderEndpoints(base string) ProviderEndpoints {
	base = strings.TrimRight(base, "/")
	return ProviderEndpoints{
		GoogleAuthorize: base + "/google/authorize", GoogleToken: base + "/google/token",
		GoogleUserinfo: base + "/google/userinfo", GithubAuthorize: base + "/github/authorize",
		GithubToken: base + "/github/token", GithubAPI: base + "/github/api/",
	}
}

// providerCredentials is the OAuth client an admin saved, decrypted.
type providerCredentials struct {
	ClientID, ClientSecret string
	// Issuer is ORBIT_OIDC_ISSUER (or the saved issuer), for OpenID Connect only.
	Issuer string
}

// ProviderFailure: the provider step did not produce a profile (stored as "denied" / "unavailable").
type ProviderFailure string

const (
	// ProviderDenied: the person declined, or the provider sent an error to the callback.
	ProviderDenied ProviderFailure = "denied"
	// ProviderUnavailable: unreachable, a non-2xx answer, a profile we cannot read, or the provider was removed.
	ProviderUnavailable ProviderFailure = "unavailable"
)

func (f ProviderFailure) Error() string { return "provider " + string(f) }

// freshness: a confirmation must not pass on a silent provider session.
type freshness int

const (
	freshAny freshness = iota
	freshForceLogin
)

// callbackURL is {public_origin}/api/v1/auth/providers/{provider}/callback, what the admin registers.
func callbackURL(provider instance.Provider, publicOrigin string) string {
	return strings.TrimRight(publicOrigin, "/") + "/api/v1/auth/providers/" + string(provider) + "/callback"
}

type providerClient struct {
	http      *http.Client
	endpoints ProviderEndpoints
}

// newProviderClient: no redirects, a 10 s connect and a 20 s total timeout, user agent "Orbit".
func newProviderClient(endpoints *ProviderEndpoints) *providerClient {
	e := defaultProviderEndpoints()
	if endpoints != nil {
		e = *endpoints
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	return &providerClient{endpoints: e, http: &http.Client{
		Transport:     transport,
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// rsURL parses an absolute URL and writes it as the url crate does for the cases that matter here: lowercase
// scheme and host, no default port, "/" for an empty path, no fragment.
func rsURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, err
	}
	if u.Scheme == "" || u.Opaque != "" {
		return nil, errors.New("not an absolute URL")
	}
	u.Host = strings.ToLower(u.Host)
	if port := u.Port(); port == "80" && u.Scheme == "http" || port == "443" && u.Scheme == "https" {
		u.Host = u.Hostname()
	}
	if u.Path == "" && u.Host != "" {
		u.Path = "/"
	}
	u.Fragment, u.RawFragment = "", ""
	return u, nil
}

// withPairs is Url::query_pairs_mut().append_pair(...) for each pair.
func withPairs(u *url.URL, pairs [][2]string) string {
	query := u.RawQuery
	for _, pair := range pairs {
		if query != "" {
			query += "&"
		}
		query += formEncode(pair[0]) + "=" + formEncode(pair[1])
	}
	base := *u
	base.RawQuery, base.ForceQuery = "", false
	return base.String() + "?" + query
}

// authorizationURL is the URL the browser opens. Scopes: Google and OpenID Connect `openid email profile`;
// GitHub `read:user user:email`. OpenID Connect reads the authorization endpoint from discovery first.
func (p *providerClient) authorizationURL(ctx context.Context, provider instance.Provider, credentials providerCredentials,
	redirectURI, state, pkceChallenge string, fresh freshness) (string, error) {
	var endpoint, scope string
	switch provider {
	case instance.Google:
		endpoint, scope = p.endpoints.GoogleAuthorize, "openid email profile"
	case instance.GitHub:
		endpoint, scope = p.endpoints.GithubAuthorize, "read:user user:email"
	default:
		discovery, err := p.discover(ctx, credentials)
		if err != nil {
			return "", err
		}
		endpoint, scope = discovery.AuthorizationEndpoint, "openid email profile"
	}
	u, err := rsURL(endpoint)
	if err != nil {
		return "", ProviderUnavailable
	}
	pairs := [][2]string{{"client_id", credentials.ClientID}, {"redirect_uri", redirectURI},
		{"response_type", "code"}, {"scope", scope}, {"state", state}, {"code_challenge", pkceChallenge},
		{"code_challenge_method", "S256"}}
	switch {
	case provider == instance.Google && fresh == freshAny, provider == instance.GitHub:
		pairs = append(pairs, [2]string{"prompt", "select_account"})
	case provider == instance.Google:
		pairs = append(pairs, [2]string{"prompt", "select_account"}, [2]string{"max_age", "0"})
	case provider == instance.OIDC && fresh == freshForceLogin:
		// The identity provider's own session is the point of single sign-on: no prompt by default.
		pairs = append(pairs, [2]string{"prompt", "login"}, [2]string{"max_age", "0"})
	}
	return withPairs(u, pairs), nil
}

func unavailableStep(provider instance.Provider, step string, err error) error {
	slog.Warn("provider request failed", "provider", string(provider), "step", step, "error", err)
	return ProviderUnavailable
}

// readJSON reads a 2xx answer into dst; anything else is ProviderUnavailable.
func (p *providerClient) readJSON(provider instance.Provider, step string, req *http.Request, dst any) error {
	response, err := p.http.Do(req)
	if err != nil {
		return unavailableStep(provider, step+" request", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		slog.Warn("provider answered with an error", "provider", string(provider), "step", step,
			"status", response.StatusCode)
		return ProviderUnavailable
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return unavailableStep(provider, step, err)
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return unavailableStep(provider, step, err)
	}
	return nil
}

func (p *providerClient) get(ctx context.Context, target, accessToken, accept string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Orbit")
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	return req, nil
}

// oidcDiscovery is the part of the discovery document Orbit reads.
type oidcDiscovery struct {
	Issuer                string    `json:"issuer"`
	AuthorizationEndpoint string    `json:"authorization_endpoint"`
	TokenEndpoint         string    `json:"token_endpoint"`
	UserinfoEndpoint      *string   `json:"userinfo_endpoint"`
	AuthMethods           *[]string `json:"token_endpoint_auth_methods_supported"`
}

// takesBasicAuth: client_secret_basic is the default when the provider lists no methods (Discovery 1.0,
// section 3); client_secret_post only when the provider lists it and not basic.
func (d *oidcDiscovery) takesBasicAuth() bool {
	if d.AuthMethods == nil {
		return true
	}
	basic, post := false, false
	for _, method := range *d.AuthMethods {
		basic = basic || method == "client_secret_basic"
		post = post || method == "client_secret_post"
	}
	return basic || !post
}

// discover reads {issuer}/.well-known/openid-configuration on every use. The document must name the
// configured issuer (OpenID Connect Discovery 1.0, section 4.3) and a userinfo endpoint.
func (p *providerClient) discover(ctx context.Context, credentials providerCredentials) (*oidcDiscovery, error) {
	provider := instance.OIDC
	if credentials.Issuer == "" {
		return nil, ProviderUnavailable
	}
	issuer := strings.TrimRight(credentials.Issuer, "/")
	req, err := p.get(ctx, issuer+"/.well-known/openid-configuration", "", "application/json")
	if err != nil {
		return nil, unavailableStep(provider, "discovery", err)
	}
	var raw struct {
		Issuer                *string   `json:"issuer"`
		AuthorizationEndpoint *string   `json:"authorization_endpoint"`
		TokenEndpoint         *string   `json:"token_endpoint"`
		UserinfoEndpoint      *string   `json:"userinfo_endpoint"`
		AuthMethods           *[]string `json:"token_endpoint_auth_methods_supported"`
	}
	if err := p.readJSON(provider, "discovery", req, &raw); err != nil {
		return nil, err
	}
	if raw.Issuer == nil || raw.AuthorizationEndpoint == nil || raw.TokenEndpoint == nil {
		return nil, unavailableStep(provider, "discovery", errors.New("missing field"))
	}
	for _, endpoint := range []*string{raw.AuthorizationEndpoint, raw.TokenEndpoint, raw.UserinfoEndpoint} {
		if endpoint == nil {
			continue
		}
		if _, err := rsURL(*endpoint); err != nil {
			return nil, unavailableStep(provider, "discovery", err)
		}
	}
	discovery := &oidcDiscovery{Issuer: *raw.Issuer, AuthorizationEndpoint: *raw.AuthorizationEndpoint,
		TokenEndpoint: *raw.TokenEndpoint, UserinfoEndpoint: raw.UserinfoEndpoint, AuthMethods: raw.AuthMethods}
	if strings.TrimRight(discovery.Issuer, "/") != issuer {
		slog.Warn("the OpenID Connect discovery document names another issuer", "expected", issuer,
			"found", discovery.Issuer)
		return nil, ProviderUnavailable
	}
	if discovery.UserinfoEndpoint == nil {
		slog.Warn("the OpenID Connect provider has no userinfo endpoint", "issuer", issuer)
		return nil, ProviderUnavailable
	}
	return discovery, nil
}

// profile is code, then access token, then profile. GitHub sends token errors as 200 with `error`.
func (p *providerClient) profile(ctx context.Context, provider instance.Provider, credentials providerCredentials,
	redirectURI, code, pkceVerifier string) (*ProviderProfile, error) {
	var tokenURL string
	var discovery *oidcDiscovery
	switch provider {
	case instance.Google:
		tokenURL = p.endpoints.GoogleToken
	case instance.GitHub:
		tokenURL = p.endpoints.GithubToken
	default:
		d, err := p.discover(ctx, credentials)
		if err != nil {
			return nil, err
		}
		discovery, tokenURL = d, d.TokenEndpoint
	}
	form := [][2]string{{"grant_type", "authorization_code"}, {"code", code}, {"redirect_uri", redirectURI},
		{"code_verifier", pkceVerifier}}
	basic := discovery != nil && discovery.takesBasicAuth()
	if !basic {
		form = append(form, [2]string{"client_id", credentials.ClientID},
			[2]string{"client_secret", credentials.ClientSecret})
	}
	encoded := make([]string, len(form))
	for i, pair := range form {
		encoded[i] = formEncode(pair[0]) + "=" + formEncode(pair[1])
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(strings.Join(encoded, "&")))
	if err != nil {
		return nil, unavailableStep(provider, "token request", err)
	}
	req.Header.Set("User-Agent", "Orbit")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if basic {
		// RFC 6749 section 2.3.1: both parts are form-encoded before they go into the header.
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString(
			[]byte(formEncode(credentials.ClientID)+":"+formEncode(credentials.ClientSecret))))
	}
	var token struct {
		AccessToken *string `json:"access_token"`
		Error       *string `json:"error"`
	}
	if err := p.readJSON(provider, "token", req, &token); err != nil {
		return nil, err
	}
	if token.AccessToken == nil {
		slog.Warn("provider refused the code", "provider", string(provider), "error", token.Error)
		return nil, ProviderUnavailable
	}
	switch provider {
	case instance.Google:
		return p.googleProfile(ctx, *token.AccessToken)
	case instance.GitHub:
		return p.githubProfile(ctx, *token.AccessToken)
	}
	return p.oidcProfile(ctx, discovery, *token.AccessToken)
}

func nonBlank(s *string) *string {
	if s == nil || strings.TrimSpace(*s) == "" {
		return nil
	}
	return s
}

func normalized(s string) *string { n := NormalizeEmail(s); return &n }

// oidcProfile: the identity key is the issuer and `sub` together (OpenID Connect Core 1.0, section 5.7).
func (p *providerClient) oidcProfile(ctx context.Context, discovery *oidcDiscovery, accessToken string) (*ProviderProfile, error) {
	provider := instance.OIDC
	req, err := p.get(ctx, *discovery.UserinfoEndpoint, accessToken, "application/json")
	if err != nil {
		return nil, unavailableStep(provider, "userinfo", err)
	}
	var user struct {
		Sub               *string         `json:"sub"`
		Email             *string         `json:"email"`
		EmailVerified     json.RawMessage `json:"email_verified"`
		Name              *string         `json:"name"`
		PreferredUsername *string         `json:"preferred_username"`
	}
	if err := p.readJSON(provider, "userinfo", req, &user); err != nil {
		return nil, err
	}
	if user.Sub == nil || *user.Sub == "" || len(*user.Sub) > 256 {
		return nil, ProviderUnavailable
	}
	email := nonBlank(user.Email)
	// Some providers send `email_verified` as the string "true".
	verified := string(user.EmailVerified) == "true" || string(user.EmailVerified) == `"true"`
	var verifiedEmail *string
	if email != nil && verified {
		verifiedEmail = normalized(*email)
	}
	username := nonBlank(user.PreferredUsername)
	name := nonBlank(user.Name)
	if name == nil {
		name = username
	}
	shown := verifiedEmail
	if shown == nil {
		shown = email
	}
	if shown == nil {
		shown = username
	}
	return &ProviderProfile{Provider: provider, Subject: strings.TrimRight(discovery.Issuer, "/") + " " + *user.Sub,
		DisplayName: providerDisplayName(name, email), Email: shown, VerifiedEmail: verifiedEmail}, nil
}

func (p *providerClient) googleProfile(ctx context.Context, accessToken string) (*ProviderProfile, error) {
	provider := instance.Google
	req, err := p.get(ctx, p.endpoints.GoogleUserinfo, accessToken, "")
	if err != nil {
		return nil, unavailableStep(provider, "userinfo", err)
	}
	var user struct {
		Sub           *string `json:"sub"`
		Email         *string `json:"email"`
		EmailVerified *bool   `json:"email_verified"`
		Name          *string `json:"name"`
	}
	if err := p.readJSON(provider, "userinfo", req, &user); err != nil {
		return nil, err
	}
	if user.Sub == nil || *user.Sub == "" || len(*user.Sub) > 256 {
		return nil, ProviderUnavailable
	}
	email := nonBlank(user.Email)
	var verifiedEmail *string
	if email != nil && user.EmailVerified != nil && *user.EmailVerified {
		verifiedEmail = normalized(*email)
	}
	shown := verifiedEmail
	if shown == nil {
		shown = email
	}
	return &ProviderProfile{Provider: provider, Subject: *user.Sub, DisplayName: providerDisplayName(user.Name, email),
		Email: shown, VerifiedEmail: verifiedEmail}, nil
}

func (p *providerClient) githubProfile(ctx context.Context, accessToken string) (*ProviderProfile, error) {
	provider := instance.GitHub
	get := func(path, step string, dst any) error {
		req, err := p.get(ctx, p.endpoints.GithubAPI+path, accessToken, "application/vnd.github+json")
		if err != nil {
			return unavailableStep(provider, step, err)
		}
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		return p.readJSON(provider, step, req, dst)
	}
	var user struct {
		ID    *uint64 `json:"id"`
		Login *string `json:"login"`
		Name  *string `json:"name"`
	}
	if err := get("user", "user", &user); err != nil {
		return nil, err
	}
	if user.ID == nil || user.Login == nil {
		return nil, unavailableStep(provider, "user", errors.New("missing field"))
	}
	var emails []struct {
		Email    *string `json:"email"`
		Primary  *bool   `json:"primary"`
		Verified *bool   `json:"verified"`
	}
	if err := get("user/emails", "user emails", &emails); err != nil {
		return nil, err
	}
	var verifiedEmail *string
	for _, e := range emails {
		if e.Email == nil || e.Primary == nil || e.Verified == nil {
			return nil, unavailableStep(provider, "user emails", errors.New("missing field"))
		}
	}
	for _, e := range emails {
		if *e.Primary && *e.Verified {
			verifiedEmail = normalized(*e.Email)
			break
		}
	}
	name := nonBlank(user.Name)
	if name == nil {
		name = user.Login
	}
	shown := verifiedEmail
	if shown == nil {
		shown = user.Login
	}
	return &ProviderProfile{Provider: provider, Subject: strconv.FormatUint(*user.ID, 10),
		DisplayName: providerDisplayName(name, nil), Email: shown, VerifiedEmail: verifiedEmail}, nil
}

// providerDisplayName is the name a new account starts with: the provider's name, else the email's local part,
// at most 100 characters.
func providerDisplayName(name, email *string) string {
	chosen := ""
	if name != nil {
		chosen = strings.TrimSpace(*name)
	}
	if chosen == "" && email != nil {
		chosen, _, _ = strings.Cut(*email, "@")
	}
	if chosen == "" {
		chosen = "Orbit user"
	}
	if utf8.RuneCountInString(chosen) > 100 {
		chosen = string([]rune(chosen)[:100])
	}
	return chosen
}
