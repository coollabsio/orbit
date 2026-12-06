// Package imageproxy is the image proxy of mail (spec §7 Content, §10): after Load images, remote images
// in a mail (and outside images in chat and docs) load through Orbit, so the sender sees Orbit's address instead
// of the reader's, and gets no cookie and no Referer.
//
// The sender picks the URL, so the fetch must not reach the server's own network (SSRF):
//
//   - only http(s) URLs without credentials; an IP address in the URL is checked directly (files.IsPublicIP: no
//     private, loopback, link-local, CGNAT, multicast, unspecified, broadcast, documentation or metadata
//     address, also as IPv4-mapped IPv6 or ULA fc00::/7);
//   - a host name is resolved by the checked resolver (SafeFetch.dial), which refuses the name when any of its
//     addresses is not public. The client connects to exactly the addresses it returns, so there is no second
//     lookup a DNS rebind could change;
//   - the client follows no redirect: for an image, SafeFetch.Get follows up to MaxRedirects itself and checks
//     each hop the same way; a provider fetch follows none (FetchingProvider);
//   - no proxy from the environment, no cookie jar, no Referer;
//   - FetchTimeout for the wait for a free fetch and all hops together; a user's content images
//     (ImageProxy.FetchFor) take at most MaxUserFetches of the shared fetches, so one user cannot hold them all;
//   - the body is read in chunks and dropped past MaxImageBytes, and the bytes must sniff as PNG, JPEG, GIF, WebP
//     or AVIF (never SVG).
package imageproxy

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

const (
	// MaxImageBytes is the largest image the proxy passes on.
	MaxImageBytes = 5 * 1024 * 1024
	// MaxRedirects is the number of redirects followed for one image.
	MaxRedirects = 3
	// FetchTimeout is the time for one image, every hop included.
	FetchTimeout   = 10 * time.Second
	connectTimeout = 5 * time.Second
	maxURLBytes    = 4096
	// DefaultFetches is the number of fetches at once on this server until SetMaxFetches (Admin → Limits); more
	// wait.
	DefaultFetches uint32 = 32
	// MaxFetchesLimit is the highest limit that Admin or ORBIT_IMAGE_PROXY_FETCHES can set.
	MaxFetchesLimit uint32 = 256
	// MaxUserFetches is the number of fetches at once for one user's content images; more wait (about what a
	// browser sends to one host).
	MaxUserFetches = 6
	userAgent      = "Mozilla/5.0 (compatible; OrbitImageProxy/1.0)"
	imageAccept    = "image/avif,image/webp,image/png,image/jpeg,image/gif"
)

// ErrorKind is the variant of an ImageProxyError or a FetchError.
type ErrorKind uint8

const (
	// Refused: not an allowed URL, or a target that is not public (also after a redirect).
	Refused ErrorKind = iota
	TooManyRedirects
	// Status: the host answered a status that is not a success (Status field).
	Status
	TooLarge
	// NotImage: the body is not one of the allowed image types (ImageProxyError only).
	NotImage
	// Fetch: the fetch failed (Text field).
	Fetch
)

// ImageProxyError is why ImageProxy.Fetch failed. It is comparable: errors.Is(err, ErrImageRefused) works.
type ImageProxyError struct {
	Kind   ErrorKind
	Status uint16
	Text   string
}

// The ImageProxyError values without data.
var (
	ErrImageRefused          = ImageProxyError{Kind: Refused}
	ErrImageTooManyRedirects = ImageProxyError{Kind: TooManyRedirects}
	ErrImageTooLarge         = ImageProxyError{Kind: TooLarge}
	ErrNotImage              = ImageProxyError{Kind: NotImage}
)

func (e ImageProxyError) Error() string {
	switch e.Kind {
	case Refused:
		return "the image URL names a target that is not public"
	case TooManyRedirects:
		return fmt.Sprintf("the image redirects more than %d times", MaxRedirects)
	case Status:
		return fmt.Sprintf("the image host answered %d", e.Status)
	case TooLarge:
		return fmt.Sprintf("the image is larger than %d bytes", MaxImageBytes)
	case NotImage:
		return "the response is not an allowed image"
	}
	return "the image could not be fetched: " + e.Text
}

// FetchError is why SafeFetch.Get failed. It is comparable: errors.Is(err, ErrRefused) works.
type FetchError struct {
	Kind   ErrorKind
	Status uint16
	Text   string
}

// The FetchError values without data.
var (
	ErrRefused          = FetchError{Kind: Refused}
	ErrTooManyRedirects = FetchError{Kind: TooManyRedirects}
	ErrTooLarge         = FetchError{Kind: TooLarge}
)

func statusError(status int) FetchError { return FetchError{Kind: Status, Status: uint16(status)} }

func fetchFailed(text string) FetchError { return FetchError{Kind: Fetch, Text: text} }

func (e FetchError) Error() string {
	switch e.Kind {
	case Refused:
		return "the URL names a target that is not public"
	case TooManyRedirects:
		return fmt.Sprintf("more than %d redirects", MaxRedirects)
	case Status:
		return fmt.Sprintf("the host answered %d", e.Status)
	case TooLarge:
		return "the response is over the size limit"
	}
	return "the fetch failed: " + e.Text
}

// imageError is From<FetchError> for ImageProxyError.
func imageError(err error) error {
	var fetch FetchError
	if errors.As(err, &fetch) {
		return ImageProxyError{Kind: fetch.Kind, Status: fetch.Status, Text: fetch.Text}
	}
	return ImageProxyError{Kind: Fetch, Text: err.Error()}
}

// ProxiedImage is a fetched image.
type ProxiedImage struct {
	// ContentType is the type sniffed from the bytes.
	ContentType string
	Bytes       []byte
}

// ImageProxy fetches the remote images of a mail with a SafeFetch and sniffs them.
type ImageProxy struct {
	fetch *SafeFetch
	users userTurns
}

// New is ImageProxy::new.
func New() *ImageProxy { return &ImageProxy{fetch: NewSafeFetch(), users: newUserTurns()} }

// WithTestHosts is for tests only: see SafeFetchWithTestHosts.
func WithTestHosts(hosts map[string]string) *ImageProxy {
	return &ImageProxy{fetch: SafeFetchWithTestHosts(hosts), users: newUserTurns()}
}

// SetMaxFetches lets limit fetches of this proxy run at once (Admin → Limits, ORBIT_IMAGE_PROXY_FETCHES). Fetches
// in progress or waiting keep the old limit until they end.
func (p *ImageProxy) SetMaxFetches(limit int) {
	p.fetch.mu.Lock()
	defer p.fetch.mu.Unlock()
	if p.fetch.limit != limit {
		p.fetch.limit, p.fetch.slots = limit, make(chan struct{}, limit)
	}
}

// FetchFor fetches the image at raw for user, with at most MaxUserFetches of their fetches at once. The wait for
// a turn counts in FetchTimeout.
func (p *ImageProxy) FetchFor(ctx context.Context, user id.ID, raw string) (ProxiedImage, error) {
	ctx, cancel := context.WithTimeout(ctx, FetchTimeout)
	defer cancel()
	release, err := p.users.wait(ctx, user)
	if err != nil {
		return ProxiedImage{}, imageError(contextError(ctx))
	}
	defer release()
	return p.Fetch(ctx, raw)
}

// Fetch fetches the image at raw (see the package doc for the rules).
func (p *ImageProxy) Fetch(ctx context.Context, raw string) (ProxiedImage, error) {
	bytes, err := p.fetch.Get(ctx, raw, MaxImageBytes, imageAccept, nil, FetchTimeout, FetchingImage)
	if err != nil {
		return ProxiedImage{}, imageError(err)
	}
	contentType, ok := mail.SniffImage(bytes)
	if !ok {
		return ProxiedImage{}, ErrNotImage
	}
	return ProxiedImage{ContentType: contentType, Bytes: bytes}, nil
}

// userTurns is the fetches each user has in progress or waits for. A user's entry goes when nobody has a turn or
// waits for one (when only the map holds the gate).
type userTurns struct {
	mu    sync.Mutex
	users map[id.ID]*userGate
}

type userGate struct {
	slots chan struct{}
	// refs counts the turns held and waited for.
	refs int
}

func newUserTurns() userTurns { return userTurns{users: map[id.ID]*userGate{}} }

// wait takes one of user's MaxUserFetches turns; release frees it.
func (t *userTurns) wait(ctx context.Context, user id.ID) (release func(), err error) {
	t.mu.Lock()
	gate := t.users[user]
	if gate == nil {
		gate = &userGate{slots: make(chan struct{}, MaxUserFetches)}
		t.users[user] = gate
	}
	gate.refs++
	t.mu.Unlock()
	leave := func() {
		t.mu.Lock()
		gate.refs--
		if gate.refs == 0 && t.users[user] == gate {
			delete(t.users, user)
		}
		t.mu.Unlock()
	}
	select {
	case gate.slots <- struct{}{}:
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
	return func() {
		<-gate.slots
		leave()
	}, nil
}
