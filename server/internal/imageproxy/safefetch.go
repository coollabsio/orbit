package imageproxy

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/files"
)

// Fetching is the rules of one SafeFetch.Get.
type Fetching uint8

const (
	// FetchingImage is a mail image: http or https, redirects followed (each hop checked).
	FetchingImage Fetching = iota
	// FetchingProvider is a provider API, download or certificate: https only, and a redirect is an error (the
	// provider's own URLs do not redirect, so a redirect can only lead somewhere else).
	FetchingProvider
)

// SafeFetch is an HTTP client for URLs that others pick (mail images, provider downloads): the rules of the
// package doc, with a size cap and a time limit for each fetch.
type SafeFetch struct {
	client *http.Client
	// mu guards limit and slots. slots is replaced by a new one when the limit changes: fetches in progress end
	// on the old one.
	mu        sync.Mutex
	limit     int
	slots     chan struct{}
	testHosts map[string]netip.AddrPort
}

// NewSafeFetch is SafeFetch::new.
func NewSafeFetch() *SafeFetch { return build(nil) }

// SafeFetchWithTestHosts is for tests only: each host name in hosts resolves to its address ("127.0.0.1:port")
// without the public address check, over plain HTTP (a local test server); every other target is checked as
// usual. The test address is dialled as it is, whatever port the URL names.
func SafeFetchWithTestHosts(hosts map[string]string) *SafeFetch {
	parsed := make(map[string]netip.AddrPort, len(hosts))
	for host, address := range hosts {
		parsed[strings.ToLower(host)] = netip.MustParseAddrPort(address)
	}
	return build(parsed)
}

func build(testHosts map[string]netip.AddrPort) *SafeFetch {
	f := &SafeFetch{limit: int(DefaultFetches), slots: make(chan struct{}, DefaultFetches), testHosts: testHosts}
	f.client = &http.Client{
		Transport: &http.Transport{
			Proxy:               nil, // no proxy from the environment: it would resolve the host itself
			DialContext:         f.dial,
			ForceAttemptHTTP2:   true,
			DisableCompression:  true, // reqwest is built without gzip
			TLSHandshakeTimeout: FetchTimeout,
			IdleConnTimeout:     90 * time.Second,
		},
		// no Referer, no cookie jar; each redirect is checked and followed in follow
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return f
}

// Get GETs raw (and, for an image, its redirects, each checked), and returns at most maxBytes of a successful
// body within timeout. bearer (nil: none) is sent only to the first host. Errors are FetchError values.
func (f *SafeFetch) Get(ctx context.Context, raw string, maxBytes int, accept string, bearer *string,
	timeout time.Duration, rules Fetching) ([]byte, error) {
	target, err := target(raw, rules == FetchingProvider)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	slots := f.slots
	f.mu.Unlock()
	// The wait for a free fetch counts in timeout: a request never waits without end.
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return nil, contextError(ctx)
	}
	defer func() { <-slots }()
	return f.follow(ctx, target, maxBytes, accept, bearer, rules)
}

func (f *SafeFetch) follow(ctx context.Context, target *url.URL, maxBytes int, accept string, bearer *string,
	rules Fetching) ([]byte, error) {
	firstHost := strings.ToLower(target.Hostname())
	for hop := 0; hop <= MaxRedirects; hop++ {
		requestURL := *target
		if _, test := f.testHosts[strings.ToLower(requestURL.Hostname())]; test {
			requestURL.Scheme = "http"
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL.String(), nil)
		if err != nil {
			return nil, ErrRefused
		}
		request.Header.Set("User-Agent", userAgent)
		request.Header.Set("Accept", accept)
		if bearer != nil && strings.ToLower(target.Hostname()) == firstHost {
			request.Header.Set("Authorization", "Bearer "+*bearer)
		}
		response, err := f.client.Do(request)
		if err != nil {
			return nil, fetchError(ctx, err)
		}
		status := response.StatusCode
		if status >= 300 && status < 400 && rules == FetchingImage {
			response.Body.Close()
			if hop == MaxRedirects {
				return nil, ErrTooManyRedirects
			}
			location, ok := headerText(response.Header, "Location")
			if !ok {
				return nil, statusError(status)
			}
			next, err := target.Parse(location)
			if err != nil {
				return nil, ErrRefused
			}
			if target, err = targetURL(next, false); err != nil {
				return nil, err
			}
			continue
		}
		if status < 200 || status >= 300 {
			response.Body.Close()
			return nil, statusError(status)
		}
		return readBody(ctx, response, maxBytes)
	}
	return nil, ErrTooManyRedirects
}

// headerText is HeaderValue::to_str of the first value: missing, or with a byte that is not visible ASCII (or a
// tab), is not ok.
func headerText(header http.Header, name string) (string, bool) {
	values := header.Values(name)
	if len(values) == 0 {
		return "", false
	}
	for i := 0; i < len(values[0]); i++ {
		if c := values[0][i]; c != '\t' && (c < 0x20 || c > 0x7e) {
			return "", false
		}
	}
	return values[0], true
}

// target is raw as a URL that may be fetched; a host name is checked when it resolves.
func target(raw string, httpsOnly bool) (*url.URL, error) {
	if len(raw) > maxURLBytes {
		return nil, ErrRefused
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, ErrRefused
	}
	return targetURL(parsed, httpsOnly)
}

func targetURL(parsed *url.URL, httpsOnly bool) (*url.URL, error) {
	u := *parsed
	u.Fragment, u.RawFragment = "", ""
	u.Scheme = strings.ToLower(u.Scheme)
	allowed := u.Scheme == "https" || u.Scheme == "http" && !httpsOnly
	if !allowed || u.Opaque != "" || u.User != nil && (u.User.Username() != "" || hasPassword(u.User)) {
		return nil, ErrRefused
	}
	host := u.Hostname()
	if host == "" {
		return nil, ErrRefused
	}
	if strings.HasPrefix(u.Host, "[") {
		ip, err := netip.ParseAddr(host)
		if err != nil || ip.Zone() != "" || !files.IsPublicIP(ip) {
			return nil, ErrRefused
		}
		return &u, nil
	}
	// The URL standard reads a host that ends in a number as an IPv4 address (2130706433, 0x7f.1, 127.1).
	if endsInNumber(host) {
		ip, ok := parseIPv4(host)
		if !ok || !files.IsPublicIP(ip) {
			return nil, ErrRefused
		}
		u.Host = ip.String()
		if port := u.Port(); port != "" {
			u.Host += ":" + port
		}
	}
	return &u, nil
}

func hasPassword(user *url.Userinfo) bool {
	_, set := user.Password()
	return set
}

// endsInNumber is the URL standard's "ends in a number" check of a host.
func endsInNumber(host string) bool {
	parts := strings.Split(host, ".")
	if parts[len(parts)-1] == "" {
		if len(parts) == 1 {
			return false
		}
		parts = parts[:len(parts)-1]
	}
	last := parts[len(parts)-1]
	if last != "" && strings.Trim(last, "0123456789") == "" {
		return true
	}
	_, ok := ipv4Number(last)
	return ok
}

// parseIPv4 is the URL standard's IPv4 parser (decimal, 0x hex and 0 octal parts; one to four parts).
func parseIPv4(host string) (netip.Addr, bool) {
	parts := strings.Split(host, ".")
	if parts[len(parts)-1] == "" && len(parts) > 1 {
		parts = parts[:len(parts)-1]
	}
	if len(parts) > 4 {
		return netip.Addr{}, false
	}
	numbers := make([]uint64, len(parts))
	for i, part := range parts {
		n, ok := ipv4Number(part)
		if !ok {
			return netip.Addr{}, false
		}
		numbers[i] = n
	}
	for _, n := range numbers[:len(numbers)-1] {
		if n > 255 {
			return netip.Addr{}, false
		}
	}
	last := numbers[len(numbers)-1]
	if last >= uint64(math.Pow(256, float64(5-len(numbers)))) {
		return netip.Addr{}, false
	}
	value := last
	for i, n := range numbers[:len(numbers)-1] {
		value += n << (8 * (3 - i))
	}
	return netip.AddrFrom4([4]byte{byte(value >> 24), byte(value >> 16), byte(value >> 8), byte(value)}), true
}

func ipv4Number(part string) (uint64, bool) {
	if part == "" {
		return 0, false
	}
	base := 10
	switch {
	case len(part) >= 2 && (part[:2] == "0x" || part[:2] == "0X"):
		part, base = part[2:], 16
		if part == "" {
			return 0, true
		}
	case len(part) >= 2 && part[0] == '0':
		part, base = part[1:], 8
	}
	n, err := strconv.ParseUint(part, base, 64)
	if err != nil || strings.ContainsAny(part, "+-_") {
		return 0, false
	}
	return n, true
}

func readBody(ctx context.Context, response *http.Response, maxBytes int) ([]byte, error) {
	defer response.Body.Close()
	if response.ContentLength > int64(maxBytes) {
		return nil, ErrTooLarge
	}
	bytes, err := io.ReadAll(io.LimitReader(response.Body, int64(maxBytes)+1))
	if err != nil {
		return nil, fetchError(ctx, err)
	}
	if len(bytes) > maxBytes {
		return nil, ErrTooLarge
	}
	return bytes, nil
}

// errRefusedAddress is a refusal of the checked resolver, found again in the error chain of the client.
var errRefusedAddress = errors.New("the host has an address that is not public")

func fetchError(ctx context.Context, err error) error {
	if errors.Is(err, errRefusedAddress) {
		return ErrRefused
	}
	if ctx.Err() != nil {
		return contextError(ctx)
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return fetchFailed("timed out")
	}
	// the URL can be a presigned download link: keep it out of the error text (it is logged and shown on the
	// provider in settings)
	var urlError *url.Error
	if errors.As(err, &urlError) {
		return fetchFailed(urlError.Err.Error())
	}
	return fetchFailed(err.Error())
}

// contextError is the error of a fetch whose context ended: the time limit, or the caller gave up.
func contextError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fetchFailed("timed out")
	}
	return fetchFailed(ctx.Err().Error())
}

// dial is the checked resolver (CheckedResolver) and the connect: a host name is refused when any of its
// addresses is not public, and only the addresses it returned are dialled.
func (f *SafeFetch) dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: connectTimeout}
	if test, ok := f.testHosts[strings.ToLower(host)]; ok {
		return dialer.DialContext(ctx, network, test.String())
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	if len(addresses) == 0 {
		return nil, errRefusedAddress
	}
	for _, ip := range addresses {
		if !files.IsPublicIP(ip) {
			return nil, errRefusedAddress
		}
	}
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	var last error
	for _, ip := range addresses {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		last = err
	}
	return nil, last
}
