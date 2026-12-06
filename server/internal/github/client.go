// Package github holds where GitHub is, one HTTP client and its errors, each member's GitHub App user token,
// reading pull requests, writing to them, inbox notices from webhook deliveries and the development demo.
// Everything here acts with a person's GitHub App user token; GitHub then applies that person's own permissions.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/httpx"
)

// apiVersion is the REST API version Orbit is written against.
const apiVersion = "2026-03-10"

const graphqlAccept = "application/vnd.github+json, application/vnd.github.merge-info-preview+json"

// ProblemInstance is the `instance` of every problem of the GitHub and integration routes. Orbit 0.5.1 always named
// the Discord route, and clients match it.
const ProblemInstance = "/api/public/v1/integrations/discord/events"

// Problem is integration_routes::ApiError::new.
func Problem(status int, code, title, detail string) *httpx.Error {
	return httpx.NewError(status, code, title, detail).WithInstance(ProblemInstance)
}

// Internal is ApiError::internal(..).cause(err).
func Internal(cause error) *httpx.Error {
	return httpx.Internal(cause).WithInstance(ProblemInstance)
}

// Endpoints is GithubEndpoints: where GitHub is. Production is github.com; tests and the demo point both URLs at
// one local server.
type Endpoints struct {
	// Web is https://github.com/: OAuth authorize and token exchange.
	Web string
	// API is https://api.github.com/: REST and GraphQL.
	API string
}

// Production is GithubEndpoints::production.
func Production() Endpoints {
	return Endpoints{Web: "https://github.com/", API: "https://api.github.com/"}
}

// Local is GithubEndpoints::local: {base}github/web/ and {base}github/api/.
func Local(base *url.URL) Endpoints {
	web, _ := base.Parse("github/web/")
	api, _ := base.Parse("github/api/")
	return Endpoints{Web: web.String(), API: api.String()}
}

// ErrorKind is the variant of GithubError: what went wrong, by what the caller should do about it.
type ErrorKind int

const (
	// Unauthorized: the token is invalid or revoked (401), or GitHub refused an OAuth code or refresh token.
	Unauthorized ErrorKind = iota
	// NotFound: 404, or 403 without a reason: GitHub hides what the person may not see.
	NotFound
	Forbidden
	Unprocessable
	RateLimited
	Conflict
	MethodNotAllowed
	Network
	Unexpected
)

// Error is GithubError.
type Error struct {
	Kind ErrorKind
	// Message is GitHub's message for Forbidden, Unprocessable, Conflict and MethodNotAllowed.
	Message        string
	RetryAfterSecs uint64
	// Status is the HTTP status of Unexpected.
	Status int
}

func (e *Error) Error() string { return fmt.Sprintf("GitHub error %d: %s", e.Kind, e.Message) }

func githubError(kind ErrorKind) *Error { return &Error{Kind: kind} }

// IsKind reports whether err is a GithubError of kind.
func IsKind(err error, kind ErrorKind) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == kind
}

// API is GithubError::into_api.
func (e *Error) API() *httpx.Error {
	says := "GitHub says: " + e.Message
	switch e.Kind {
	case NotFound:
		return Problem(http.StatusNotFound, "pull_not_found", "Not found",
			"The pull request was not found, or your GitHub account cannot see it.")
	case Forbidden:
		if e.Message == "" {
			return githubError(NotFound).API()
		}
		return Problem(http.StatusForbidden, "github_forbidden", "GitHub refused", says)
	case Unauthorized:
		return Problem(http.StatusConflict, "github_reconnect", "Reconnect GitHub",
			"GitHub no longer accepts your connection. Connect GitHub again.")
	case RateLimited:
		return Problem(http.StatusTooManyRequests, "github_rate_limited", "GitHub rate limit",
			fmt.Sprintf("GitHub asks to wait %d seconds. Try again later.", e.RetryAfterSecs))
	case Unprocessable, MethodNotAllowed:
		return Problem(http.StatusUnprocessableEntity, "github_refused", "GitHub refused", says)
	case Conflict:
		return Problem(http.StatusConflict, "github_conflict", "GitHub conflict", says)
	default:
		return Problem(http.StatusBadGateway, "github_unavailable", "GitHub unavailable",
			"Orbit could not get an answer from GitHub. Try again.")
	}
}

// APIError is into_api for any error a GitHub call returns: a GithubError, or else a 500.
func APIError(err error) *httpx.Error {
	var e *Error
	if errors.As(err, &e) {
		return e.API()
	}
	return Internal(err)
}

// OAuthTokens are the tokens of GitHub's OAuth token endpoint. Expiry fields are nil when the app does not expire
// tokens.
type OAuthTokens struct {
	AccessToken           string
	ExpiresIn             *int64
	RefreshToken          *string
	RefreshTokenExpiresIn *int64
}

// Client is GithubClient: one HTTP client for GitHub, with no redirects and short timeouts.
type Client struct {
	http      *http.Client
	endpoints Endpoints
}

// NewClient is GithubClient::new.
func NewClient(endpoints Endpoints) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	return &Client{
		http: &http.Client{
			Transport: transport,
			Timeout:   20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		endpoints: endpoints,
	}
}

// Endpoints are the client's GitHub URLs.
func (c *Client) Endpoints() Endpoints { return c.endpoints }

// AuthorizeURL is https://github.com/login/oauth/authorize with PKCE (S256).
func (c *Client) AuthorizeURL(clientID, redirectURI, state, codeChallenge string) string {
	return c.endpoints.Web + "login/oauth/authorize?" + formPairs([][2]string{
		{"client_id", clientID},
		{"redirect_uri", redirectURI},
		{"state", state},
		{"code_challenge", codeChallenge},
		{"code_challenge_method", "S256"},
	})
}

// OAuthToken is the OAuth token endpoint: a code exchange or a refresh. GitHub answers 200 with `error` for a bad
// code or refresh token; that is Unauthorized.
func (c *Client) OAuthToken(ctx context.Context, form [][2]string) (*OAuthTokens, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoints.Web+"login/oauth/access_token",
		strings.NewReader(formPairs(form)))
	if err != nil {
		return nil, githubError(Network)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("User-Agent", "Orbit")
	body, err := c.do(request)
	if err != nil {
		return nil, err
	}
	var reply struct {
		Error                 *string `json:"error"`
		AccessToken           *string `json:"access_token"`
		ExpiresIn             *int64  `json:"expires_in"`
		RefreshToken          *string `json:"refresh_token"`
		RefreshTokenExpiresIn *int64  `json:"refresh_token_expires_in"`
	}
	if json.Unmarshal(body, &reply) != nil {
		return nil, githubError(Network)
	}
	if reply.Error != nil {
		slog.Warn("GitHub refused an OAuth token request", "error", *reply.Error)
		// The app's own client is wrong (secret rotated on GitHub): not the member's fault.
		if *reply.Error == "incorrect_client_credentials" {
			return nil, &Error{Kind: Forbidden, Message: "GitHub rejected this workspace's GitHub App credentials. " +
				"Ask an admin to re-create the GitHub App."}
		}
	}
	if reply.AccessToken == nil || *reply.AccessToken == "" {
		return nil, githubError(Unauthorized)
	}
	tokens := &OAuthTokens{AccessToken: *reply.AccessToken, ExpiresIn: reply.ExpiresIn,
		RefreshTokenExpiresIn: reply.RefreshTokenExpiresIn}
	if reply.RefreshToken != nil && *reply.RefreshToken != "" {
		tokens.RefreshToken = reply.RefreshToken
	}
	return tokens, nil
}

// Rest is a REST call relative to the API root (repos/o/r/pulls/1), decoded as a JSON value. An empty token
// sends no Authorization. body nil sends none.
func (c *Client) Rest(ctx context.Context, token, method, path string, body any) (any, error) {
	raw, err := c.send(ctx, token, method, path, body, "application/vnd.github+json")
	if err != nil {
		return nil, err
	}
	value, err := decodeValue(raw)
	if err != nil {
		return nil, githubError(Network)
	}
	return value, nil
}

// RestEmpty is a REST call whose answer has no body Orbit needs.
func (c *Client) RestEmpty(ctx context.Context, token, method, path string, body any) error {
	_, err := c.send(ctx, token, method, path, body, "application/vnd.github+json")
	return err
}

// GraphQL is a GraphQL query. GraphQL `errors` become NotFound (NOT_FOUND), Forbidden (FORBIDDEN), RateLimited
// (RATE_LIMITED) or Unprocessable with the first message.
func (c *Client) GraphQL(ctx context.Context, token, query string, variables any) (any, error) {
	body := map[string]any{"query": query, "variables": variables}
	// `mergeStateStatus` has been behind this preview; asking for it is harmless where it is not.
	raw, err := c.send(ctx, token, http.MethodPost, "graphql", body, graphqlAccept)
	if err != nil {
		return nil, err
	}
	reply, err := decodeValue(raw)
	if err != nil {
		return nil, githubError(Network)
	}
	object, ok := reply.(map[string]any)
	if !ok {
		return nil, githubError(Network)
	}
	if errorsValue, present := object["errors"]; present {
		list, ok := errorsValue.([]any)
		if !ok {
			return nil, githubError(Network)
		}
		for _, item := range list {
			fields, ok := item.(map[string]any)
			if !ok {
				return nil, githubError(Network)
			}
			if _, ok := optionalString(fields, "type"); !ok {
				return nil, githubError(Network)
			}
			if _, ok := optionalString(fields, "message"); !ok {
				return nil, githubError(Network)
			}
		}
		if len(list) > 0 {
			first := list[0].(map[string]any)
			kind, _ := optionalString(first, "type")
			message, _ := optionalString(first, "message")
			switch kind {
			case "NOT_FOUND":
				return nil, githubError(NotFound)
			case "FORBIDDEN":
				return nil, &Error{Kind: Forbidden, Message: message}
			case "RATE_LIMITED":
				return nil, &Error{Kind: RateLimited, RetryAfterSecs: 60}
			default:
				return nil, &Error{Kind: Unprocessable, Message: message}
			}
		}
	}
	data := object["data"]
	if data == nil {
		return nil, githubError(Network)
	}
	return data, nil
}

// optionalString is an optional string field: absent is "", a string is itself, anything else fails.
func optionalString(object map[string]any, key string) (string, bool) {
	value, present := object[key]
	if !present {
		return "", true
	}
	text, ok := value.(string)
	return text, ok
}

func (c *Client) send(ctx context.Context, token, method, path string, body any, accept string) ([]byte, error) {
	target, ok := c.apiURL(path)
	if !ok {
		return nil, githubError(NotFound)
	}
	var reader io.Reader
	if body != nil {
		encoded, err := marshal(body)
		if err != nil {
			return nil, githubError(Network)
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, githubError(Network)
	}
	request.Header.Set("Accept", accept)
	request.Header.Set("X-GitHub-Api-Version", apiVersion)
	request.Header.Set("User-Agent", "Orbit")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return c.do(request)
}

// apiURL is the API root joined with path (url::Url::join), refused when it leaves the API root: paths carry names
// from users (owner, repo, file).
func (c *Client) apiURL(path string) (string, bool) {
	base, err := url.Parse(c.endpoints.API)
	if err != nil {
		return "", false
	}
	reference, err := url.Parse(strings.TrimLeft(path, "/"))
	if err != nil {
		return "", false
	}
	target := base.ResolveReference(reference).String()
	return target, strings.HasPrefix(target, c.endpoints.API)
}

// do sends request and returns the body of a 2xx answer; any other answer is its GithubError (check).
func (c *Client) do(request *http.Request) ([]byte, error) {
	response, err := c.http.Do(request)
	if err != nil {
		return nil, githubError(Network)
	}
	defer response.Body.Close()
	body, readErr := io.ReadAll(response.Body)
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		if readErr != nil {
			return nil, githubError(Network)
		}
		return body, nil
	}
	return nil, check(response, body)
}

// check maps a non-2xx answer to a GithubError.
func check(response *http.Response, body []byte) error {
	status := response.StatusCode
	retryAfter, retrySet := parseU64(response.Header.Get("Retry-After"))
	exhausted := response.Header.Get("X-RateLimit-Remaining") == "0"
	reset, resetSet := parseU64(response.Header.Get("X-RateLimit-Reset"))
	message := ""
	if value, err := decodeValue(body); err == nil {
		message, _ = at(value, "message").(string)
	}
	switch {
	case status == 401:
		return githubError(Unauthorized)
	case (status == 403 || status == 429) && (exhausted || retrySet || status == 429):
		wait := uint64(60)
		switch {
		case retrySet:
			wait = retryAfter
		case resetSet:
			now := uint64(max(time.Now().Unix(), 0))
			wait = 0
			if reset > now {
				wait = reset - now
			}
		}
		return &Error{Kind: RateLimited, RetryAfterSecs: wait}
	case status == 403:
		return &Error{Kind: Forbidden, Message: message}
	case status == 404:
		return githubError(NotFound)
	case status == 405:
		return &Error{Kind: MethodNotAllowed, Message: message}
	case status == 409:
		return &Error{Kind: Conflict, Message: message}
	case status == 422:
		return &Error{Kind: Unprocessable, Message: message}
	default:
		return &Error{Kind: Unexpected, Status: status}
	}
}

// parseU64 is a header value as uint64; false when absent or not a number.
func parseU64(text string) (uint64, bool) {
	n, err := strconv.ParseUint(strings.TrimPrefix(text, "+"), 10, 64)
	return n, err == nil && !strings.HasPrefix(text, "+-")
}

// formPairs is form_urlencoded's serializer: pairs in order, joined with &.
func formPairs(pairs [][2]string) string {
	var b strings.Builder
	for i, pair := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(FormEncode(pair[0]))
		b.WriteByte('=')
		b.WriteString(FormEncode(pair[1]))
	}
	return b.String()
}

// FormEncode is form_urlencoded::byte_serialize: letters, digits and *-._ stay, a space is +, every other byte is
// %XX.
func FormEncode(text string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '*', c == '-', c == '.', c == '_':
			b.WriteByte(c)
		case c == ' ':
			b.WriteByte('+')
		default:
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}

// pathSegment is a path segment as Orbit sends it to GitHub: byte_serialize with + as %20.
func pathSegment(segment string) string {
	return strings.ReplaceAll(FormEncode(segment), "+", "%20")
}

// marshal encodes a JSON body: no HTML escaping, object keys sorted (map[string]any).
func marshal(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// decodeValue decodes one JSON value, numbers kept as json.Number.
func decodeValue(body []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("trailing data")
	}
	return value, nil
}

// at indexes a decoded value: a string key of an object or an int index of an array; anything else is
// null (nil).
func at(value any, path ...any) any {
	for _, step := range path {
		switch key := step.(type) {
		case string:
			object, ok := value.(map[string]any)
			if !ok {
				return nil
			}
			value = object[key]
		case int:
			list, ok := value.([]any)
			if !ok || key >= len(list) {
				return nil
			}
			value = list[key]
		}
	}
	return value
}

// asStr is Value::as_str.
func asStr(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok
}

// asI64 is Value::as_i64: an integer that fits i64 (not a float such as 1.0).
func asI64(value any) (int64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(string(number), 10, 64)
	return n, err == nil
}

// asU64 is Value::as_u64.
func asU64(value any) (uint64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(string(number), 10, 64)
	return n, err == nil
}

// asBool is Value::as_bool.
func asBool(value any) (bool, bool) {
	b, ok := value.(bool)
	return b, ok
}

// isTrue is `value == true`.
func isTrue(value any) bool {
	b, ok := value.(bool)
	return ok && b
}

// equalsStr is `value == "text"`.
func equalsStr(value any, text string) bool {
	s, ok := value.(string)
	return ok && s == text
}

// text is `value.as_str().unwrap_or_default()`.
func text(value any) string {
	s, _ := value.(string)
	return s
}

// integer is `value.as_i64().unwrap_or_default()`.
func integer(value any) int64 {
	n, _ := asI64(value)
	return n
}

// strOr is `value.as_str().unwrap_or(fallback)`.
func strOr(value any, fallback string) string {
	if s, ok := value.(string); ok {
		return s
	}
	return fallback
}

// optStr is `value.as_str().map(str::to_owned)`.
func optStr(value any) *string {
	if s, ok := value.(string); ok {
		return &s
	}
	return nil
}

// optI64 is `value.as_i64()`.
func optI64(value any) *int64 {
	if n, ok := asI64(value); ok {
		return &n
	}
	return nil
}

// list is `value.as_array().unwrap_or_default()`.
func list(value any) []any {
	items, _ := value.([]any)
	return items
}
