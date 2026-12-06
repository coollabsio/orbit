package notion

// A small typed Notion API client for the import.
//
//   - Every request carries `Authorization: Bearer <token>` and `Notion-Version: 2026-03-11`.
//   - A rate limiter spaces requests (default 3 per second, Notion's average for non-Business plans); it is
//     shared by every caller of one *NotionClient.
//   - 429/529 wait for Retry-After (header, else additional_data.retry_after), and then pause every request of
//     this client; network errors and 500/502/503/504 retry with bounded exponential backoff. Every call here is
//     a read, so retrying is safe.
//   - File downloads use a separate HTTP client without the token and with a redirect policy that only follows
//     allowlisted Notion file hosts (see files.go).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
)

// NotionVersion is the Notion API version this client speaks.
const NotionVersion = "2026-03-11"

// DefaultBaseURL is the production API origin.
const DefaultBaseURL = "https://api.notion.com"

// NotionClientConfig holds the client settings. DefaultNotionClientConfig is right for production; tests change
// BaseURL and speed.
type NotionClientConfig struct {
	// BaseURL is the API origin without a trailing path, e.g. https://api.notion.com.
	BaseURL string
	// RequestsPerSecond is the average request rate; requests are spaced 1/RequestsPerSecond apart.
	RequestsPerSecond float64
	// MaxAttempts is the number of attempts per request, including the first (minimum 1).
	MaxAttempts uint32
	// InitialBackoff is the first backoff for network/5xx errors; it doubles per attempt.
	InitialBackoff time.Duration
	// MaxBackoff is the upper bound for one backoff sleep.
	MaxBackoff time.Duration
	// MaxRetryAfter: a Retry-After longer than this fails with KindRateLimited instead of sleeping, so a job can
	// reschedule itself.
	MaxRetryAfter time.Duration
	// RequestTimeout is the timeout of one API request.
	RequestTimeout time.Duration
	// DownloadTimeout is the timeout of one file download.
	DownloadTimeout time.Duration
	// PageSize is page_size for paginated endpoints (Notion's maximum is 100).
	PageSize uint32
	// MaxTreeDepth: FetchBlockTree stops descending below this depth.
	MaxTreeDepth int
	// MaxTreeBlocks: FetchBlockTree stops after this many blocks.
	MaxTreeBlocks int
	// LoopbackFilePort, when not 0, makes DownloadFile accept only http://127.0.0.1:<port> (a local fake Notion
	// server) instead of the Notion file hosts. For tests only: never set it from user configuration.
	LoopbackFilePort uint16
}

// DefaultNotionClientConfig is NotionClientConfig::default().
func DefaultNotionClientConfig() NotionClientConfig {
	return NotionClientConfig{
		BaseURL: DefaultBaseURL,
		// Notion allows 180 requests per minute per connection on Free/Plus plans (600 on Business/Enterprise),
		// so 3/s fits every plan; 429s still wait for Retry-After.
		RequestsPerSecond: 3.0,
		MaxAttempts:       5,
		InitialBackoff:    500 * time.Millisecond,
		MaxBackoff:        30 * time.Second,
		MaxRetryAfter:     120 * time.Second,
		RequestTimeout:    60 * time.Second,
		DownloadTimeout:   120 * time.Second,
		PageSize:          100,
		MaxTreeDepth:      24,
		MaxTreeBlocks:     20_000,
	}
}

// ErrorKind is the variant of a NotionError.
type ErrorKind int

const (
	// KindUnauthorized: 401, the token is invalid, expired or revoked.
	KindUnauthorized ErrorKind = iota + 1
	// KindRestrictedResource: 403, the token cannot read this object.
	KindRestrictedResource
	// KindObjectNotFound: 404, missing, or not shared with the token.
	KindObjectNotFound
	// KindRateLimited: still rate limited after the allowed attempts, or Retry-After exceeded MaxRetryAfter.
	KindRateLimited
	// KindBlocked: 429 with public_api_request_blocked; retrying does not help.
	KindBlocked
	// KindAPI: any other error status (after retries for 5xx).
	KindAPI
	// KindHTTP: network or protocol failure after retries.
	KindHTTP
	// KindDecode: a successful response did not match the expected shape.
	KindDecode
	// KindInvalidID: an id that is not a Notion UUID (never sent, to keep paths intact).
	KindInvalidID
	// KindFileNotAllowed: the file URL (or a redirect) is not an allowlisted Notion file host.
	KindFileNotAllowed
	// KindFileTooLarge: the file is larger than the caller's limit.
	KindFileTooLarge
	// KindConfig: the client could not be built (bad token characters or base URL).
	KindConfig
)

// NotionError is an error of the Notion client. Messages never contain the token or signed file URLs.
type NotionError struct {
	Kind ErrorKind
	// Message is Notion's message (Unauthorized, RestrictedResource, ObjectNotFound, Blocked, API) or the error
	// text (HTTP, Decode, Config).
	Message string
	// Status and Code are set for KindAPI.
	Status uint16
	Code   string
	// RetryAfter is Notion's last requested wait (KindRateLimited), nil when it named none.
	RetryAfter *time.Duration
	// Limit is the caller's byte limit (KindFileTooLarge).
	Limit uint64
	// Err is the cause of a KindHTTP error (for example context.Canceled), for errors.Is.
	Err error
}

func (e *NotionError) Error() string {
	switch e.Kind {
	case KindUnauthorized:
		return "the Notion token is invalid or was revoked: " + e.Message
	case KindRestrictedResource:
		return "the Notion token has no access to this resource: " + e.Message
	case KindObjectNotFound:
		return "the Notion object was not found or is not shared: " + e.Message
	case KindRateLimited:
		return "Notion kept rate limiting the requests"
	case KindBlocked:
		return "Notion blocked API access for this connection: " + e.Message
	case KindAPI:
		return fmt.Sprintf("Notion API error %d (%s): %s", e.Status, e.Code, e.Message)
	case KindHTTP:
		return "the request to Notion failed: " + e.Message
	case KindDecode:
		return "could not decode the Notion response: " + e.Message
	case KindInvalidID:
		return "invalid Notion id"
	case KindFileNotAllowed:
		return "the file URL is not an allowed Notion file host"
	case KindFileTooLarge:
		return fmt.Sprintf("the file is larger than %d bytes", e.Limit)
	case KindConfig:
		return "invalid Notion client configuration: " + e.Message
	}
	return "unknown Notion error"
}

func (e *NotionError) Unwrap() error { return e.Err }

// IsKind reports whether err is a *NotionError of one of kinds.
func IsKind(err error, kinds ...ErrorKind) bool {
	var notionErr *NotionError
	if !errors.As(err, &notionErr) {
		return false
	}
	for _, kind := range kinds {
		if notionErr.Kind == kind {
			return true
		}
	}
	return false
}

// DownloadedFile is a downloaded Notion-hosted file.
type DownloadedFile struct {
	Bytes []byte
	// ContentType is Content-Type without parameters, when the host sent one.
	ContentType *string
	// FileName is a sanitized file name derived from the URL (downloadName or last path segment).
	FileName string
}

// NotionClient is a Notion API client. Share one pointer: every caller then shares the rate limiter.
type NotionClient struct {
	api           *http.Client
	files         *http.Client
	authorization string
	baseURL       string
	config        NotionClientConfig
	limiter       *rateLimiter
	loopbackPort  uint16
}

// String hides the token,.
func (c *NotionClient) String() string {
	return fmt.Sprintf("NotionClient{base_url: %q, ..}", c.baseURL)
}

// GoString hides the token for %#v.
func (c *NotionClient) GoString() string { return c.String() }

// Format hides the token for every verb (%v, %+v, %s, …).
func (c *NotionClient) Format(state fmt.State, verb rune) { _, _ = io.WriteString(state, c.String()) }

// allowsFile is FilePolicy::allows.
func (c *NotionClient) allowsFile(u *url.URL) bool {
	if c.loopbackPort == 0 {
		return isAllowedNotionFile(u)
	}
	port, ok := explicitPort(u)
	return u.Scheme == "http" && u.Hostname() == "127.0.0.1" && ok && port == c.loopbackPort
}

// explicitPort is Url::port: the port, unless it is missing or the scheme's default.
func explicitPort(u *url.URL) (uint16, bool) {
	raw := u.Port()
	if raw == "" {
		return 0, false
	}
	port, err := strconv.ParseUint(raw, 10, 16)
	if err != nil {
		return 0, false
	}
	if (u.Scheme == "http" || u.Scheme == "ws") && port == 80 || (u.Scheme == "https" || u.Scheme == "wss") && port == 443 {
		return 0, false
	}
	return uint16(port), true
}

func configError(message string) error { return &NotionError{Kind: KindConfig, Message: message} }

var errRedirectNotAllowed = errors.New("redirect outside the Notion file host allowlist")

// NewNotionClient builds a client for token (a personal access token or connection token).
func NewNotionClient(token string, config NotionClientConfig) (*NotionClient, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, configError("the token is empty")
	}
	authorization := "Bearer " + token
	for i := 0; i < len(authorization); i++ {
		if b := authorization[i]; b < 32 && b != '\t' || b == 127 {
			return nil, configError("the token contains invalid characters")
		}
	}
	baseURL := strings.TrimRight(config.BaseURL, "/")
	parsed, err := url.Parse(baseURL)
	switch {
	case err != nil:
		return nil, configError("base URL: " + err.Error())
	case parsed.Scheme == "":
		return nil, configError("base URL: relative URL without a base")
	case parsed.Scheme != "https" && parsed.Scheme != "http":
		return nil, configError("base URL must be http(s)")
	case parsed.Host == "":
		return nil, configError("base URL: empty host")
	}

	client := &NotionClient{
		authorization: authorization,
		baseURL:       baseURL,
		config:        config,
		loopbackPort:  config.LoopbackFilePort,
	}
	client.api = &http.Client{
		Transport: newTransport(),
		Timeout:   config.RequestTimeout,
		// reqwest's Policy::none: a 3xx is the response.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	client.files = &http.Client{
		Transport: newTransport(),
		Timeout:   config.DownloadTimeout,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errRedirectNotAllowed // too many redirects; both are FileNotAllowed
			}
			if !client.allowsFile(request.URL) {
				return errRedirectNotAllowed
			}
			// Never forward headers to the next host (the file client sends no token anyway).
			return nil
		},
	}
	interval := time.Duration(0)
	if rps := config.RequestsPerSecond; !math.IsInf(rps, 0) && !math.IsNaN(rps) && rps > 0 {
		interval = time.Duration(math.Round(float64(time.Second) / rps))
	}
	client.limiter = &rateLimiter{interval: interval, next: time.Now()}
	return client, nil
}

// newTransport is reqwest's client without gzip (Orbit builds it without the feature): a 10 s connect timeout.
func newTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	transport.DisableCompression = true
	return transport
}

// Me is GET /v1/users/me: validates the token and returns its user (bot for connection tokens, with
// workspace_name; the creating person for personal access tokens).
func (c *NotionClient) Me(ctx context.Context) (NotionUser, error) {
	var user NotionUser
	return user, c.request(ctx, http.MethodGet, "/v1/users/me", nil, nil, &user)
}

// SearchAll is POST /v1/search over all pages: every page and/or data source the token can see.
func (c *NotionClient) SearchAll(ctx context.Context, kind SearchKind) (SearchResults, error) {
	results, incomplete, err := collectList(ctx, c, http.MethodPost, "/v1/search", searchBody(kind), decodeJSON[SearchResult])
	if err != nil {
		return SearchResults{}, err
	}
	return SearchResults{Results: knownResults(results), Incomplete: incomplete}, nil
}

// SearchPage is one page of POST /v1/search after startCursor (nil: the first page), for callers that stream a
// large workspace (and can stop early) instead of collecting every result.
func (c *NotionClient) SearchPage(ctx context.Context, kind SearchKind, startCursor *string) (SearchPage, error) {
	body := searchBody(kind)
	body["page_size"] = c.pageSize()
	if startCursor != nil {
		body["start_cursor"] = *startCursor
	}
	var raw []byte
	if err := c.request(ctx, http.MethodPost, "/v1/search", nil, body, &raw); err != nil {
		return SearchPage{}, err
	}
	page, err := decodeList(raw, decodeJSON[SearchResult])
	if err != nil {
		return SearchPage{}, decodeError(err)
	}
	out := SearchPage{Results: knownResults(page.results), Incomplete: page.incomplete}
	if page.nextCursor != nil && page.hasMore && (startCursor == nil || *page.nextCursor != *startCursor) {
		out.NextCursor = page.nextCursor
	}
	return out, nil
}

// knownResults drops SearchResult::Other.
func knownResults(results []SearchResult) []SearchResult {
	out := make([]SearchResult, 0, len(results))
	for _, result := range results {
		if result.Object != "" {
			out = append(out, result)
		}
	}
	return out
}

// RetrievePage is GET /v1/pages/{id}.
func (c *NotionClient) RetrievePage(ctx context.Context, pageID string) (NotionPage, error) {
	var page NotionPage
	id, err := checkedID(pageID)
	if err != nil {
		return page, err
	}
	return page, c.request(ctx, http.MethodGet, "/v1/pages/"+id, nil, nil, &page)
}

// BlockChildrenAll is GET /v1/blocks/{id}/children, all pages of results (one level).
func (c *NotionClient) BlockChildrenAll(ctx context.Context, blockID string) ([]Block, error) {
	id, err := checkedID(blockID)
	if err != nil {
		return nil, err
	}
	blocks, _, err := collectList(ctx, c, http.MethodGet, "/v1/blocks/"+id+"/children", nil, decodeJSON[Block])
	return blocks, err
}

// FetchBlockTree fetches a page's (or block's) content recursively. Children of child_page and child_database
// are not fetched (they are separate pages). A child list the token cannot read (404/403, e.g. a synced block
// whose original is not shared) is left empty. It stops at MaxTreeDepth / MaxTreeBlocks and sets Truncated.
func (c *NotionClient) FetchBlockTree(ctx context.Context, blockID string) (BlockTree, error) {
	var state treeState
	blocks, err := c.fetchSubtree(ctx, blockID, 0, &state)
	if err != nil {
		return BlockTree{}, err
	}
	return BlockTree{Blocks: blocks, BlockCount: state.count, Truncated: state.truncated}, nil
}

type treeState struct {
	count     int
	truncated bool
}

func (c *NotionClient) fetchSubtree(ctx context.Context, blockID string, depth int, state *treeState) ([]BlockNode, error) {
	blocks, err := c.BlockChildrenAll(ctx, blockID)
	if err != nil {
		if depth > 0 && IsKind(err, KindObjectNotFound, KindRestrictedResource) {
			return []BlockNode{}, nil
		}
		return nil, err
	}
	nodes := make([]BlockNode, 0, len(blocks))
	for _, block := range blocks {
		if state.count >= c.config.MaxTreeBlocks {
			state.truncated = true
			break
		}
		state.count++
		var children []BlockNode
		if block.HasChildren && !block.IsPageBoundary() {
			if depth+1 >= c.config.MaxTreeDepth {
				state.truncated = true
			} else if children, err = c.fetchSubtree(ctx, block.ID, depth+1, state); err != nil {
				return nil, err
			}
		}
		nodes = append(nodes, BlockNode{Block: block, Children: children})
	}
	return nodes, nil
}

// RetrieveBlock is GET /v1/blocks/{id}: one block; its parent is Block.Parent().
func (c *NotionClient) RetrieveBlock(ctx context.Context, blockID string) (Block, error) {
	var block Block
	id, err := checkedID(blockID)
	if err != nil {
		return block, err
	}
	return block, c.request(ctx, http.MethodGet, "/v1/blocks/"+id, nil, nil, &block)
}

// RetrieveDatabase is GET /v1/databases/{id}: the database with its data source ids.
func (c *NotionClient) RetrieveDatabase(ctx context.Context, databaseID string) (NotionDatabase, error) {
	var database NotionDatabase
	id, err := checkedID(databaseID)
	if err != nil {
		return database, err
	}
	return database, c.request(ctx, http.MethodGet, "/v1/databases/"+id, nil, nil, &database)
}

// RetrieveDataSource is GET /v1/data_sources/{id}: title and property schema.
func (c *NotionClient) RetrieveDataSource(ctx context.Context, dataSourceID string) (NotionDataSource, error) {
	var dataSource NotionDataSource
	id, err := checkedID(dataSourceID)
	if err != nil {
		return dataSource, err
	}
	return dataSource, c.request(ctx, http.MethodGet, "/v1/data_sources/"+id, nil, nil, &dataSource)
}

// QueryDataSourceAll is POST /v1/data_sources/{id}/query, all rows (oldest first). Non-page results (wiki data
// sources can list data sources) are dropped.
func (c *NotionClient) QueryDataSourceAll(ctx context.Context, dataSourceID string) (QueryResults, error) {
	id, err := checkedID(dataSourceID)
	if err != nil {
		return QueryResults{}, err
	}
	body := map[string]any{
		"sorts": []any{map[string]any{"timestamp": "created_time", "direction": "ascending"}},
	}
	results, incomplete, err := collectList(ctx, c, http.MethodPost, "/v1/data_sources/"+id+"/query", body,
		decodeJSON[SearchResult])
	if err != nil {
		return QueryResults{}, err
	}
	pages := make([]NotionPage, 0, len(results))
	for _, result := range results {
		if result.Page != nil {
			pages = append(pages, *result.Page)
		}
	}
	return QueryResults{Pages: pages, Incomplete: incomplete}, nil
}

// ListViewIDs is GET /v1/views?database_id=…: the ids of the database's own views (not linked views
// elsewhere), in Notion's order.
func (c *NotionClient) ListViewIDs(ctx context.Context, databaseID string) ([]string, error) {
	id, err := checkedID(databaseID)
	if err != nil {
		return nil, err
	}
	views, _, err := collectList(ctx, c, http.MethodGet, "/v1/views?database_id="+id, nil, decodeIDOnly)
	return views, err
}

// RetrieveView is GET /v1/views/{id}: name, type, filter, sorts and layout of one view.
func (c *NotionClient) RetrieveView(ctx context.Context, viewID string) (NotionView, error) {
	var view NotionView
	id, err := checkedID(viewID)
	if err != nil {
		return view, err
	}
	return view, c.request(ctx, http.MethodGet, "/v1/views/"+id, nil, nil, &view)
}

// PropertyItemsAll is GET /v1/pages/{id}/properties/{property_id}, every item of a paginated value (people,
// relation, title, rich_text): one value object per item, in the doc.Parse shape.
func (c *NotionClient) PropertyItemsAll(ctx context.Context, pageID, propertyID string) ([]any, error) {
	id, err := checkedID(pageID)
	if err != nil {
		return nil, err
	}
	// Property ids come URL-encoded from Notion; encode what is left so the path stays one segment.
	var property strings.Builder
	for i := 0; i < len(propertyID); i++ {
		b := propertyID[i]
		if isASCIIAlphanumeric(b) || strings.IndexByte("%-._~", b) >= 0 {
			property.WriteByte(b)
		} else {
			fmt.Fprintf(&property, "%%%02X", b)
		}
	}
	items, _, err := collectList(ctx, c, http.MethodGet, "/v1/pages/"+id+"/properties/"+property.String(), nil,
		doc.Parse)
	return items, err
}

// DownloadFile downloads a Notion-hosted file. Only HTTPS URLs on the Notion file host allowlist are fetched
// (redirects included); the token is never sent. It fails with KindFileTooLarge once more than maxBytes arrive.
func (c *NotionClient) DownloadFile(ctx context.Context, rawURL string, maxBytes uint64) (DownloadedFile, error) {
	notAllowed := &NotionError{Kind: KindFileNotAllowed}
	parsed, err := url.Parse(rawURL)
	if err != nil || !parsed.IsAbs() || !c.allowsFile(parsed) {
		return DownloadedFile{}, notAllowed
	}
	maxAttempts := max(c.config.MaxAttempts, 1)
	var response *http.Response
	for attempt := uint32(1); ; attempt++ {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
		if err != nil {
			return DownloadedFile{}, notAllowed
		}
		setReqwestHeaders(request)
		response, err = c.files.Do(request)
		if err == nil {
			status := response.StatusCode
			if (status >= 500 && status <= 599 || status == http.StatusTooManyRequests) && attempt < maxAttempts {
				drain(response)
				if err := sleep(ctx, c.backoff(attempt)); err != nil {
					return DownloadedFile{}, httpError(err)
				}
				continue
			}
			break
		}
		if errors.Is(err, errRedirectNotAllowed) {
			return DownloadedFile{}, notAllowed
		}
		if ctx.Err() == nil && attempt < maxAttempts {
			if err := sleep(ctx, c.backoff(attempt)); err != nil {
				return DownloadedFile{}, httpError(err)
			}
			continue
		}
		return DownloadedFile{}, httpError(err)
	}
	defer response.Body.Close()
	if !c.allowsFile(response.Request.URL) {
		return DownloadedFile{}, notAllowed
	}
	if status := response.StatusCode; status < 200 || status > 299 {
		return DownloadedFile{}, &NotionError{
			Kind:    KindAPI,
			Status:  uint16(status),
			Code:    "file_download_failed",
			Message: "the file host answered " + statusText(status),
		}
	}
	tooLarge := &NotionError{Kind: KindFileTooLarge, Limit: maxBytes}
	if response.ContentLength >= 0 && uint64(response.ContentLength) > maxBytes {
		return DownloadedFile{}, tooLarge
	}
	var contentType *string
	if value := response.Header.Get("Content-Type"); isVisibleASCII(value) {
		head, _, _ := strings.Cut(value, ";")
		if head = strings.ToLower(strings.TrimSpace(head)); head != "" {
			contentType = &head
		}
	}
	limit := maxBytes
	if limit < math.MaxInt64 {
		limit++
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(min(limit, math.MaxInt64))))
	if err != nil {
		return DownloadedFile{}, httpError(err)
	}
	if uint64(len(body)) > maxBytes {
		return DownloadedFile{}, tooLarge
	}
	return DownloadedFile{Bytes: body, ContentType: contentType, FileName: SuggestedFileName(parsed)}, nil
}

// statusText is http::StatusCode's Display: "503 Service Unavailable".
func statusText(status int) string {
	reasons := map[int]string{
		http.StatusRequestEntityTooLarge:        "Payload Too Large",
		http.StatusRequestURITooLong:            "URI Too Long",
		http.StatusRequestedRangeNotSatisfiable: "Range Not Satisfiable",
	}
	reason, ok := reasons[status]
	if !ok {
		reason = http.StatusText(status)
	}
	if reason == "" {
		reason = "<unknown status code>"
	}
	return fmt.Sprintf("%d %s", status, reason)
}

// isVisibleASCII is HeaderValue::to_str succeeding (tab or visible ASCII only).
func isVisibleASCII(value string) bool {
	for i := 0; i < len(value); i++ {
		if b := value[i]; b != '\t' && (b < 32 || b >= 127) {
			return false
		}
	}
	return true
}

func isASCIIAlphanumeric(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// listPage is ListResponse<T>.
type listPage[T any] struct {
	results    []T
	nextCursor *string
	hasMore    bool
	incomplete bool
}

// decodeList decodes ListResponse<T>: results is required, next_cursor may be null, has_more and
// request_status.type default when absent.
func decodeList[T any](data []byte, decode func([]byte) (T, error)) (listPage[T], error) {
	var page listPage[T]
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return page, err
	}
	if raw == nil {
		return page, errors.New("invalid type: null, expected struct ListResponse")
	}
	resultsRaw, ok := raw["results"]
	if !ok {
		return page, errors.New("missing field `results`")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(resultsRaw, &items); err != nil || items == nil {
		return page, errors.New("invalid type for `results`, expected a sequence")
	}
	page.results = make([]T, 0, len(items))
	for _, item := range items {
		value, err := decode(item)
		if err != nil {
			return page, err
		}
		page.results = append(page.results, value)
	}
	if value, ok := raw["next_cursor"]; ok {
		if err := json.Unmarshal(value, &page.nextCursor); err != nil {
			return page, err
		}
	}
	if value, ok := raw["has_more"]; ok {
		if err := strictBool(value, &page.hasMore); err != nil {
			return page, err
		}
	}
	if value, ok := raw["request_status"]; ok && !isNull(value) {
		var status map[string]json.RawMessage
		if err := json.Unmarshal(value, &status); err != nil {
			return page, err
		}
		kind := ""
		if value, ok := status["type"]; ok {
			if err := strictString(value, &kind); err != nil {
				return page, err
			}
		}
		page.incomplete = kind == "incomplete"
	}
	return page, nil
}

func isNull(data json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(data), []byte("null")) }

func decodeJSON[T any](data []byte) (T, error) {
	var value T
	err := json.Unmarshal(data, &value)
	return value, err
}

// decodeIDOnly is IdOnly: an object with a string `id`.
func decodeIDOnly(data []byte) (string, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return "", err
	}
	value, ok := raw["id"]
	if !ok {
		return "", errors.New("missing field `id`")
	}
	var identifier string
	return identifier, strictString(value, &identifier)
}

// collectList follows next_cursor until has_more is false. GET endpoints take the cursor as a query parameter,
// POST endpoints in the body.
func collectList[T any](ctx context.Context, c *NotionClient, method, path string, body map[string]any,
	decode func([]byte) (T, error)) ([]T, bool, error) {
	pageSize := c.pageSize()
	items := []T{}
	incomplete := false
	var cursor *string
	seen := map[string]bool{}
	for {
		var raw []byte
		var err error
		if method == http.MethodGet {
			query := [][2]string{{"page_size", strconv.FormatUint(uint64(pageSize), 10)}}
			if cursor != nil {
				query = append(query, [2]string{"start_cursor", *cursor})
			}
			err = c.request(ctx, http.MethodGet, path, query, nil, &raw)
		} else {
			requestBody := make(map[string]any, len(body)+2)
			for key, value := range body {
				requestBody[key] = value
			}
			requestBody["page_size"] = pageSize
			if cursor != nil {
				requestBody["start_cursor"] = *cursor
			}
			err = c.request(ctx, method, path, nil, requestBody, &raw)
		}
		if err != nil {
			return nil, false, err
		}
		page, err := decodeList(raw, decode)
		if err != nil {
			return nil, false, decodeError(err)
		}
		items = append(items, page.results...)
		incomplete = incomplete || page.incomplete
		if page.nextCursor == nil || !page.hasMore || seen[*page.nextCursor] {
			break
		}
		seen[*page.nextCursor] = true
		cursor = page.nextCursor
	}
	return items, incomplete, nil
}

func (c *NotionClient) pageSize() uint32 { return min(max(c.config.PageSize, 1), 100) }

// errorBody is Notion's error object; a body that does not decode is all defaults.
type errorBody struct {
	Code           *string        `json:"code"`
	Message        *string        `json:"message"`
	AdditionalData map[string]any `json:"additional_data"`
}

func (e *errorBody) message() string {
	if e.Message == nil {
		return ""
	}
	return *e.Message
}

func (e *errorBody) additional(key string) (string, bool) {
	value, ok := e.AdditionalData[key].(string)
	return value, ok
}

// request sends one API call with rate limiting and retries, and decodes a successful body into out (a *[]byte
// receives the raw body).
func (c *NotionClient) request(ctx context.Context, method, path string, query [][2]string, body map[string]any,
	out any) error {
	target := c.baseURL + path
	if len(query) > 0 {
		separator := "?"
		if strings.Contains(path, "?") {
			separator = "&"
		}
		var encoded strings.Builder
		for i, pair := range query {
			if i > 0 {
				encoded.WriteByte('&')
			}
			encoded.WriteString(formURLEncode(pair[0]) + "=" + formURLEncode(pair[1]))
		}
		target += separator + encoded.String()
	}
	if _, err := url.Parse(target); err != nil {
		return configError("request URL: " + err.Error())
	}
	var payload []byte
	if body != nil {
		payload = doc.Marshal(body)
	}
	maxAttempts := max(c.config.MaxAttempts, 1)
	for attempt := uint32(1); ; attempt++ {
		if err := c.limiter.acquire(ctx); err != nil {
			return httpError(err)
		}
		var reader io.Reader
		if payload != nil {
			reader = bytes.NewReader(payload)
		}
		request, err := http.NewRequestWithContext(ctx, method, target, reader)
		if err != nil {
			return configError("request URL: " + err.Error())
		}
		setReqwestHeaders(request)
		request.Header.Set("Authorization", c.authorization)
		request.Header.Set("Notion-Version", NotionVersion)
		if payload != nil {
			request.Header.Set("Content-Type", "application/json")
		}
		response, err := c.api.Do(request)
		if err != nil {
			if ctx.Err() == nil && attempt < maxAttempts {
				if err := sleep(ctx, c.backoff(attempt)); err != nil {
					return httpError(err)
				}
				continue
			}
			return httpError(err)
		}
		status := response.StatusCode
		if status >= 200 && status <= 299 {
			data, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil {
				return httpError(err)
			}
			if raw, ok := out.(*[]byte); ok {
				*raw = data
				return nil
			}
			if err := json.Unmarshal(data, out); err != nil {
				return decodeError(err)
			}
			return nil
		}
		var headerRetryAfter *time.Duration
		if values := response.Header.Values("Retry-After"); len(values) > 0 && isVisibleASCII(values[0]) {
			headerRetryAfter = parseSeconds(values[0])
		}
		data, _ := io.ReadAll(response.Body)
		response.Body.Close()
		var errBody errorBody
		if json.Unmarshal(data, &errBody) != nil {
			errBody = errorBody{}
		}
		switch {
		case status == 429 || status == 529:
			if reason, _ := errBody.additional("rate_limit_reason"); reason == "public_api_request_blocked" {
				return &NotionError{Kind: KindBlocked, Message: errBody.message()}
			}
			retryAfter := headerRetryAfter
			if retryAfter == nil {
				if raw, ok := errBody.additional("retry_after"); ok {
					retryAfter = parseSeconds(raw)
				}
			}
			wait := c.backoff(attempt)
			if retryAfter != nil {
				wait = *retryAfter
			}
			if attempt >= maxAttempts || wait > c.config.MaxRetryAfter {
				return &NotionError{Kind: KindRateLimited, RetryAfter: retryAfter}
			}
			c.limiter.pause(wait)
		case (status == 500 || status == 502 || status == 503 || status == 504) && attempt < maxAttempts:
			if err := sleep(ctx, c.backoff(attempt)); err != nil {
				return httpError(err)
			}
		case status == 401:
			return &NotionError{Kind: KindUnauthorized, Message: errBody.message()}
		case status == 403:
			return &NotionError{Kind: KindRestrictedResource, Message: errBody.message()}
		case status == 404:
			return &NotionError{Kind: KindObjectNotFound, Message: errBody.message()}
		default:
			code := ""
			if errBody.Code != nil {
				code = *errBody.Code
			}
			return &NotionError{Kind: KindAPI, Status: uint16(status), Code: code, Message: errBody.message()}
		}
	}
}

// setReqwestHeaders makes a request look like reqwest's: `accept: */*` and no User-Agent.
func setReqwestHeaders(request *http.Request) {
	request.Header.Set("Accept", "*/*")
	request.Header["User-Agent"] = []string{""}
}

// formURLEncode is form_urlencoded::byte_serialize: alphanumerics and `*-._` stay, space is `+`.
func formURLEncode(value string) string {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		b := value[i]
		switch {
		case isASCIIAlphanumeric(b) || b == '*' || b == '-' || b == '.' || b == '_':
			out.WriteByte(b)
		case b == ' ':
			out.WriteByte('+')
		default:
			fmt.Fprintf(&out, "%%%02X", b)
		}
	}
	return out.String()
}

// backoff is InitialBackoff * 2^(attempt-1), at most MaxBackoff.
func (c *NotionClient) backoff(attempt uint32) time.Duration {
	exponent := min(max(attempt, 1)-1, 16)
	factor := time.Duration(1) << exponent
	wait := c.config.InitialBackoff
	if wait > 0 && wait > time.Duration(math.MaxInt64)/factor {
		wait = time.Duration(math.MaxInt64)
	} else {
		wait *= factor
	}
	return min(wait, c.config.MaxBackoff)
}

func httpError(err error) error {
	var urlErr *url.Error
	message := err.Error()
	if errors.As(err, &urlErr) {
		// reqwest's without_url: never put a (signed) URL in the message.
		message = urlErr.Err.Error()
	}
	return &NotionError{Kind: KindHTTP, Message: message, Err: err}
}

func decodeError(err error) error { return &NotionError{Kind: KindDecode, Message: err.Error()} }

func checkedID(raw string) (string, error) {
	id, ok := NormalizeID(raw)
	if !ok {
		return "", &NotionError{Kind: KindInvalidID}
	}
	return id, nil
}

func searchBody(kind SearchKind) map[string]any {
	body := map[string]any{}
	object := ""
	switch kind {
	case SearchPages:
		object = "page"
	case SearchDataSources:
		object = "data_source"
	}
	if object != "" {
		body["filter"] = map[string]any{"property": "object", "value": object}
	}
	return body
}

// parseSeconds parses a Retry-After number of seconds (fractions allowed, HTTP dates ignored), at most a day.
func parseSeconds(raw string) *time.Duration {
	raw = strings.TrimSpace(raw)
	// The number syntax takes no hex floats or digit separators.
	if strings.ContainsAny(raw, "xX_pP") {
		return nil
	}
	seconds, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 {
		return nil
	}
	wait := time.Duration(math.Round(math.Min(seconds, 86_400) * float64(time.Second)))
	return &wait
}

func drain(response *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	response.Body.Close()
}

func sleep(ctx context.Context, wait time.Duration) error {
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// rateLimiter spaces requests interval apart; pause pushes the next slot out for every caller.
type rateLimiter struct {
	interval time.Duration
	mu       sync.Mutex
	next     time.Time
}

func (l *rateLimiter) acquire(ctx context.Context) error {
	l.mu.Lock()
	now := time.Now()
	slot := l.next
	if slot.Before(now) {
		slot = now
	}
	l.next = slot.Add(l.interval)
	l.mu.Unlock()
	return sleep(ctx, time.Until(slot))
}

func (l *rateLimiter) pause(wait time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if resume := time.Now().Add(wait); l.next.Before(resume) {
		l.next = resume
	}
}
