// Package klipy searches GIFs and stickers on KLIPY (https://klipy.com). The API key is a path segment of KLIPY's
// URLs, so the browser never sees it: Orbit searches for the chat composer, and the browser shows the images
// straight from KLIPY's CDN. The key never appears in an error or a log line: a net/http error names the URL, so
// every failure becomes an Error without it.
//
// The answers are kept for a minute in memory, per server.
package klipy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/files"
)

// APIBase is KLIPY's API; the key and the catalog follow.
const APIBase = "https://api.klipy.com/api/v1"

const (
	userAgent = "Orbit/1.0 (chat GIFs)"
	perPage   = "24"
	// contentFilter is KLIPY's safety level (off, low, medium, high; https://docs.klipy.com/content-filtering):
	// about PG-13, for a work chat.
	contentFilter = "medium"
	// formatFilter is only the formats that variant reads.
	formatFilter = "webp,gif"
	// maxBodyBytes is the most bytes of one answer.
	maxBodyBytes = 2 * 1024 * 1024
	// maxFullBytes is the most bytes of the image a message shows, when KLIPY has no md size.
	maxFullBytes = 4 * 1024 * 1024
	// MaxMediaSide is the largest width or height of an image a message shows.
	MaxMediaSide = 4096
	// MaxMediaURLBytes is the most bytes of a media URL.
	MaxMediaURLBytes = 2048
	// maxTitleChars is the characters of an item's title.
	maxTitleChars   = 200
	cacheTTL        = time.Minute
	maxCacheEntries = 200
)

// formats are the formats Orbit shows, best first.
var formats = [...]string{"webp", "gif"}

// Kind is what a message's media is: a GIF or a sticker from KLIPY (ChatMediaKind).
type Kind string

const (
	Gif     Kind = "gif"
	Sticker Kind = "sticker"
)

// ParseKind is the kind of a stored or sent value.
func ParseKind(value string) (Kind, bool) {
	switch Kind(value) {
	case Gif, Sticker:
		return Kind(value), true
	}
	return "", false
}

// Catalog is one of the two KLIPY catalogs that chat uses.
type Catalog string

const (
	Gifs     Catalog = "gifs"
	Stickers Catalog = "stickers"
)

// ParseCatalog is the catalog of a path segment: gifs or stickers.
func ParseCatalog(value string) (Catalog, bool) {
	switch Catalog(value) {
	case Gifs, Stickers:
		return Catalog(value), true
	}
	return "", false
}

func (c Catalog) kind() Kind {
	if c == Stickers {
		return Sticker
	}
	return Gif
}

// Image is one size of a GIF or sticker on KLIPY's CDN (KlipyImage).
type Image struct {
	// An https URL on klipy.com or one of its subdomains.
	URL    string `json:"url"`
	Width  uint32 `json:"width"`
	Height uint32 `json:"height"`
}

// Item is a GIF or sticker that a chat message can show: send Full with its Kind and Title as the message's media
// (KlipyItem).
type Item struct {
	// KLIPY's id.
	ID string `json:"id"`
	// May be empty.
	Title string `json:"title"`
	Kind  Kind   `json:"kind"`
	// A small size for the picker grid.
	Preview Image `json:"preview"`
	// The size a message shows.
	Full Image `json:"full"`
}

// Page is one page of trending GIFs or stickers, or of search results (KlipyPage).
type Page struct {
	Items []Item `json:"items"`
	// Another page follows.
	HasNext bool `json:"has_next"`
}

// Error is why KLIPY gave no page. None of them names the URL: it has the API key.
type Error struct {
	// Status is KLIPY's HTTP status; 0 for a connection error or an unexpected payload.
	Status  int
	Payload bool
}

func (e *Error) Error() string {
	switch {
	case e.Status != 0:
		return fmt.Sprintf("KLIPY answered with HTTP %d", e.Status)
	case e.Payload:
		return "KLIPY returned an unexpected payload"
	}
	return "the KLIPY request failed (connection error)"
}

var (
	errConnection = &Error{}
	errPayload    = &Error{Payload: true}
)

type cacheKey struct {
	catalog Catalog
	query   string
	page    uint32
}

type cached struct {
	at   time.Time
	page Page
}

// Client searches KLIPY.
type Client struct {
	client *http.Client
	base   string
	mu     sync.Mutex
	cache  map[cacheKey]cached
}

// New is a client of KLIPY's API that reaches public addresses only.
func New() *Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	// A proxy from the environment would resolve the host itself, past the public dialer.
	transport := &http.Transport{Proxy: nil, DialContext: files.PublicDialer(dialer),
		TLSHandshakeTimeout: 5 * time.Second}
	return NewWithClient(APIBase, &http.Client{Transport: transport})
}

// NewWithClient is a client of the API at base over client (for tests). Redirects are not followed.
func NewWithClient(base string, client *http.Client) *Client {
	c := *client
	c.Timeout = 10 * time.Second
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{client: &c, base: strings.TrimRight(base, "/"), cache: map[cacheKey]cached{}}
}

// Browse is what is trending when query is blank, search results otherwise. page starts at 1.
func (c *Client) Browse(ctx context.Context, apiKey string, catalog Catalog, query string, page uint32) (Page, error) {
	query = strings.TrimSpace(query)
	key := cacheKey{catalog: catalog, query: strings.ToLower(query), page: page}
	if hit, ok := c.cached(key); ok {
		return hit, nil
	}
	endpoint := "trending"
	if query != "" {
		endpoint = "search"
	}
	params := url.Values{}
	params.Set("page", strconv.FormatUint(uint64(page), 10))
	params.Set("per_page", perPage)
	params.Set("content_filter", contentFilter)
	params.Set("format_filter", formatFilter)
	if query != "" {
		params.Set("q", query)
	}
	target := c.base + "/" + url.PathEscape(apiKey) + "/" + string(catalog) + "/" + endpoint + "?" + params.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return Page{}, errConnection
	}
	request.Header.Set("User-Agent", userAgent)
	request.Header.Set("Accept", "application/json")
	// The error of Do names the URL, and so the key: it is dropped here.
	response, err := c.client.Do(request)
	if err != nil {
		return Page{}, errConnection
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return Page{}, &Error{Status: response.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBodyBytes+1))
	if err != nil {
		return Page{}, errConnection
	}
	if len(body) > maxBodyBytes {
		return Page{}, errPayload
	}
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		return Page{}, errPayload
	}
	result, ok := normalizePage(value, catalog.kind())
	if !ok {
		return Page{}, errPayload
	}
	c.store(key, result)
	return result, nil
}

func (c *Client) cached(key cacheKey) (Page, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	hit, ok := c.cache[key]
	if !ok || time.Since(hit.at) >= cacheTTL {
		return Page{}, false
	}
	return hit.page, true
}

func (c *Client) store(key cacheKey, page Page) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.cache) >= maxCacheEntries {
		for k, hit := range c.cache {
			if time.Since(hit.at) >= cacheTTL {
				delete(c.cache, k)
			}
		}
		if len(c.cache) >= maxCacheEntries {
			clear(c.cache)
		}
	}
	c.cache[key] = cached{at: time.Now(), page: page}
}

// MediaURL is the URL as Orbit stores it when it is a KLIPY image: https on klipy.com or one of its subdomains,
// without a user, a password or a port, at most MaxMediaURLBytes bytes.
func MediaURL(raw string) (string, bool) {
	if len(raw) > MaxMediaURLBytes || strings.TrimSpace(raw) != raw {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Opaque != "" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if strings.HasSuffix(u.Host, ":") || net.ParseIP(host) != nil {
		return "", false
	}
	if host != "klipy.com" && !strings.HasSuffix(host, ".klipy.com") {
		return "", false
	}
	u.Host = host
	if u.Path == "" {
		u.Path = "/"
	}
	normalized := u.String()
	if len(normalized) > MaxMediaURLBytes {
		return "", false
	}
	return normalized, true
}

// ValidTitle reports whether a trimmed media title fits: at most 200 characters, no control character (Postgres
// text refuses NUL, and no title needs one).
func ValidTitle(title string) bool {
	if utf8.RuneCountInString(title) > maxTitleChars || !utf8.ValidString(title) {
		return false
	}
	return strings.IndexFunc(title, unicode.IsControl) < 0
}

// ValidSide reports whether a width or height is 1–4096.
func ValidSide(value int64) bool { return value >= 1 && value <= MaxMediaSide }

// variantOf is one size of an item: its tier (hd, md, sm, xs), the image, and its bytes when KLIPY says.
type variantOf struct {
	tier  string
	image Image
	size  *uint64
}

func (v *variantOf) weight() uint64 {
	if v.size != nil {
		return *v.size
	}
	return uint64(v.image.Width) * uint64(v.image.Height)
}

// normalizePage reads data.data[] and data.has_next of a KLIPY answer. Items without a usable image (ads among
// them) are skipped; false when the answer has no such list.
func normalizePage(value any, kind Kind) (Page, bool) {
	root, ok := value.(map[string]any)
	if !ok {
		return Page{}, false
	}
	data, ok := root["data"].(map[string]any)
	if !ok {
		return Page{}, false
	}
	list, ok := data["data"].([]any)
	if !ok {
		return Page{}, false
	}
	page := Page{Items: []Item{}}
	for _, raw := range list {
		if item, ok := normalizeItem(raw, kind); ok {
			page.Items = append(page.Items, item)
		}
	}
	page.HasNext, _ = data["has_next"].(bool)
	return page, true
}

func normalizeItem(raw any, kind Kind) (Item, bool) {
	item, ok := raw.(map[string]any)
	if !ok {
		return Item{}, false
	}
	if t, ok := item["type"].(string); ok && strings.EqualFold(t, "ad") {
		return Item{}, false
	}
	var itemID string
	switch v := item["id"].(type) {
	case string:
		itemID = v
	case float64:
		itemID = strconv.FormatFloat(v, 'f', -1, 64)
	}
	if itemID == "" {
		slug, _ := item["slug"].(string)
		if slug == "" {
			return Item{}, false
		}
		itemID = slug
	}
	fileMap, ok := item["file"].(map[string]any)
	if !ok {
		return Item{}, false
	}
	var variants []variantOf
	for tier, value := range fileMap {
		if v, ok := variant(tier, value); ok {
			variants = append(variants, v)
		}
	}
	if len(variants) == 0 {
		return Item{}, false
	}
	byTier := func(name string) *variantOf {
		for i := range variants {
			if variants[i].tier == name {
				return &variants[i]
			}
		}
		return nil
	}
	// smallest is the smallest size: by bytes, or by area when KLIPY gives no size. Ties go to the tier name, so
	// the choice does not follow Go's map order.
	smallest := func() *variantOf {
		best := &variants[0]
		for i := range variants[1:] {
			v := &variants[i+1]
			if v.weight() < best.weight() || (v.weight() == best.weight() && v.tier < best.tier) {
				best = v
			}
		}
		return best
	}
	full := byTier("md")
	if full == nil {
		for i := range variants {
			v := &variants[i]
			if v.size == nil || *v.size > maxFullBytes {
				continue
			}
			if full == nil || v.weight() > full.weight() || (v.weight() == full.weight() && v.tier < full.tier) {
				full = v
			}
		}
	}
	if full == nil {
		full = smallest()
	}
	preview := byTier("sm")
	if preview == nil {
		preview = byTier("xs")
	}
	if preview == nil {
		preview = smallest()
	}
	title, _ := item["title"].(string)
	// A control character (a newline, a tab) becomes a space: the title must pass ValidTitle when a message sends it.
	title = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, title)
	return Item{ID: itemID, Title: takeChars(strings.TrimSpace(title), maxTitleChars), Kind: kind,
		Preview: preview.image, Full: full.image}, true
}

// variant is the best format of one tier (file[tier][format] = {url, width, height, size}) that a message may show.
func variant(tier string, value any) (variantOf, bool) {
	formatMap, ok := value.(map[string]any)
	if !ok {
		return variantOf{}, false
	}
	for _, format := range formats {
		file, ok := formatMap[format].(map[string]any)
		if !ok {
			continue
		}
		raw, ok := file["url"].(string)
		if !ok {
			continue
		}
		u, ok := MediaURL(raw)
		if !ok {
			continue
		}
		width, okWidth := side(file["width"])
		height, okHeight := side(file["height"])
		if !okWidth || !okHeight {
			continue
		}
		v := variantOf{tier: tier, image: Image{URL: u, Width: width, Height: height}}
		if size, ok := unsigned(file["size"]); ok {
			v.size = &size
		}
		return v, true
	}
	return variantOf{}, false
}

func unsigned(value any) (uint64, bool) {
	n, ok := value.(float64)
	if !ok || n < 0 || n != float64(uint64(n)) {
		return 0, false
	}
	return uint64(n), true
}

func side(value any) (uint32, bool) {
	n, ok := unsigned(value)
	if !ok || n < 1 || n > MaxMediaSide {
		return 0, false
	}
	return uint32(n), true
}

// takeChars is the first n characters of s.
func takeChars(s string, n int) string {
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}
