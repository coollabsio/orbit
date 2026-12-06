package linear

// A small typed Linear GraphQL client for the import.
//
//   - Every API request is POST /graphql with Authorization: <personal API key> (no Bearer: that prefix is for
//     OAuth tokens).
//   - Requests are sequential per import and spaced by a rate limiter (default 0.6 per second). After each response
//     the X-RateLimit-*-Remaining headers are read: when the hourly request or complexity budget is nearly spent,
//     the client waits for its reset.
//   - A rate-limited answer (429, or an error whose extensions.code is RATELIMITED) waits for Retry-After or the
//     reset header, then retries; network errors and 5xx retry with bounded exponential backoff.
//   - Lists use Relay paging with an explicit first and follow pageInfo.endCursor.
//   - Files on uploads.linear.app need the same Authorization header. The key is sent only to HTTPS hosts under
//     linear.app; a redirect elsewhere is followed without it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/notion"
	"github.com/coollabsio/orbit/server/internal/taskimport"
)

// DefaultEndpoint is the production GraphQL endpoint.
const DefaultEndpoint = "https://api.linear.app/graphql"

// uploadHost is where Linear serves uploaded files.
const uploadHost = "uploads.linear.app"

// lowComplexity: below this many complexity points left in the hour, wait for the reset before the next query
// (an issue page costs about 5,000).
const lowComplexity = 20_000

// rateLimitNotice: a pause longer than this is a rate-limit wait, not the spacing between requests.
const rateLimitNotice = 5 * time.Second

// ClientConfig is LinearClientConfig. DefaultClientConfig is right for production; tests change the endpoint and
// speed.
type ClientConfig struct {
	Endpoint          string
	RequestsPerSecond float64
	// MaxAttempts per request, including the first (minimum 1).
	MaxAttempts    uint32
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	// MaxRetryAfter: a rate-limit wait longer than this fails with a RateLimited error instead of sleeping, so the
	// job can reschedule itself.
	MaxRetryAfter   time.Duration
	RequestTimeout  time.Duration
	DownloadTimeout time.Duration
	// LoopbackFilePort treats http://127.0.0.1:<port> as the Linear file host (it gets the key) and follows
	// redirects to other loopback ports (without it). For tests and the development mock only.
	LoopbackFilePort uint16
}

func DefaultClientConfig() ClientConfig {
	return ClientConfig{
		Endpoint:          DefaultEndpoint,
		RequestsPerSecond: 0.6,
		MaxAttempts:       5,
		InitialBackoff:    500 * time.Millisecond,
		MaxBackoff:        30 * time.Second,
		MaxRetryAfter:     5 * time.Minute,
		RequestTimeout:    60 * time.Second,
		DownloadTimeout:   120 * time.Second,
	}
}

// ErrorKind is the variant of LinearError.
type ErrorKind int

const (
	// KindUnauthorized: the key is invalid, expired or revoked.
	KindUnauthorized ErrorKind = iota
	KindForbidden
	KindNotFound
	// KindRateLimited: still rate limited after the allowed attempts, or the wait exceeded MaxRetryAfter.
	KindRateLimited
	// KindAPI is any other error (after retries for 5xx).
	KindAPI
	KindHTTP
	KindDecode
	// KindFileNotAllowed: the file URL is not a Linear upload, or a redirect left HTTPS.
	KindFileNotAllowed
	KindFileTooLarge
	KindConfig
)

// Error is LinearError. Messages never contain the key.
type Error struct {
	Kind       ErrorKind
	Message    string
	Status     uint16
	RetryAfter *time.Duration
	Limit      uint64
}

func (e *Error) Error() string {
	switch e.Kind {
	case KindUnauthorized:
		return "the Linear API key is invalid or was revoked: " + e.Message
	case KindForbidden:
		return "the Linear API key has no access to this resource: " + e.Message
	case KindNotFound:
		return "the Linear object was not found: " + e.Message
	case KindRateLimited:
		return "Linear kept rate limiting the requests"
	case KindAPI:
		return fmt.Sprintf("Linear API error %d: %s", e.Status, e.Message)
	case KindHTTP:
		return "the request to Linear failed: " + e.Message
	case KindDecode:
		return "could not decode the Linear response: " + e.Message
	case KindFileNotAllowed:
		return "the file URL is not a Linear upload"
	case KindFileTooLarge:
		return fmt.Sprintf("the file is larger than %d bytes", e.Limit)
	}
	return "invalid Linear client configuration: " + e.Message
}

func kindOf(err error) (ErrorKind, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind, true
	}
	return 0, false
}

// DownloadedFile is a downloaded Linear upload.
type DownloadedFile struct {
	Bytes []byte
	// FileName is a sanitized file name from Content-Disposition, else the URL's last path segment.
	FileName string
}

// Client is LinearClient. Clones share the rate limiter.
type Client struct {
	api, files    *http.Client
	authorization string
	endpoint      *url.URL
	config        ClientConfig
	limiter       *taskimport.RateLimiter
	filePolicy    filePolicy

	mu sync.Mutex
	// rateLimitedUntil is set when a request failed with KindRateLimited: when Linear lets it go on.
	rateLimitedUntil *time.Time
}

// filePolicy: loopback 0 is FilePolicy::Linear, else FilePolicy::Loopback(port).
type filePolicy struct{ loopback uint16 }

// sendsKey: whether a request to u may carry the key.
func (p filePolicy) sendsKey(u *url.URL) bool {
	if p.loopback == 0 {
		return IsLinearHost(u)
	}
	return isLoopback(u) && u.Port() == strconv.Itoa(int(p.loopback))
}

// isUpload: whether u is a Linear upload the import downloads.
func (p filePolicy) isUpload(u *url.URL) bool {
	if p.loopback == 0 {
		return IsLinearHost(u) && strings.ToLower(u.Hostname()) == uploadHost
	}
	return p.sendsKey(u)
}

// mayFollow: whether a redirect may lead to u (the key goes along only if sendsKey).
func (p filePolicy) mayFollow(u *url.URL) bool {
	if p.loopback == 0 {
		return u.Scheme == "https" && u.User == nil
	}
	return isLoopback(u)
}

func isLoopback(u *url.URL) bool { return u.Scheme == "http" && u.Hostname() == "127.0.0.1" }

// IsLinearHost: true for HTTPS URLs on the default port, without credentials, on linear.app or one of its
// subdomains: the only hosts that receive the API key.
func IsLinearHost(u *url.URL) bool {
	if u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host != "" && (host == "linear.app" || strings.HasSuffix(host, ".linear.app"))
}

// NewClient builds a client for a personal API key.
func NewClient(key string, config ClientConfig) (*Client, error) {
	key = taskimport.TrimSpace(key)
	if key == "" {
		return nil, &Error{Kind: KindConfig, Message: "the key is empty"}
	}
	for i := 0; i < len(key); i++ {
		// http::HeaderValue::from_str: visible ASCII, space and tab.
		if c := key[i]; (c < 0x20 && c != '\t') || c == 0x7f || c >= 0x80 {
			return nil, &Error{Kind: KindConfig, Message: "the key contains invalid characters"}
		}
	}
	endpoint, err := url.Parse(taskimport.TrimSpace(config.Endpoint))
	if err != nil {
		return nil, &Error{Kind: KindConfig, Message: "endpoint: " + err.Error()}
	}
	if endpoint.Scheme != "https" && endpoint.Scheme != "http" {
		return nil, &Error{Kind: KindConfig, Message: "endpoint must be http(s)"}
	}
	return &Client{
		api:           taskimport.HTTPClient(config.RequestTimeout),
		files:         taskimport.HTTPClient(config.DownloadTimeout),
		authorization: key,
		endpoint:      endpoint,
		config:        config,
		limiter:       taskimport.PerSecond(config.RequestsPerSecond),
		filePolicy:    filePolicy{loopback: config.LoopbackFilePort},
	}, nil
}

// String hides the key.
func (c *Client) String() string { return "LinearClient { endpoint: " + c.endpoint.String() + ", .. }" }

// IsUploadURL: whether raw is a Linear upload (a file the import downloads and attaches).
func (c *Client) IsUploadURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.IsAbs() && c.filePolicy.isUpload(u)
}

// Viewer is the key's user: it validates the key.
func (c *Client) Viewer(ctx context.Context) (User, error) {
	var data struct {
		Viewer User `json:"viewer"`
	}
	err := c.query(ctx, "query { viewer { "+userFields+" } }", map[string]any{}, &data)
	return data.Viewer, err
}

func (c *Client) Organization(ctx context.Context) (Organization, error) {
	var data struct {
		Organization Organization `json:"organization"`
	}
	err := c.query(ctx, "query { organization { name urlKey } }", map[string]any{}, &data)
	return data.Organization, err
}

// Teams is the teams the key's user can see, archived ones included. Stops after max.
func (c *Client) Teams(ctx context.Context, max int) ([]LinearTeam, error) {
	return paginate[LinearTeam](ctx, c, "query($after: String) { teams(first: 100, after: $after, includeArchived: true) "+
		"{ nodes { "+teamFields+" } pageInfo { hasNextPage endCursor } } }", map[string]any{}, []string{"teams"}, max)
}

// States is the team's workflow states.
func (c *Client) States(ctx context.Context, teamID string) ([]WorkflowState, error) {
	return paginate[WorkflowState](ctx, c, "query($id: String!, $after: String) { team(id: $id) { states(first: 100, "+
		"after: $after) { nodes { "+stateFields+" } pageInfo { hasNextPage endCursor } } } }",
		map[string]any{"id": teamID}, []string{"team", "states"}, math.MaxInt)
}

// IssuePage is one page of the team's issues, archived ones too, oldest first, after the cursor after (nil for
// the first page). Each issue's labels, relations, attachments and comments are complete. Returns the page and the
// cursor of the next one (nil after the last).
func (c *Client) IssuePage(ctx context.Context, teamID string, after *string) ([]Issue, *string, error) {
	var data json.RawMessage
	if err := c.query(ctx, fmt.Sprintf("query($id: String!, $after: String) { team(id: $id) { issues(first: %d, "+
		"after: $after, includeArchived: true, orderBy: createdAt) { nodes { %s } "+
		"pageInfo { hasNextPage endCursor } } } }", issuePage, issueFields()),
		map[string]any{"id": teamID, "after": after}, &data); err != nil {
		return nil, nil, err
	}
	raw, ok := pointer(data, "team", "issues")
	if !ok {
		return nil, nil, &Error{Kind: KindDecode, Message: "missing /team/issues"}
	}
	var page Connection[Issue]
	if err := json.Unmarshal(raw, &page); err != nil {
		return nil, nil, &Error{Kind: KindDecode, Message: err.Error()}
	}
	issues := page.Nodes
	for i := range issues {
		if err := c.complete(ctx, &issues[i]); err != nil {
			return nil, nil, err
		}
	}
	var next *string
	if cursor := page.PageInfo.EndCursor; cursor != nil && page.PageInfo.HasNextPage && (after == nil || *cursor != *after) {
		next = cursor
	}
	return issues, next, nil
}

// complete fetches the rest of each nested connection the issue page cut off.
func (c *Client) complete(ctx context.Context, issue *Issue) error {
	if err := rest(ctx, c, issue.ID, "labels", labelFields, &issue.Labels); err != nil {
		return err
	}
	if err := rest(ctx, c, issue.ID, "relations", relationFields, &issue.Relations); err != nil {
		return err
	}
	if err := rest(ctx, c, issue.ID, "attachments", attachmentFields, &issue.Attachments); err != nil {
		return err
	}
	return rest(ctx, c, issue.ID, "comments", commentFields, &issue.Comments)
}

func rest[T any](ctx context.Context, c *Client, issueID, name, fields string, connection *Connection[T]) error {
	if !connection.PageInfo.HasNextPage {
		return nil
	}
	after := connection.PageInfo.EndCursor
	connection.PageInfo.EndCursor = nil
	if after == nil {
		connection.PageInfo.HasNextPage = false
		return nil
	}
	more, err := paginate[T](ctx, c, fmt.Sprintf("query($id: String!, $after: String) { issue(id: $id) { %s(first: "+
		"%d, after: $after) { nodes { %s } pageInfo { hasNextPage endCursor } } } }", name, followUpPage, fields),
		map[string]any{"id": issueID, "after": *after}, []string{"issue", name}, math.MaxInt)
	if err != nil {
		return err
	}
	connection.Nodes = append(connection.Nodes, more...)
	connection.PageInfo = PageInfo{}
	return nil
}

// DownloadFile downloads a Linear upload with the key. It fails with KindFileTooLarge once more than maxBytes
// arrive.
func (c *Client) DownloadFile(ctx context.Context, raw string, maxBytes uint64) (DownloadedFile, error) {
	original, err := url.Parse(raw)
	if err != nil || !original.IsAbs() {
		return DownloadedFile{}, &Error{Kind: KindFileNotAllowed}
	}
	policy := c.filePolicy
	if !policy.isUpload(original) {
		return DownloadedFile{}, &Error{Kind: KindFileNotAllowed}
	}
	maxAttempts := max(c.config.MaxAttempts, 1)
	target := original
	redirects := 0
	attempt := uint32(0)
	var response *http.Response
	for {
		attempt++
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
		if err != nil {
			return DownloadedFile{}, &Error{Kind: KindFileNotAllowed}
		}
		if policy.sendsKey(target) {
			request.Header.Set("Authorization", c.authorization)
		}
		resp, err := c.files.Do(request)
		if err != nil {
			if ctx.Err() == nil && attempt < maxAttempts {
				if err := taskimport.Sleep(ctx, c.backoff(attempt)); err != nil {
					return DownloadedFile{}, httpError(err)
				}
				continue
			}
			return DownloadedFile{}, httpError(err)
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			location := resp.Header.Get("Location")
			resp.Body.Close()
			next, err := target.Parse(location)
			if location == "" || err != nil {
				return DownloadedFile{}, &Error{Kind: KindFileNotAllowed}
			}
			redirects++
			if redirects > 5 || !policy.mayFollow(next) {
				return DownloadedFile{}, &Error{Kind: KindFileNotAllowed}
			}
			target = next
			attempt = 0
			continue
		}
		if (resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests) && attempt < maxAttempts {
			resp.Body.Close()
			if err := taskimport.Sleep(ctx, c.backoff(attempt)); err != nil {
				return DownloadedFile{}, httpError(err)
			}
			continue
		}
		response = resp
		break
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return DownloadedFile{}, &Error{Kind: KindAPI, Status: uint16(response.StatusCode),
			Message: "the file host answered " + statusText(response.StatusCode)}
	}
	if response.ContentLength >= 0 && uint64(response.ContentLength) > maxBytes {
		return DownloadedFile{}, &Error{Kind: KindFileTooLarge, Limit: maxBytes}
	}
	dispositionName, hasName := taskimport.DispositionFileName(response.Header.Get("Content-Disposition"))
	data, err := io.ReadAll(io.LimitReader(response.Body, int64(min(maxBytes, math.MaxInt64-1))+1))
	if err != nil {
		return DownloadedFile{}, httpError(err)
	}
	if uint64(len(data)) > maxBytes {
		return DownloadedFile{}, &Error{Kind: KindFileTooLarge, Limit: maxBytes}
	}
	fileName := dispositionName
	if !hasName {
		fileName = lastSegment(original)
	}
	return DownloadedFile{Bytes: data, FileName: notion.SanitizeFileName(fileName)}, nil
}

// lastSegment is the URL's last path segment, percent-decoded (lossy UTF-8).
func lastSegment(u *url.URL) string {
	path := u.EscapedPath()
	segment := path[strings.LastIndex(path, "/")+1:]
	decoded, err := url.PathUnescape(segment)
	if err != nil {
		decoded = segment
	}
	return strings.ToValidUTF8(decoded, "�")
}

// statusText is reqwest's StatusCode Display: "404 Not Found".
func statusText(code int) string {
	if text := http.StatusText(code); text != "" {
		return strconv.Itoa(code) + " " + text
	}
	return strconv.Itoa(code)
}

// pointer follows object keys down a JSON value.
func pointer(data json.RawMessage, keys ...string) (json.RawMessage, bool) {
	for _, key := range keys {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(data, &object); err != nil {
			return nil, false
		}
		next, ok := object[key]
		if !ok {
			return nil, false
		}
		data = next
	}
	return data, true
}

// paginate follows pageInfo.endCursor of the connection at path (object keys into data) until the last page,
// stopping once max nodes arrived. The query takes $after.
func paginate[T any](ctx context.Context, c *Client, query string, variables map[string]any, path []string,
	max int) ([]T, error) {
	nodes := []T{}
	seen := map[string]bool{}
	for {
		var data json.RawMessage
		if err := c.query(ctx, query, variables, &data); err != nil {
			return nil, err
		}
		raw, ok := pointer(data, path...)
		if !ok {
			return nil, &Error{Kind: KindDecode, Message: "missing /" + strings.Join(path, "/")}
		}
		var page Connection[T]
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, &Error{Kind: KindDecode, Message: err.Error()}
		}
		nodes = append(nodes, page.Nodes...)
		if len(nodes) >= max {
			return nodes[:max], nil
		}
		cursor := page.PageInfo.EndCursor
		if cursor == nil || !page.PageInfo.HasNextPage || seen[*cursor] {
			return nodes, nil
		}
		seen[*cursor] = true
		variables["after"] = *cursor
	}
}

type graphqlResponse struct {
	Data   json.RawMessage `json:"data"`
	Errors []graphqlError  `json:"errors"`
}

type graphqlError struct {
	Message    *string        `json:"message"`
	Extensions map[string]any `json:"extensions"`
}

func (e graphqlError) code() string {
	code, _ := e.Extensions["code"].(string)
	return code
}

func (e graphqlError) isNotFound() bool {
	return e.Message != nil && strings.Contains(strings.ToLower(*e.Message), "not found")
}

func (c *Client) query(ctx context.Context, query string, variables map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return &Error{Kind: KindDecode, Message: err.Error()}
	}
	maxAttempts := max(c.config.MaxAttempts, 1)
	attempt := uint32(0)
	for {
		attempt++
		if err := c.limiter.Acquire(ctx); err != nil {
			return httpError(err)
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint.String(), bytes.NewReader(body))
		if err != nil {
			return &Error{Kind: KindConfig, Message: err.Error()}
		}
		request.Header.Set("Authorization", c.authorization)
		request.Header.Set("Accept", "application/json")
		request.Header.Set("Content-Type", "application/json")
		response, err := c.api.Do(request)
		if err != nil {
			if ctx.Err() == nil && attempt < maxAttempts {
				if err := taskimport.Sleep(ctx, c.backoff(attempt)); err != nil {
					return httpError(err)
				}
				continue
			}
			return httpError(err)
		}
		status := response.StatusCode
		limits := rateLimitsFrom(response.Header)
		raw, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			return httpError(err)
		}
		var parsed *graphqlResponse
		var candidate graphqlResponse
		if json.Unmarshal(raw, &candidate) == nil {
			parsed = &candidate
		}
		var errs []graphqlError
		if parsed != nil {
			errs = parsed.Errors
		}
		hasCode := func(wanted string) bool {
			for _, e := range errs {
				if e.code() == wanted {
					return true
				}
			}
			return false
		}
		var messages []string
		for _, e := range errs {
			if e.Message != nil {
				messages = append(messages, *e.Message)
			}
		}
		message := strings.Join(messages, "; ")

		if status == http.StatusTooManyRequests || hasCode("RATELIMITED") {
			var wait time.Duration
			if limits.retryAfter != nil {
				wait = *limits.retryAfter
			} else if reset, ok := limits.untilReset(); ok {
				wait = reset
			} else {
				wait = c.backoff(attempt)
			}
			if attempt >= maxAttempts || wait > c.config.MaxRetryAfter {
				c.mu.Lock()
				until := time.Now().Add(wait)
				c.rateLimitedUntil = &until
				c.mu.Unlock()
				return &Error{Kind: KindRateLimited, RetryAfter: &wait}
			}
			slog.Debug("Linear rate limited", "wait_ms", wait.Milliseconds())
			c.limiter.Pause(wait)
			continue
		}
		if status >= 500 {
			if attempt < maxAttempts {
				if err := taskimport.Sleep(ctx, c.backoff(attempt)); err != nil {
					return httpError(err)
				}
				continue
			}
			return &Error{Kind: KindAPI, Status: uint16(status), Message: message}
		}
		if wait, ok := limits.nearlySpent(); ok {
			c.limiter.Pause(min(wait, c.config.MaxRetryAfter))
		}
		if status == http.StatusUnauthorized || hasCode("AUTHENTICATION_ERROR") {
			return &Error{Kind: KindUnauthorized, Message: message}
		}
		if status == http.StatusForbidden || hasCode("FORBIDDEN") {
			return &Error{Kind: KindForbidden, Message: message}
		}
		for _, e := range errs {
			if e.isNotFound() {
				return &Error{Kind: KindNotFound, Message: message}
			}
		}
		if len(errs) > 0 || status < 200 || status > 299 {
			return &Error{Kind: KindAPI, Status: uint16(status), Message: message}
		}
		if parsed == nil || len(parsed.Data) == 0 || string(parsed.Data) == "null" {
			return &Error{Kind: KindDecode, Message: "the response has no data"}
		}
		if err := json.Unmarshal(parsed.Data, out); err != nil {
			return &Error{Kind: KindDecode, Message: err.Error()}
		}
		return nil
	}
}

// RateLimitWait is how long a Linear rate limit still holds the next request back; ok is false for the usual
// spacing between requests.
func (c *Client) RateLimitWait() (time.Duration, bool) {
	wait := c.limiter.Waiting()
	if rest, ok := c.rateLimitedRest(); ok && rest > wait {
		wait = rest
	}
	return wait, wait > rateLimitNotice
}

// RateLimitedFor is the rest of the wait Linear asked for when a request last failed with KindRateLimited (at
// least a minute, so a caller never retries right away).
func (c *Client) RateLimitedFor() (time.Duration, bool) {
	rest, ok := c.rateLimitedRest()
	return max(rest, time.Minute), ok
}

func (c *Client) rateLimitedRest() (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rateLimitedUntil == nil {
		return 0, false
	}
	return max(time.Until(*c.rateLimitedUntil), 0), true
}

func (c *Client) backoff(attempt uint32) time.Duration {
	return taskimport.Backoff(c.config.InitialBackoff, c.config.MaxBackoff, attempt)
}

// rateLimits is what the rate-limit headers of one response say. Resets are epoch milliseconds.
type rateLimits struct {
	retryAfter          *time.Duration
	requestsRemaining   *int64
	requestsReset       *int64
	complexityRemaining *int64
	complexityReset     *int64
}

func rateLimitsFrom(headers http.Header) rateLimits {
	number := func(name string) *int64 {
		value, err := strconv.ParseFloat(taskimport.TrimSpace(headers.Get(name)), 64)
		if err != nil || math.IsInf(value, 0) || math.IsNaN(value) {
			return nil
		}
		n := int64(value)
		return &n
	}
	var limits rateLimits
	if values := headers.Values("Retry-After"); len(values) > 0 {
		if wait, ok := taskimport.ParseRetryAfter(values[0]); ok {
			limits.retryAfter = &wait
		}
	}
	limits.requestsRemaining = number("X-Ratelimit-Requests-Remaining")
	limits.requestsReset = number("X-Ratelimit-Requests-Reset")
	limits.complexityRemaining = number("X-Ratelimit-Complexity-Remaining")
	limits.complexityReset = number("X-Ratelimit-Complexity-Reset")
	return limits
}

// maxOption is Option::max: None is less than any Some.
func maxOption(a, b *int64) *int64 {
	if a == nil {
		return b
	}
	if b == nil || *a >= *b {
		return a
	}
	return b
}

// untilReset is the wait until the later of the two resets.
func (l rateLimits) untilReset() (time.Duration, bool) {
	reset := maxOption(l.requestsReset, l.complexityReset)
	if reset == nil {
		return 0, false
	}
	return waitUntil(*reset), true
}

// nearlySpent is the wait before the next request when an hourly budget is (nearly) spent.
func (l rateLimits) nearlySpent() (time.Duration, bool) {
	var requests, complexity *int64
	if l.requestsRemaining != nil && *l.requestsRemaining <= 1 {
		requests = l.requestsReset
	}
	if l.complexityRemaining != nil && *l.complexityRemaining < lowComplexity {
		complexity = l.complexityReset
	}
	reset := maxOption(requests, complexity)
	if reset == nil {
		return 0, false
	}
	return waitUntil(*reset), true
}

func waitUntil(resetMillis int64) time.Duration {
	return time.Duration(max(resetMillis-time.Now().UnixMilli(), 0)) * time.Millisecond
}

// httpError is LinearError::Http without the URL (reqwest's without_url).
func httpError(err error) *Error {
	var urlError *url.Error
	if errors.As(err, &urlError) {
		err = urlError.Err
	}
	return &Error{Kind: KindHTTP, Message: err.Error()}
}
