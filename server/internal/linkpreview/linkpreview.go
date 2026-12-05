// Package linkpreview makes previews of the URLs in chat messages. The server reads the
// page for the members: an X post through the FxTwitter API, a YouTube video through oEmbed, any other page
// through its Open Graph tags.
//
// A member picks the URL, so the fetch must not reach the server's own network (SSRF). Only http(s) URLs on the
// default ports are read; the dialer refuses every address that is not public, so a redirect and a DNS rebind
// are covered too; an IP address in a URL is checked directly. URLs are parsed as the WHATWG URL parser does,
// so http://2130706433 and http://0x7f.1 are the IPv4 address 127.0.0.1 here too.
package linkpreview

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/files"
)

const (
	// The page bytes that are read. The tags are in the head.
	maxBodyBytes = 512 * 1024
	maxRedirects = 5
	maxURLBytes  = 2048
	hitTTL       = time.Hour
	missTTL      = 10 * time.Minute
	maxCache     = 2048
	// Fetches that run at the same time. More wait.
	maxFetches   = 8
	maxFetchWait = 4 * time.Second
	userAgent    = "Mozilla/5.0 (compatible; OrbitBot/1.0; link preview)"
)

// Kind is what a preview shows (LinkPreviewKind).
type Kind string

const (
	// KindLink is a page with Open Graph tags.
	KindLink Kind = "link"
	// KindX is a post on X.
	KindX Kind = "x"
	// KindYoutube is a YouTube video: VideoID plays it.
	KindYoutube Kind = "youtube"
	// KindImage: the URL is an image.
	KindImage Kind = "image"
)

// Preview is what a URL shows as a card (LinkPreview). Image URLs are always https.
type Preview struct {
	URL         string  `json:"url"`
	Kind        Kind    `json:"kind"`
	SiteName    *string `json:"site_name"`
	Title       *string `json:"title"`
	Description *string `json:"description"`
	ImageURL    *string `json:"image_url"`
	// The page asks for a wide image (summary_large_image).
	LargeImage      bool    `json:"large_image"`
	IconURL         *string `json:"icon_url"`
	AuthorName      *string `json:"author_name"`
	AuthorHandle    *string `json:"author_handle"`
	AuthorAvatarURL *string `json:"author_avatar_url"`
	VideoID         *string `json:"video_id"`
	// The video of a post, as an mp4 on X's video host. ImageURL is its poster.
	VideoURL    *string `json:"video_url"`
	VideoWidth  *uint32 `json:"video_width"`
	VideoHeight *uint32 `json:"video_height"`
	// Unix seconds.
	CreatedAt *int64  `json:"created_at"`
	Replies   *uint64 `json:"replies"`
	Reposts   *uint64 `json:"reposts"`
	Likes     *uint64 `json:"likes"`
}

func newPreview(u *webURL, kind Kind) *Preview { return &Preview{URL: u.String(), Kind: kind} }

// Config is where the previews come from (LinkPreviewConfig). The defaults are the public services; tests name
// local ones.
type Config struct {
	XAPI          string
	YoutubeOEmbed string
	// Tests only: lets a URL name a local address and any port.
	AllowLocal bool
}

// DefaultConfig is the public services.
func DefaultConfig() Config {
	return Config{XAPI: "https://api.fxtwitter.com", YoutubeOEmbed: "https://www.youtube.com/oembed"}
}

type cached struct {
	at      time.Time
	preview *Preview
}

// Previewer reads and caches link previews (LinkPreviewer).
type Previewer struct {
	client  *http.Client
	config  Config
	mu      sync.Mutex
	cache   map[string]cached
	fetches chan struct{}
}

// New is a previewer for config.
func New(config Config) *Previewer {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	dial := dialer.DialContext
	if !config.AllowLocal {
		dial = files.PublicDialer(dialer)
	}
	transport := &http.Transport{
		// A proxy from the environment would resolve the host itself, past the checks here.
		Proxy:               nil,
		DialContext:         dial,
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 5 * time.Second,
		// reqwest is built without gzip: the body limit counts the bytes as sent.
		DisableCompression: true,
	}
	allowLocal := config.AllowLocal
	client := &http.Client{
		Transport: transport,
		Timeout:   8 * time.Second,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errors.New("too many redirects")
			}
			target, ok := parseWebURL(request.URL.String())
			if !ok || !allowedTarget(target, allowLocal) {
				return errors.New("redirect to a target that is not public")
			}
			return nil
		},
	}
	return &Previewer{client: client, config: config, cache: map[string]cached{},
		fetches: make(chan struct{}, maxFetches)}
}

// Preview is the preview of raw, or nil: not a URL that may be read, not reachable, or a page with nothing to
// show. Both answers are kept for a while.
func (p *Previewer) Preview(ctx context.Context, raw string) *Preview {
	target, ok := parseTarget(raw, p.config.AllowLocal)
	if !ok {
		return nil
	}
	key := target.String()
	if preview, ok := p.cached(key); ok {
		return preview
	}
	// A request that cannot start soon gives no preview; it does not join an endless queue.
	timer := time.NewTimer(maxFetchWait)
	defer timer.Stop()
	select {
	case p.fetches <- struct{}{}:
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return nil
	}
	preview, done := func() (*Preview, bool) {
		defer func() { <-p.fetches }()
		// A request that waited may find the answer of the one before it.
		if preview, ok := p.cached(key); ok {
			return preview, true
		}
		return p.fetch(ctx, target), false
	}()
	if !done {
		p.store(key, preview)
	}
	return preview
}

func ttl(preview *Preview) time.Duration {
	if preview != nil {
		return hitTTL
	}
	return missTTL
}

func (p *Previewer) cached(key string) (*Preview, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.cache[key]
	if !ok || time.Since(entry.at) >= ttl(entry.preview) {
		return nil, false
	}
	return entry.preview, true
}

func (p *Previewer) store(key string, preview *Preview) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.cache) >= maxCache {
		for key, entry := range p.cache {
			if time.Since(entry.at) >= ttl(entry.preview) {
				delete(p.cache, key)
			}
		}
		if len(p.cache) >= maxCache {
			clear(p.cache)
		}
	}
	p.cache[key] = cached{at: time.Now(), preview: preview}
}

func (p *Previewer) fetch(ctx context.Context, target *webURL) *Preview {
	if path, ok := xStatusPath(target); ok {
		return p.fetchX(ctx, target, path)
	}
	if videoID, ok := youtubeVideoID(target); ok {
		return p.fetchYoutube(ctx, target, videoID)
	}
	return p.fetchPage(ctx, target)
}

// get is a GET with the previewer's agent; nil unless the answer is a success.
func (p *Previewer) get(ctx context.Context, target string, accept string) *http.Response {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil
	}
	request.Header.Set("User-Agent", userAgent)
	if accept != "" {
		request.Header.Set("Accept", accept)
	}
	response, err := p.client.Do(request)
	if err != nil {
		return nil
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		response.Body.Close()
		return nil
	}
	return response
}

func (p *Previewer) fetchX(ctx context.Context, target *webURL, path string) *Preview {
	response := p.get(ctx, p.config.XAPI+path, "")
	if response == nil {
		return nil
	}
	body, ok := readBody(response)
	if !ok {
		return nil
	}
	var answer fxResponse
	if json.Unmarshal(body, &answer) != nil || answer.Tweet == nil {
		return nil
	}
	return xPreview(target, *answer.Tweet)
}

func (p *Previewer) fetchYoutube(ctx context.Context, target *webURL, videoID string) *Preview {
	watch := "https://www.youtube.com/watch?v=" + videoID
	separator := "?"
	if strings.Contains(p.config.YoutubeOEmbed, "?") {
		separator = "&"
	}
	response := p.get(ctx, p.config.YoutubeOEmbed+separator+"url="+url.QueryEscape(watch)+"&format=json", "")
	if response == nil {
		return nil
	}
	body, ok := readBody(response)
	if !ok {
		return nil
	}
	var answer struct {
		Title      *string `json:"title"`
		AuthorName *string `json:"author_name"`
	}
	if json.Unmarshal(body, &answer) != nil || answer.Title == nil {
		return nil
	}
	title, ok := clean(*answer.Title, 200)
	if !ok {
		return nil
	}
	preview := newPreview(target, KindYoutube)
	preview.SiteName = ptr("YouTube")
	preview.Title = &title
	if answer.AuthorName != nil {
		preview.AuthorName = optional(clean(*answer.AuthorName, 100))
	}
	preview.ImageURL = ptr("https://i.ytimg.com/vi/" + videoID + "/hqdefault.jpg")
	preview.VideoID = &videoID
	return preview
}

func (p *Previewer) fetchPage(ctx context.Context, target *webURL) *Preview {
	response := p.get(ctx, target.String(), "text/html,application/xhtml+xml,image/*;q=0.8")
	if response == nil {
		return nil
	}
	contentType := strings.ToLower(headerText(response.Header.Get("Content-Type")))
	if strings.HasPrefix(contentType, "image/") {
		response.Body.Close()
		imageURL, ok := httpsURL(target, target.String())
		if !ok {
			return nil
		}
		preview := newPreview(target, KindImage)
		preview.ImageURL = &imageURL
		return preview
	}
	if !strings.HasPrefix(contentType, "text/html") && !strings.HasPrefix(contentType, "application/xhtml+xml") {
		response.Body.Close()
		return nil
	}
	// Relative image URLs are relative to the page that answered, after the redirects.
	base, ok := parseWebURL(response.Request.URL.String())
	if !ok {
		base = target
	}
	body, ok := readBody(response)
	if !ok {
		return nil
	}
	return pagePreview(target, base, strings.ToValidUTF8(string(body), "�"))
}

// headerText is the value if it is visible ASCII only, else empty.
func headerText(value string) string {
	for i := 0; i < len(value); i++ {
		if c := value[i]; c != '\t' && (c < 0x20 || c >= 0x7f) {
			return ""
		}
	}
	return value
}

// readBody is the start of the body, up to maxBodyBytes; false when reading fails.
func readBody(response *http.Response) ([]byte, bool) {
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBodyBytes))
	return body, err == nil
}

// parseTarget is the URL of a message as a target that may be read.
func parseTarget(raw string, allowLocal bool) (*webURL, bool) {
	if len(raw) > maxURLBytes {
		return nil, false
	}
	target, ok := parseWebURL(raw)
	if !ok {
		return nil, false
	}
	target.fragment = nil
	return target, allowedTarget(target, allowLocal)
}

// allowedTarget is an http(s) URL without credentials, on the default port, whose host is not a local address. A
// host name is checked when it resolves (the public dialer).
func allowedTarget(target *webURL, allowLocal bool) bool {
	if target.scheme != "http" && target.scheme != "https" {
		return false
	}
	if target.username != "" || target.password != "" {
		return false
	}
	if allowLocal {
		return target.host != ""
	}
	if target.port != 0 {
		return false
	}
	if !target.ip.IsValid() {
		return true
	}
	return files.IsPublicIP(target.ip)
}

func hostOf(target *webURL) string {
	return strings.TrimPrefix(strings.ToLower(target.host), "www.")
}

// xStatusPath is /{user}/status/{id} of a post on X, for the FxTwitter API.
func xStatusPath(target *webURL) (string, bool) {
	switch hostOf(target) {
	case "x.com", "twitter.com", "mobile.twitter.com", "mobile.x.com":
	default:
		return "", false
	}
	segments := target.pathSegments()
	if len(segments) < 3 {
		return "", false
	}
	user, status, postID := segments[0], segments[1], segments[2]
	name := user != "" && strings.Trim(user, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") == ""
	if !name || status != "status" || postID == "" || strings.Trim(postID, "0123456789") != "" {
		return "", false
	}
	return "/" + user + "/status/" + postID, true
}

func youtubeVideoID(target *webURL) (string, bool) {
	segments := target.pathSegments()
	var videoID string
	switch hostOf(target) {
	case "youtu.be":
		videoID = segments[0]
	case "youtube.com", "m.youtube.com", "music.youtube.com":
		switch segments[0] {
		case "watch":
			value, ok := target.queryPair("v")
			if !ok {
				return "", false
			}
			videoID = value
		case "shorts", "live", "embed":
			if len(segments) < 2 {
				return "", false
			}
			videoID = segments[1]
		default:
			return "", false
		}
	default:
		return "", false
	}
	if len(videoID) != 11 ||
		strings.Trim(videoID, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
		return "", false
	}
	return videoID, true
}

type fxResponse struct {
	Tweet *fxTweet `json:"tweet"`
}

type fxTweet struct {
	Text             string    `json:"text"`
	Author           *fxAuthor `json:"author"`
	Replies          *uint64   `json:"replies"`
	Retweets         *uint64   `json:"retweets"`
	Likes            *uint64   `json:"likes"`
	CreatedTimestamp *int64    `json:"created_timestamp"`
	Media            *fxMedia  `json:"media"`
}

type fxAuthor struct {
	Name       *string `json:"name"`
	ScreenName *string `json:"screen_name"`
	AvatarURL  *string `json:"avatar_url"`
}

type fxMedia struct {
	Photos []fxPhoto `json:"photos"`
	Videos []fxVideo `json:"videos"`
}

type fxPhoto struct {
	URL *string `json:"url"`
}

type fxVideo struct {
	URL          *string    `json:"url"`
	ThumbnailURL *string    `json:"thumbnail_url"`
	Width        *uint32    `json:"width"`
	Height       *uint32    `json:"height"`
	Formats      []fxFormat `json:"formats"`
}

type fxFormat struct {
	URL       *string `json:"url"`
	Bitrate   *uint64 `json:"bitrate"`
	Container *string `json:"container"`
}

const (
	// xVideoHost is the host of X's videos. Chat plays an mp4 from this host.
	xVideoHost = "video.twimg.com"
	// maxVideoBitrate is about 720p. A chat card needs no more.
	maxVideoBitrate = 2_500_000
)

// xVideoURL is the mp4 to play: the best one up to maxVideoBitrate, else the smallest, else the default.
func xVideoURL(video fxVideo) (string, bool) {
	type format struct {
		bitrate uint64
		url     string
	}
	var formats []format
	for _, f := range video.Formats {
		if f.Container != nil && *f.Container == "mp4" && f.Bitrate != nil && f.URL != nil {
			formats = append(formats, format{*f.Bitrate, *f.URL})
		}
	}
	sort.SliceStable(formats, func(i, j int) bool { return formats[i].bitrate < formats[j].bitrate })
	picked := ""
	for i := len(formats) - 1; i >= 0; i-- {
		if formats[i].bitrate <= maxVideoBitrate {
			picked = formats[i].url
			break
		}
	}
	switch {
	case picked != "":
	case len(formats) > 0:
		picked = formats[0].url
	case video.URL != nil:
		picked = *video.URL
	default:
		return "", false
	}
	parsed, ok := parseWebURL(picked)
	if !ok || parsed.scheme != "https" || parsed.host != xVideoHost {
		return "", false
	}
	return parsed.String(), true
}

func xPreview(target *webURL, tweet fxTweet) *Preview {
	preview := newPreview(target, KindX)
	preview.SiteName = ptr("X")
	preview.Description = optional(cleanLines(tweet.Text, 1000))
	if author := tweet.Author; author != nil {
		if author.Name != nil {
			preview.AuthorName = optional(clean(*author.Name, 100))
		}
		if author.ScreenName != nil {
			preview.AuthorHandle = optional(clean(*author.ScreenName, 50))
		}
		if author.AvatarURL != nil {
			preview.AuthorAvatarURL = optional(httpsURL(target, *author.AvatarURL))
		}
	}
	if media := tweet.Media; media != nil {
		// A post's video goes before its photos: the poster shows, and the reader can play it.
		var poster *string
		if len(media.Videos) > 0 {
			video := media.Videos[0]
			poster = video.ThumbnailURL
			if poster != nil {
				preview.VideoURL = optional(xVideoURL(video))
				preview.VideoWidth, preview.VideoHeight = video.Width, video.Height
			}
		}
		var photo *string
		for _, candidate := range media.Photos {
			if candidate.URL != nil {
				photo = candidate.URL
				break
			}
		}
		image := poster
		if preview.VideoURL == nil && photo != nil {
			image = photo
		}
		if image != nil {
			preview.ImageURL = optional(httpsURL(target, *image))
		}
		preview.LargeImage = preview.ImageURL != nil
	}
	// Within what a date can show (to the year 2100).
	if seconds := tweet.CreatedTimestamp; seconds != nil && *seconds >= 0 && *seconds < 4_102_444_800 {
		preview.CreatedAt = seconds
	}
	preview.Replies, preview.Reposts, preview.Likes = tweet.Replies, tweet.Retweets, tweet.Likes
	return preview
}

// pagePreview is the card of a page from its Open Graph and Twitter tags; nil without a title.
func pagePreview(target, base *webURL, html string) *Preview {
	head := parseHead(html)
	meta := func(names ...string) (string, bool) {
		for _, name := range names {
			if content, ok := head.meta[name]; ok {
				// An empty tag (og:title="") says nothing: the next name is read.
				if content = strings.TrimSpace(content); content != "" {
					return content, true
				}
			}
		}
		return "", false
	}
	rawTitle, ok := meta("og:title", "twitter:title")
	if !ok {
		if head.title == nil {
			return nil
		}
		rawTitle = *head.title
	}
	title, ok := clean(rawTitle, 200)
	if !ok {
		return nil
	}
	preview := newPreview(target, KindLink)
	preview.Title = &title
	if description, ok := meta("og:description", "twitter:description", "description"); ok {
		preview.Description = optional(clean(description, 400))
	}
	if name, ok := meta("og:site_name"); ok {
		preview.SiteName = optional(clean(name, 60))
	}
	if preview.SiteName == nil {
		preview.SiteName = ptr(hostOf(base))
	}
	if src, ok := meta("og:image:secure_url", "og:image", "og:image:url", "twitter:image", "twitter:image:src"); ok {
		preview.ImageURL = optional(httpsURL(base, src))
	}
	card, _ := meta("twitter:card")
	preview.LargeImage = preview.ImageURL != nil && card == "summary_large_image"
	icon := "/favicon.ico"
	if head.icon != nil {
		icon = *head.icon
	}
	preview.IconURL = optional(httpsURL(base, icon))
	return preview
}

// httpsURL is src as an absolute https URL. The web client loads no http image (CSP), so an http one is asked
// for over https.
func httpsURL(base *webURL, src string) (string, bool) {
	joined, ok := base.join(strings.TrimSpace(src))
	if !ok {
		return "", false
	}
	if joined.scheme == "http" {
		joined.setHTTPS()
	}
	text := joined.String()
	return text, joined.scheme == "https" && len(text) <= maxURLBytes
}

func ptr(value string) *string { return &value }

func optional(value string, ok bool) *string {
	if !ok {
		return nil
	}
	return &value
}
