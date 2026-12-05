package trello

// A small typed Trello REST client for the import.
//
//   - Every request carries the API key and token in Authorization: OAuth oauth_consumer_key="KEY",
//     oauth_token="TOKEN", never in the URL, so neither appears in logs.
//   - Requests are sequential per import and spaced by a rate limiter (default 8 per second, under the 100 requests
//     per 10 seconds a token may make and the 300 of a key). After each response the
//     x-rate-limit-api-{token,key}-remaining headers are read: when a window is nearly spent, the client waits for
//     the window.
//   - A 429 waits for Retry-After (or one window) and retries; network errors and 5xx retry with bounded exponential
//     backoff. Every call is a read, so retrying is safe.
//   - Uploaded attachments are downloaded from their …/download/… URL with the same header. The credentials go only
//     to HTTPS trello.com and api.trello.com; the redirect to the file store is followed without them.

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
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/notion"
	"github.com/coollabsio/orbit/server/internal/taskimport"
)

// DefaultBaseURL is the production REST API.
const DefaultBaseURL = "https://api.trello.com/1"

// CommentPage is the page size of the comment list (the most Trello returns per page).
const CommentPage = 1_000

// lowRemaining: below this many requests left in a rate-limit window, wait for the window.
const lowRemaining = 3

// window is a rate-limit window, when the headers do not say.
const window = 10 * time.Second

// ClientConfig is TrelloClientConfig. DefaultClientConfig is right for production; tests and the development mock
// change the base URL and speed.
type ClientConfig struct {
	// BaseURL is the REST base URL, e.g. https://api.trello.com/1.
	BaseURL string
	// RequestsPerSecond is the average request rate (0: no spacing).
	RequestsPerSecond float64
	// MaxAttempts per request, including the first (minimum 1).
	MaxAttempts uint32
	// InitialBackoff is the first backoff for network/5xx errors; it doubles per attempt up to MaxBackoff.
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	// MaxRetryAfter: a rate-limit wait longer than this fails with KindRateLimited instead of sleeping, so the job
	// can reschedule itself.
	MaxRetryAfter   time.Duration
	RequestTimeout  time.Duration
	DownloadTimeout time.Duration
	// LoopbackFilePort treats http://127.0.0.1:<port> as the Trello file host (it gets the credentials) and follows
	// redirects to other loopback ports (without them). For tests and the development mock only (0: off).
	LoopbackFilePort uint16
}

func DefaultClientConfig() ClientConfig {
	return ClientConfig{
		BaseURL:           DefaultBaseURL,
		RequestsPerSecond: 8,
		MaxAttempts:       5,
		InitialBackoff:    500 * time.Millisecond,
		MaxBackoff:        30 * time.Second,
		MaxRetryAfter:     5 * time.Minute,
		RequestTimeout:    60 * time.Second,
		DownloadTimeout:   120 * time.Second,
	}
}

// ErrorKind is the variant of TrelloError.
type ErrorKind int

const (
	// KindUnauthorized is a 401: Message is Trello's plain-text reason (invalid key, invalid token, …).
	KindUnauthorized ErrorKind = iota
	KindForbidden
	KindNotFound
	// KindRateLimited: still rate limited after the allowed attempts, or the wait exceeded MaxRetryAfter.
	KindRateLimited
	// KindAPI is any other error (after retries for 5xx).
	KindAPI
	KindHTTP
	KindDecode
	// KindFileNotAllowed: the file URL is not a Trello download, or a redirect left HTTPS.
	KindFileNotAllowed
	// KindFileRefused: Trello refused the download (401/403); some Enterprise workspaces block it.
	KindFileRefused
	KindFileTooLarge
	KindConfig
)

// Error is TrelloError. Messages never contain the key or token.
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
		return "Trello rejected the credentials: " + e.Message
	case KindForbidden:
		return "the Trello token has no access to this resource: " + e.Message
	case KindNotFound:
		return "the Trello object was not found: " + e.Message
	case KindRateLimited:
		return "Trello kept rate limiting the requests"
	case KindAPI:
		return fmt.Sprintf("Trello API error %d: %s", e.Status, e.Message)
	case KindHTTP:
		return "the request to Trello failed: " + e.Message
	case KindDecode:
		return "could not decode the Trello response: " + e.Message
	case KindFileNotAllowed:
		return "the file URL is not a Trello download"
	case KindFileRefused:
		return fmt.Sprintf("Trello refused the file download (%d)", e.Status)
	case KindFileTooLarge:
		return fmt.Sprintf("the file is larger than %d bytes", e.Limit)
	}
	return "invalid Trello client configuration: " + e.Message
}

func kindOf(err error) (ErrorKind, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind, true
	}
	return 0, false
}

// DownloadedFile is a downloaded Trello attachment.
type DownloadedFile struct {
	Bytes []byte
	// FileName is a sanitized file name from Content-Disposition, else the URL's last path segment.
	FileName string
}

// Client is TrelloClient.
type Client struct {
	api, files    *http.Client
	authorization string
	baseURL       *url.URL
	config        ClientConfig
	limiter       *taskimport.RateLimiter
	filePolicy    filePolicy
}

// filePolicy: loopback 0 is FilePolicy::Trello, else FilePolicy::Loopback(port).
type filePolicy struct{ loopback uint16 }

// sendsCredentials: whether a request to u may carry the credentials.
func (p filePolicy) sendsCredentials(u *url.URL) bool {
	if p.loopback == 0 {
		return IsTrelloHost(u)
	}
	return isLoopback(u) && u.Port() == strconv.Itoa(int(p.loopback))
}

// isDownload: whether u is an uploaded attachment the import downloads.
func (p filePolicy) isDownload(u *url.URL) bool {
	if !p.sendsCredentials(u) {
		return false
	}
	for _, segment := range strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/") {
		if segment == "download" {
			return true
		}
	}
	return false
}

// mayFollow: whether a redirect may lead to u (the credentials go along only if sendsCredentials).
func (p filePolicy) mayFollow(u *url.URL) bool {
	if p.loopback == 0 {
		return u.Scheme == "https" && u.User == nil
	}
	return isLoopback(u)
}

func isLoopback(u *url.URL) bool { return u.Scheme == "http" && u.Hostname() == "127.0.0.1" }

// IsTrelloHost: true for HTTPS URLs on the default port, without credentials, on trello.com or api.trello.com: the
// only hosts that receive the key and token.
func IsTrelloHost(u *url.URL) bool {
	if u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "trello.com" || host == "api.trello.com"
}

// NewClient builds a client for an API key and a user token.
func NewClient(key, token string, config ClientConfig) (*Client, error) {
	key, token = taskimport.TrimSpace(key), taskimport.TrimSpace(token)
	if key == "" || token == "" {
		return nil, &Error{Kind: KindConfig, Message: "the key or token is empty"}
	}
	// Both are alphanumeric; anything else could break out of the quoted header value.
	if !asciiAlphanumeric(key) || !asciiAlphanumeric(token) {
		return nil, &Error{Kind: KindConfig, Message: "the key or token contains invalid characters"}
	}
	baseURL, err := url.Parse(taskimport.TrimSpace(config.BaseURL))
	if err != nil || !baseURL.IsAbs() {
		message := "relative URL without a base"
		if err != nil {
			message = err.Error()
		}
		return nil, &Error{Kind: KindConfig, Message: "base URL: " + message}
	}
	if baseURL.Scheme != "https" && baseURL.Scheme != "http" {
		return nil, &Error{Kind: KindConfig, Message: "base URL must be http(s)"}
	}
	if !strings.HasSuffix(baseURL.Path, "/") {
		baseURL.Path += "/"
		baseURL.RawPath = ""
	}
	return &Client{
		api:           taskimport.HTTPClient(config.RequestTimeout),
		files:         taskimport.HTTPClient(config.DownloadTimeout),
		authorization: `OAuth oauth_consumer_key="` + key + `", oauth_token="` + token + `"`,
		baseURL:       baseURL,
		config:        config,
		limiter:       taskimport.PerSecond(config.RequestsPerSecond),
		filePolicy:    filePolicy{loopback: config.LoopbackFilePort},
	}, nil
}

func asciiAlphanumeric(value string) bool {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}

// String hides the credentials.
func (c *Client) String() string { return "TrelloClient { base_url: " + c.baseURL.String() + ", .. }" }

// IsDownloadURL: whether raw is an uploaded Trello attachment (a file the import downloads).
func (c *Client) IsDownloadURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.IsAbs() && c.filePolicy.isDownload(u)
}

// Me is the token's member: it validates the key and token.
func (c *Client) Me(ctx context.Context) (Member, error) {
	var member Member
	err := c.get(ctx, "members/me", [][2]string{{"fields", memberFields}}, &member)
	return member, err
}

// Organizations is the Trello Workspaces the member belongs to.
func (c *Client) Organizations(ctx context.Context) ([]Organization, error) {
	var organizations []Organization
	err := c.get(ctx, "members/me/organizations", [][2]string{{"fields", organizationFields}}, &organizations)
	return organizations, err
}

// Boards is every board the member can see, closed ones included.
func (c *Client) Boards(ctx context.Context) ([]Board, error) {
	var boards []Board
	err := c.get(ctx, "members/me/boards", [][2]string{{"filter", "all"}, {"fields", boardFields}}, &boards)
	return boards, err
}

// OpenListsWithCards is the board's open lists, each with the ids of its open cards (for the scan's counts).
func (c *Client) OpenListsWithCards(ctx context.Context, boardID string) ([]List, error) {
	var lists []List
	err := c.boardGet(ctx, boardID, "lists", [][2]string{{"filter", "open"}, {"fields", "id"}, {"cards", "open"},
		{"card_fields", "id"}}, &lists)
	return lists, err
}

// Lists is every list of the board, archived ones included.
func (c *Client) Lists(ctx context.Context, boardID string) ([]List, error) {
	var lists []List
	err := c.boardGet(ctx, boardID, "lists", [][2]string{{"filter", "all"}, {"fields", listFields}}, &lists)
	return lists, err
}

func (c *Client) Labels(ctx context.Context, boardID string) ([]Label, error) {
	var labels []Label
	err := c.boardGet(ctx, boardID, "labels", [][2]string{{"fields", labelFields}, {"limit", "1000"}}, &labels)
	return labels, err
}

func (c *Client) Members(ctx context.Context, boardID string) ([]Member, error) {
	var members []Member
	err := c.boardGet(ctx, boardID, "members", [][2]string{{"fields", memberFields}}, &members)
	return members, err
}

// CustomFields is the board's custom field definitions (the Custom Fields Power-Up).
func (c *Client) CustomFields(ctx context.Context, boardID string) ([]CustomField, error) {
	var fields []CustomField
	err := c.boardGet(ctx, boardID, "customFields", nil, &fields)
	return fields, err
}

// OpenCards is the board's open cards with their attachments and custom field values.
func (c *Client) OpenCards(ctx context.Context, boardID string) ([]Card, error) {
	var cards []Card
	err := c.boardGet(ctx, boardID, "cards/open", [][2]string{{"fields", cardFields}, {"attachments", "true"},
		{"attachment_fields", attachmentFields}, {"customFieldItems", "true"}}, &cards)
	return cards, err
}

// ArchivedCardCount is how many archived cards the board has.
func (c *Client) ArchivedCardCount(ctx context.Context, boardID string) (int, error) {
	var cards []IDRef
	err := c.boardGet(ctx, boardID, "cards/closed", [][2]string{{"fields", "id"}}, &cards)
	return len(cards), err
}

// Checklists is every checklist on the board's cards, with its items.
func (c *Client) Checklists(ctx context.Context, boardID string) ([]Checklist, error) {
	var checklists []Checklist
	err := c.boardGet(ctx, boardID, "checklists", [][2]string{{"fields", checklistFields}, {"checkItems", "all"},
		{"checkItem_fields", checkItemFields}}, &checklists)
	return checklists, err
}

// Comments is every comment on the board's cards, newest first: commentCard actions in pages of CommentPage,
// each page before the oldest one so far.
func (c *Client) Comments(ctx context.Context, boardID string) ([]CommentAction, error) {
	if err := checkedID(boardID); err != nil {
		return nil, err
	}
	path := "boards/" + boardID + "/actions"
	actions := []CommentAction{}
	for {
		var before *string
		if len(actions) > 0 {
			before = &actions[len(actions)-1].ID
		}
		query := [][2]string{{"filter", "commentCard"}, {"fields", actionFields}, {"limit", strconv.Itoa(CommentPage)},
			{"memberCreator", "true"}, {"memberCreator_fields", memberFields}}
		if before != nil {
			query = append(query, [2]string{"before", *before})
		}
		var page []CommentAction
		if err := c.get(ctx, path, query, &page); err != nil {
			return nil, err
		}
		full := len(page) >= CommentPage
		progressed := true
		if len(page) == 0 {
			progressed = before != nil
		} else if before != nil {
			progressed = page[len(page)-1].ID != *before
		}
		actions = append(actions, page...)
		if !full || !progressed {
			return actions, nil
		}
	}
}

func (c *Client) boardGet(ctx context.Context, boardID, resource string, query [][2]string, out any) error {
	if err := checkedID(boardID); err != nil {
		return err
	}
	return c.get(ctx, "boards/"+boardID+"/"+resource, query, out)
}

// DownloadFile downloads an uploaded attachment with the credentials. It fails with KindFileTooLarge once more
// than maxBytes arrive, and with KindFileRefused when Trello answers 401 or 403.
func (c *Client) DownloadFile(ctx context.Context, raw string, maxBytes uint64) (DownloadedFile, error) {
	original, err := url.Parse(raw)
	if err != nil || !original.IsAbs() {
		return DownloadedFile{}, &Error{Kind: KindFileNotAllowed}
	}
	policy := c.filePolicy
	if !policy.isDownload(original) {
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
		if policy.sendsCredentials(target) {
			if err := c.limiter.Acquire(ctx); err != nil {
				return DownloadedFile{}, httpError(err)
			}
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
		if resp.StatusCode == http.StatusTooManyRequests && attempt < maxAttempts {
			wait := window
			if limits := rateLimitsFrom(resp.Header); limits.retryAfter != nil {
				wait = *limits.retryAfter
			}
			resp.Body.Close()
			c.limiter.Pause(wait)
			continue
		}
		if resp.StatusCode >= 500 && attempt < maxAttempts {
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
	status := response.StatusCode
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return DownloadedFile{}, &Error{Kind: KindFileRefused, Status: uint16(status)}
	case status == http.StatusTooManyRequests:
		return DownloadedFile{}, &Error{Kind: KindRateLimited}
	case status < 200 || status > 299:
		return DownloadedFile{}, &Error{Kind: KindAPI, Status: uint16(status),
			Message: "the file host answered " + statusText(status)}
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

// formEncode is url::form_urlencoded in the given order (Go's url.Values sorts the keys).
func formEncode(query [][2]string) string {
	parts := make([]string, len(query))
	for i, pair := range query {
		parts[i] = url.QueryEscape(pair[0]) + "=" + url.QueryEscape(pair[1])
	}
	return strings.Join(parts, "&")
}

func (c *Client) get(ctx context.Context, path string, query [][2]string, out any) error {
	target, err := c.baseURL.Parse(path)
	if err != nil {
		return &Error{Kind: KindConfig, Message: "path: " + err.Error()}
	}
	if len(query) > 0 {
		target.RawQuery = formEncode(query)
	}
	maxAttempts := max(c.config.MaxAttempts, 1)
	attempt := uint32(0)
	for {
		attempt++
		if err := c.limiter.Acquire(ctx); err != nil {
			return httpError(err)
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
		if err != nil {
			return &Error{Kind: KindConfig, Message: err.Error()}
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
		limits := rateLimitsFrom(response.Header)
		raw, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			return httpError(err)
		}
		if status == http.StatusTooManyRequests {
			var wait time.Duration
			if limits.retryAfter != nil {
				wait = *limits.retryAfter
			} else if longest, ok := limits.window(); ok {
				wait = longest
			} else {
				wait = window
			}
			wait = max(wait, min(c.backoff(attempt), window))
			if attempt >= maxAttempts || wait > c.config.MaxRetryAfter {
				return &Error{Kind: KindRateLimited, RetryAfter: &wait}
			}
			slog.Debug("Trello rate limited", "wait_ms", wait.Milliseconds())
			c.limiter.Pause(wait)
			continue
		}
		message := errorMessage(raw)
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
		switch {
		case status == http.StatusUnauthorized:
			return &Error{Kind: KindUnauthorized, Message: message}
		case status == http.StatusForbidden:
			return &Error{Kind: KindForbidden, Message: message}
		case status == http.StatusNotFound:
			return &Error{Kind: KindNotFound, Message: message}
		case status < 200 || status > 299:
			return &Error{Kind: KindAPI, Status: uint16(status), Message: message}
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return &Error{Kind: KindDecode, Message: err.Error()}
		}
		return nil
	}
}

func (c *Client) backoff(attempt uint32) time.Duration {
	return taskimport.Backoff(c.config.InitialBackoff, c.config.MaxBackoff, attempt)
}

// errorMessage: Trello answers errors in plain text (invalid key) or as JSON with message; at most 300 characters
// of it.
func errorMessage(raw []byte) string {
	text := strings.ToValidUTF8(string(raw), "�")
	message := taskimport.TrimSpace(text)
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &object) == nil {
		var field string
		if raw, ok := object["message"]; ok && json.Unmarshal(raw, &field) == nil && string(raw) != "null" {
			message = field
		}
	}
	if utf8.RuneCountInString(message) > 300 {
		message = string([]rune(message)[:300])
	}
	return message
}

// checkedID: a Trello object id is 24 hex digits. Anything else could change the request path.
func checkedID(raw string) error {
	if len(raw) == 24 {
		hex := true
		for i := 0; i < len(raw); i++ {
			c := raw[i]
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				hex = false
			}
		}
		if hex {
			return nil
		}
	}
	return &Error{Kind: KindNotFound, Message: "invalid Trello id"}
}

// rateLimits is what the rate-limit headers of one response say.
type rateLimits struct {
	retryAfter     *time.Duration
	tokenRemaining *int64
	tokenInterval  *time.Duration
	keyRemaining   *int64
	keyInterval    *time.Duration
}

func rateLimitsFrom(headers http.Header) rateLimits {
	number := func(name string) *int64 {
		values := headers.Values(name)
		if len(values) == 0 {
			return nil
		}
		n, err := strconv.ParseInt(taskimport.TrimSpace(values[0]), 10, 64)
		if err != nil {
			return nil
		}
		return &n
	}
	millis := func(name string) *time.Duration {
		n := number(name)
		if n == nil || *n < 0 {
			return nil
		}
		d := time.Duration(min(*n, math.MaxInt64/int64(time.Millisecond))) * time.Millisecond
		return &d
	}
	var limits rateLimits
	if values := headers.Values("Retry-After"); len(values) > 0 {
		if wait, ok := taskimport.ParseRetryAfter(values[0]); ok {
			limits.retryAfter = &wait
		}
	}
	limits.tokenRemaining = number("X-Rate-Limit-Api-Token-Remaining")
	limits.tokenInterval = millis("X-Rate-Limit-Api-Token-Interval-Ms")
	limits.keyRemaining = number("X-Rate-Limit-Api-Key-Remaining")
	limits.keyInterval = millis("X-Rate-Limit-Api-Key-Interval-Ms")
	return limits
}

// maxDuration is Option::max: None is less than any Some.
func maxDuration(a, b *time.Duration) *time.Duration {
	if a == nil {
		return b
	}
	if b == nil || *a >= *b {
		return a
	}
	return b
}

// window is the longer of the two windows.
func (l rateLimits) window() (time.Duration, bool) {
	if longest := maxDuration(l.tokenInterval, l.keyInterval); longest != nil {
		return *longest, true
	}
	return 0, false
}

// nearlySpent is the wait before the next request when a window is (nearly) spent.
func (l rateLimits) nearlySpent() (time.Duration, bool) {
	low := func(remaining *int64, interval *time.Duration) *time.Duration {
		if remaining == nil || *remaining >= lowRemaining {
			return nil
		}
		if interval != nil {
			return interval
		}
		wait := window
		return &wait
	}
	if wait := maxDuration(low(l.tokenRemaining, l.tokenInterval), low(l.keyRemaining, l.keyInterval)); wait != nil {
		return *wait, true
	}
	return 0, false
}

// httpError is TrelloError::Http without the URL (reqwest's without_url).
func httpError(err error) *Error {
	var urlError *url.Error
	if errors.As(err, &urlError) {
		err = urlError.Err
	}
	return &Error{Kind: KindHTTP, Message: err.Error()}
}
