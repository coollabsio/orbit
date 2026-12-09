package asana

// A small typed Asana API client for the import (https://developers.asana.com/reference).
//
//   - Every request carries Authorization: Bearer <personal access token>.
//   - Requests are sequential per import and spaced by a rate limiter (default 2 per second). Asana allows 150
//     requests per minute per token on free domains and 1,500 on paid ones, so 2/s fits every plan.
//   - 429 waits for Retry-After (seconds) and then pauses every request of this client; network errors and
//     500/502/503/504 retry with bounded exponential backoff. Every call here is a read, so retrying is safe.
//   - Lists use limit=100 and follow next_page.offset until it is null.
//   - File downloads use a separate HTTP client without the token that only follows redirects to allowlisted
//     Asana file hosts (IsAllowedAsanaFile).

import (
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
	"time"

	"github.com/coollabsio/orbit/server/internal/notion"
	"github.com/coollabsio/orbit/server/internal/taskimport"
)

// DefaultEndpoint is the production API root (DEFAULT_BASE_URL).
const DefaultEndpoint = "https://app.asana.com/api/1.0"

// ClientConfig is AsanaClientConfig. DefaultClientConfig is right for production; tests change the endpoint and
// speed.
type ClientConfig struct {
	// Endpoint is the API root without a trailing slash (base_url), e.g. https://app.asana.com/api/1.0.
	Endpoint string
	// RequestsPerSecond is the average request rate; requests are spaced 1 / RequestsPerSecond apart (0: no
	// spacing).
	RequestsPerSecond float64
	// MaxAttempts per request, including the first (minimum 1).
	MaxAttempts uint32
	// InitialBackoff is the first backoff for network and 5xx errors; it doubles per attempt.
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	// MaxRetryAfter: a Retry-After longer than this fails with KindRateLimited instead of sleeping, so a job can
	// reschedule itself.
	MaxRetryAfter   time.Duration
	RequestTimeout  time.Duration
	DownloadTimeout time.Duration
	// LoopbackFilePort also downloads files from http://127.0.0.1:<port> (a local fake Asana server) instead of the
	// Asana file hosts. For tests and the development mock only: it lifts the file host allowlist for that port.
	LoopbackFilePort uint16
}

func DefaultClientConfig() ClientConfig {
	return ClientConfig{
		Endpoint:          DefaultEndpoint,
		RequestsPerSecond: 2,
		MaxAttempts:       5,
		InitialBackoff:    500 * time.Millisecond,
		MaxBackoff:        30 * time.Second,
		MaxRetryAfter:     120 * time.Second,
		RequestTimeout:    60 * time.Second,
		DownloadTimeout:   120 * time.Second,
	}
}

// ErrorKind is the variant of AsanaError.
type ErrorKind int

const (
	// KindUnauthorized (401): the token is invalid, expired or revoked.
	KindUnauthorized ErrorKind = iota
	// KindForbidden (403): the token cannot read this object.
	KindForbidden
	// KindPaymentRequired (402): a feature of a paid Asana plan (e.g. dependencies on a free domain).
	KindPaymentRequired
	KindNotFound
	// KindRateLimited: still rate limited after the allowed attempts, or Retry-After exceeded MaxRetryAfter.
	KindRateLimited
	// KindAPI is any other error status (after retries for 5xx).
	KindAPI
	KindHTTP
	KindDecode
	// KindInvalidGID: a gid that is not numeric (never sent, to keep paths intact).
	KindInvalidGID
	// KindFileNotAllowed: the file URL (or a redirect) is not an allowlisted Asana file host.
	KindFileNotAllowed
	KindFileTooLarge
	KindConfig
)

// Error is AsanaError. Messages never contain the token or signed file URLs.
type Error struct {
	Kind    ErrorKind
	Message string
	Status  uint16
	// RetryAfter is the Retry-After of the last 429 (KindRateLimited), nil without one.
	RetryAfter *time.Duration
	Limit      uint64
}

func (e *Error) Error() string {
	switch e.Kind {
	case KindUnauthorized:
		return "the Asana token is invalid or was revoked: " + e.Message
	case KindForbidden:
		return "the Asana token has no access to this resource: " + e.Message
	case KindPaymentRequired:
		return "this needs a paid Asana plan: " + e.Message
	case KindNotFound:
		return "the Asana object was not found: " + e.Message
	case KindRateLimited:
		return "Asana kept rate limiting the requests"
	case KindAPI:
		return fmt.Sprintf("Asana API error %d: %s", e.Status, e.Message)
	case KindHTTP:
		return "the request to Asana failed: " + e.Message
	case KindDecode:
		return "could not decode the Asana response: " + e.Message
	case KindInvalidGID:
		return "invalid Asana id"
	case KindFileNotAllowed:
		return "the file URL is not an allowed Asana file host"
	case KindFileTooLarge:
		return fmt.Sprintf("the file is larger than %d bytes", e.Limit)
	}
	return "invalid Asana client configuration: " + e.Message
}

func kindOf(err error) (ErrorKind, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind, true
	}
	return 0, false
}

// isKind: err is an *Error of one of kinds.
func isKind(err error, kinds ...ErrorKind) bool {
	kind, ok := kindOf(err)
	if !ok {
		return false
	}
	for _, wanted := range kinds {
		if kind == wanted {
			return true
		}
	}
	return false
}

// DownloadedFile is a downloaded Asana-hosted file.
type DownloadedFile struct {
	Bytes []byte
	// FileName is a sanitized file name from the URL's last path segment.
	FileName string
}

// Client is AsanaClient.
type Client struct {
	api, files    *http.Client
	authorization string
	baseURL       string
	config        ClientConfig
	limiter       *taskimport.RateLimiter
	// loopback 0 is FilePolicy::Asana, else FilePolicy::Loopback(port).
	loopback uint16
}

// allows is FilePolicy::allows.
func (c *Client) allows(u *url.URL) bool {
	if c.loopback == 0 {
		return IsAllowedAsanaFile(u)
	}
	return u.Scheme == "http" && u.Hostname() == "127.0.0.1" && u.Port() == strconv.Itoa(int(c.loopback))
}

// IsAllowedAsanaFile: true when u is an Asana-hosted file the import may download: HTTPS on the default port, no
// credentials, on Asana's file host (asanausercontent.com) or one of Asana's private S3 buckets
// (asana-user-private-<region>), virtual-hosted (<bucket>.s3.amazonaws.com, <bucket>.s3.<region>.amazonaws.com or
// <bucket>.s3-<region>.amazonaws.com). An attachment's download_url points there; other attachment kinds (Google
// Drive, Dropbox, links) are never fetched, so a task cannot make Orbit request an arbitrary host.
func IsAllowedAsanaFile(u *url.URL) bool {
	if u.Scheme != "https" || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	if u.User != nil {
		if _, hasPassword := u.User.Password(); u.User.Username() != "" || hasPassword {
			return false
		}
	}
	host := strings.ToLower(u.Hostname())
	if host == "asanausercontent.com" {
		return true
	}
	rest, ok := strings.CutSuffix(host, ".amazonaws.com")
	if !ok {
		return false
	}
	bucket, endpoint, ok := strings.Cut(rest, ".")
	if !ok {
		return false
	}
	region := func(value string) bool {
		if value == "" {
			return false
		}
		for i := 0; i < len(value); i++ {
			if c := value[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
		return true
	}
	endpointOK := endpoint == "s3"
	if after, ok := strings.CutPrefix(endpoint, "s3."); ok && region(after) {
		endpointOK = true
	}
	if after, ok := strings.CutPrefix(endpoint, "s3-"); ok && region(after) {
		endpointOK = true
	}
	after, ok := strings.CutPrefix(bucket, "asana-user-private-")
	return endpointOK && ok && region(after)
}

// NewClient builds a client for a personal access token.
func NewClient(token string, config ClientConfig) (*Client, error) {
	token = taskimport.TrimSpace(token)
	if token == "" {
		return nil, &Error{Kind: KindConfig, Message: "the token is empty"}
	}
	for i := 0; i < len(token); i++ {
		// http::HeaderValue::from_str: visible ASCII, space and tab.
		if c := token[i]; (c < 0x20 && c != '\t') || c == 0x7f || c >= 0x80 {
			return nil, &Error{Kind: KindConfig, Message: "the token contains invalid characters"}
		}
	}
	baseURL := strings.TrimRight(config.Endpoint, "/")
	parsed, err := url.Parse(baseURL)
	if err != nil || !parsed.IsAbs() {
		message := "relative URL without a base"
		if err != nil {
			message = err.Error()
		}
		return nil, &Error{Kind: KindConfig, Message: "base URL: " + message}
	}
	if parsed.Scheme != "https" && parsed.Scheme != "http" {
		return nil, &Error{Kind: KindConfig, Message: "base URL must be http(s)"}
	}
	return &Client{
		api:           taskimport.HTTPClient(config.RequestTimeout),
		files:         taskimport.HTTPClient(config.DownloadTimeout),
		authorization: "Bearer " + token,
		baseURL:       baseURL,
		config:        config,
		limiter:       taskimport.PerSecond(config.RequestsPerSecond),
		loopback:      config.LoopbackFilePort,
	}, nil
}

// String hides the token.
func (c *Client) String() string {
	return "AsanaClient { base_url: " + strconv.Quote(c.baseURL) + ", .. }"
}

type param struct{ key, value string }

// Me is GET /users/me: it validates the token and returns its user.
func (c *Client) Me(ctx context.Context) (User, error) {
	var user User
	err := getOne(ctx, c, "/users/me", []param{{"opt_fields", "name,email"}}, &user)
	return user, err
}

// Workspaces is GET /workspaces: the workspaces and organizations of the token's user.
func (c *Client) Workspaces(ctx context.Context) ([]Workspace, error) {
	return getAll[Workspace](ctx, c, "/workspaces", []param{{"opt_fields", "name"}}, math.MaxInt)
}

// Projects is GET /projects?workspace=: the workspace's projects the user can see, archived ones included, with
// their team. Stops after max projects.
func (c *Client) Projects(ctx context.Context, workspaceGID string, max int) ([]Project, error) {
	workspace, err := checkedGID(workspaceGID)
	if err != nil {
		return nil, err
	}
	return getAll[Project](ctx, c, "/projects", []param{{"workspace", workspace},
		{"opt_fields", "name,archived,team.name"}}, max)
}

// Sections is GET /projects/{gid}/sections, in board order.
func (c *Client) Sections(ctx context.Context, projectGID string) ([]Named, error) {
	gid, err := checkedGID(projectGID)
	if err != nil {
		return nil, err
	}
	return getAll[Named](ctx, c, "/projects/"+gid+"/sections", []param{{"opt_fields", "name"}}, math.MaxInt)
}

// ProjectTasks is GET /projects/{gid}/tasks: every top-level task of the project, completed ones too (no
// completed_since), stopping after max.
func (c *Client) ProjectTasks(ctx context.Context, projectGID string, max int) ([]Task, error) {
	gid, err := checkedGID(projectGID)
	if err != nil {
		return nil, err
	}
	return getAll[Task](ctx, c, "/projects/"+gid+"/tasks", []param{{"opt_fields", taskFields}}, max)
}

// Subtasks is GET /tasks/{gid}/subtasks (one level).
func (c *Client) Subtasks(ctx context.Context, taskGID string, max int) ([]Task, error) {
	gid, err := checkedGID(taskGID)
	if err != nil {
		return nil, err
	}
	return getAll[Task](ctx, c, "/tasks/"+gid+"/subtasks", []param{{"opt_fields", taskFields}}, max)
}

// Stories is GET /tasks/{gid}/stories, oldest first (comments and system stories).
func (c *Client) Stories(ctx context.Context, taskGID string) ([]Story, error) {
	gid, err := checkedGID(taskGID)
	if err != nil {
		return nil, err
	}
	return getAll[Story](ctx, c, "/tasks/"+gid+"/stories", []param{{"opt_fields", storyFields}}, math.MaxInt)
}

// TimeEntries is GET /tasks/{gid}/time_tracking_entries. A domain without time tracking answers 402
// (KindPaymentRequired).
func (c *Client) TimeEntries(ctx context.Context, taskGID string) ([]TimeEntry, error) {
	gid, err := checkedGID(taskGID)
	if err != nil {
		return nil, err
	}
	return getAll[TimeEntry](ctx, c, "/tasks/"+gid+"/time_tracking_entries",
		[]param{{"opt_fields", timeEntryFields}}, math.MaxInt)
}

// Attachments is GET /attachments?parent=: the task's attachments without download URLs.
func (c *Client) Attachments(ctx context.Context, taskGID string) ([]Attachment, error) {
	gid, err := checkedGID(taskGID)
	if err != nil {
		return nil, err
	}
	return getAll[Attachment](ctx, c, "/attachments", []param{{"parent", gid}, {"opt_fields", attachmentFields}},
		math.MaxInt)
}

// Attachment is GET /attachments/{gid} with a fresh download_url (valid for about two minutes, so call it right
// before DownloadFile).
func (c *Client) Attachment(ctx context.Context, attachmentGID string) (Attachment, error) {
	gid, err := checkedGID(attachmentGID)
	if err != nil {
		return Attachment{}, err
	}
	var attachment Attachment
	err = getOne(ctx, c, "/attachments/"+gid, []param{{"opt_fields", "name,resource_subtype,size,download_url"}},
		&attachment)
	return attachment, err
}

// Dependencies is GET /tasks/{gid}/dependencies: the tasks this task waits for (it is blocked by them).
func (c *Client) Dependencies(ctx context.Context, taskGID string) ([]Named, error) {
	gid, err := checkedGID(taskGID)
	if err != nil {
		return nil, err
	}
	return getAll[Named](ctx, c, "/tasks/"+gid+"/dependencies", []param{{"opt_fields", "name"}}, math.MaxInt)
}

// followed are the redirect statuses reqwest follows.
func followed(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect:
		return true
	}
	return false
}

// DownloadFile downloads an Asana-hosted file. Only allowlisted URLs are fetched (redirects included); the token
// is never sent. It fails with KindFileTooLarge once more than maxBytes arrive.
func (c *Client) DownloadFile(ctx context.Context, raw string, maxBytes uint64) (DownloadedFile, error) {
	original, err := url.Parse(raw)
	if err != nil || !original.IsAbs() || !c.allows(original) {
		return DownloadedFile{}, &Error{Kind: KindFileNotAllowed}
	}
	maxAttempts := max(c.config.MaxAttempts, 1)
	attempt := uint32(0)
	var response *http.Response
	for response == nil {
		attempt++
		// One send: reqwest follows up to five allowed redirects; any other redirect is an error.
		target := original
		var (
			resp    *http.Response
			sendErr error
		)
		for redirects := 0; ; redirects++ {
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
			if err != nil {
				return DownloadedFile{}, &Error{Kind: KindFileNotAllowed}
			}
			if resp, sendErr = c.files.Do(request); sendErr != nil {
				break
			}
			location := resp.Header.Get("Location")
			if !followed(resp.StatusCode) || location == "" {
				break
			}
			resp.Body.Close()
			next, err := target.Parse(location)
			if err != nil || redirects >= 5 || !c.allows(next) {
				return DownloadedFile{}, &Error{Kind: KindFileNotAllowed}
			}
			target = next
		}
		if sendErr != nil {
			if ctx.Err() == nil && attempt < maxAttempts {
				if err := taskimport.Sleep(ctx, c.backoff(attempt)); err != nil {
					return DownloadedFile{}, httpError(err)
				}
				continue
			}
			return DownloadedFile{}, httpError(sendErr)
		}
		if (resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests) && attempt < maxAttempts {
			resp.Body.Close()
			if err := taskimport.Sleep(ctx, c.backoff(attempt)); err != nil {
				return DownloadedFile{}, httpError(err)
			}
			continue
		}
		response = resp
	}
	defer response.Body.Close()
	if !c.allows(response.Request.URL) {
		return DownloadedFile{}, &Error{Kind: KindFileNotAllowed}
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return DownloadedFile{}, &Error{Kind: KindAPI, Status: uint16(response.StatusCode),
			Message: "the file host answered " + statusText(response.StatusCode)}
	}
	if response.ContentLength >= 0 && uint64(response.ContentLength) > maxBytes {
		return DownloadedFile{}, &Error{Kind: KindFileTooLarge, Limit: maxBytes}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, int64(min(maxBytes, math.MaxInt64-1))+1))
	if err != nil {
		return DownloadedFile{}, httpError(err)
	}
	if uint64(len(data)) > maxBytes {
		return DownloadedFile{}, &Error{Kind: KindFileTooLarge, Limit: maxBytes}
	}
	return DownloadedFile{Bytes: data, FileName: notion.SanitizeFileName(lastSegment(original))}, nil
}

// lastSegment is the URL's last path segment, percent-decoded as percent_decode_str does (a % not followed by two
// hex digits stays), as lossy UTF-8.
func lastSegment(u *url.URL) string {
	path := u.EscapedPath()
	segment := path[strings.LastIndex(path, "/")+1:]
	var out strings.Builder
	for i := 0; i < len(segment); i++ {
		if segment[i] == '%' && i+2 < len(segment) && isHex(segment[i+1]) && isHex(segment[i+2]) {
			value, _ := strconv.ParseUint(segment[i+1:i+3], 16, 8)
			out.WriteByte(byte(value))
			i += 2
			continue
		}
		out.WriteByte(segment[i])
	}
	return strings.ToValidUTF8(out.String(), "�")
}

func isHex(c byte) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }

// statusText is reqwest's StatusCode Display: "404 Not Found".
func statusText(code int) string {
	if text := http.StatusText(code); text != "" {
		return strconv.Itoa(code) + " " + text
	}
	return strconv.Itoa(code)
}

func getOne(ctx context.Context, c *Client, path string, query []param, out any) error {
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := c.request(ctx, path, query, &envelope); err != nil {
		return err
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return &Error{Kind: KindDecode, Message: "missing field `data`"}
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		return &Error{Kind: KindDecode, Message: err.Error()}
	}
	return nil
}

// getAll follows next_page.offset until it is null, stopping once max items arrived.
func getAll[T any](ctx context.Context, c *Client, path string, query []param, max int) ([]T, error) {
	items := []T{}
	var offset *string
	seen := map[string]bool{}
	for {
		params := append(append([]param{}, query...), param{"limit", "100"})
		if offset != nil {
			params = append(params, param{"offset", *offset})
		}
		var page struct {
			Data     *[]T `json:"data"`
			NextPage *struct {
				Offset *string `json:"offset"`
			} `json:"next_page"`
		}
		if err := c.request(ctx, path, params, &page); err != nil {
			return nil, err
		}
		if page.Data == nil {
			return nil, &Error{Kind: KindDecode, Message: "missing field `data`"}
		}
		items = append(items, *page.Data...)
		if len(items) >= max {
			return items[:max], nil
		}
		if page.NextPage == nil || page.NextPage.Offset == nil || seen[*page.NextPage.Offset] {
			return items, nil
		}
		seen[*page.NextPage.Offset] = true
		offset = page.NextPage.Offset
	}
}

// encodeQuery is url::form_urlencoded in the given order (Go's url.Values sorts the keys).
func encodeQuery(query []param) string {
	parts := make([]string, 0, len(query))
	for _, p := range query {
		parts = append(parts, url.QueryEscape(p.key)+"="+url.QueryEscape(p.value))
	}
	return strings.Join(parts, "&")
}

func (c *Client) request(ctx context.Context, path string, query []param, out any) error {
	target := c.baseURL + path
	if _, err := url.Parse(target); err != nil {
		return &Error{Kind: KindConfig, Message: "request URL: " + err.Error()}
	}
	if len(query) > 0 {
		target += "?" + encodeQuery(query)
	}
	maxAttempts := max(c.config.MaxAttempts, 1)
	attempt := uint32(0)
	for {
		attempt++
		if err := c.limiter.Acquire(ctx); err != nil {
			return httpError(err)
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return &Error{Kind: KindConfig, Message: "request URL: " + err.Error()}
		}
		request.Header.Set("Authorization", c.authorization)
		request.Header.Set("Accept", "application/json")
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
		if status >= 200 && status <= 299 {
			raw, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil {
				return httpError(err)
			}
			if err := json.Unmarshal(raw, out); err != nil {
				return &Error{Kind: KindDecode, Message: err.Error()}
			}
			return nil
		}
		var retryAfter *time.Duration
		if values := response.Header.Values("Retry-After"); len(values) > 0 {
			if wait, ok := taskimport.ParseRetryAfter(values[0]); ok {
				retryAfter = &wait
			}
		}
		raw, _ := io.ReadAll(response.Body)
		response.Body.Close()
		message := errorMessage(raw)
		switch {
		case status == http.StatusTooManyRequests:
			wait := c.backoff(attempt)
			if retryAfter != nil {
				wait = *retryAfter
			}
			if attempt >= maxAttempts || wait > c.config.MaxRetryAfter {
				return &Error{Kind: KindRateLimited, RetryAfter: retryAfter}
			}
			slog.Debug("Asana rate limited", "wait_ms", wait.Milliseconds())
			c.limiter.Pause(wait)
		case (status == 500 || status == 502 || status == 503 || status == 504) && attempt < maxAttempts:
			if err := taskimport.Sleep(ctx, c.backoff(attempt)); err != nil {
				return httpError(err)
			}
		case status == http.StatusUnauthorized:
			return &Error{Kind: KindUnauthorized, Message: message}
		case status == http.StatusPaymentRequired:
			return &Error{Kind: KindPaymentRequired, Message: message}
		case status == http.StatusForbidden:
			return &Error{Kind: KindForbidden, Message: message}
		case status == http.StatusNotFound:
			return &Error{Kind: KindNotFound, Message: message}
		default:
			return &Error{Kind: KindAPI, Status: uint16(status), Message: message}
		}
	}
}

// errorMessage is the first message of an Asana error body ({"errors": [{"message": …}]}), or "".
func errorMessage(raw []byte) string {
	var body struct {
		Errors []struct {
			Message *string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return ""
	}
	for _, e := range body.Errors {
		if e.Message != nil {
			return *e.Message
		}
	}
	return ""
}

// checkedGID: Asana gids are decimal strings.
func checkedGID(raw string) (string, error) {
	if raw == "" || len(raw) > 32 {
		return "", &Error{Kind: KindInvalidGID}
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return "", &Error{Kind: KindInvalidGID}
		}
	}
	return raw, nil
}

func (c *Client) backoff(attempt uint32) time.Duration {
	return taskimport.Backoff(c.config.InitialBackoff, c.config.MaxBackoff, attempt)
}

// httpError is AsanaError::Http without the URL (reqwest's without_url).
func httpError(err error) *Error {
	var urlError *url.Error
	if errors.As(err, &urlError) {
		err = urlError.Err
	}
	return &Error{Kind: KindHTTP, Message: err.Error()}
}
