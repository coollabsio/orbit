package files

// A small client for S3-compatible object storage (AWS S3, Cloudflare R2, MinIO, MaxIO, ...): only the requests
// that attachment and backup storage need, signed with AWS Signature V4.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

const (
	// unsignedPayload is the payload hash for requests whose body is not hashed (allowed by S3 over HTTPS and by
	// S3-compatible servers).
	unsignedPayload = "UNSIGNED-PAYLOAD"
	pageSize        = "1000"
	// smallBodyBytes is the most of an error, probe or copy response that is read.
	smallBodyBytes = 64 * 1024
	// objectBodyBytes is the most of an object read with GetBytes (backup manifests).
	objectBodyBytes = 16 * 1024 * 1024
	// listBodyBytes is the most of one list page (1000 keys of up to 1 KiB each, with their XML).
	listBodyBytes = 8 * 1024 * 1024
	// smallRequestTimeout is the whole of a request without a file body, also when the server sends slowly.
	smallRequestTimeout = 60 * time.Second
	// quickRequestTimeout is a DELETE or HEAD. Callers such as reconcile can hold the database write lock while
	// they wait.
	quickRequestTimeout = 15 * time.Second
	// unknownObjectBytes is the size assumed for a download without a Content-Length: the largest single PUT S3
	// accepts.
	unknownObjectBytes = 5 * 1024 * 1024 * 1024
	// singleCopyBytes is the largest object that one copy request takes.
	singleCopyBytes = 5 * 1024 * 1024 * 1024
	// copyPartBytes is the size of one part of CopyLarge.
	copyPartBytes = 1024 * 1024 * 1024
	// errorBodyTimeout is for reading an error body of a file transfer.
	errorBodyTimeout = 10 * time.Second
	// readTimeout is reqwest's read_timeout: the longest wait for the next bytes of a response.
	readTimeout = 120 * time.Second
)

// S3Config is a bucket and the key prefix under which Orbit stores its objects.
type S3Config struct {
	// `https://s3.eu-central-1.amazonaws.com`, `https://<account>.r2.cloudflarestorage.com`, `http://minio:9000`.
	Endpoint string
	Region   string
	Bucket   string
	// Key prefix without leading or trailing `/`; empty for the bucket root.
	Prefix          string
	AccessKeyID     string
	SecretAccessKey string
	// `endpoint/bucket/key` URLs instead of `bucket.endpoint/key` (MinIO and most self-hosted servers).
	PathStyle bool
}

// String leaves out the secret.
func (c S3Config) String() string {
	return fmt.Sprintf("S3Config { endpoint: %q, region: %q, bucket: %q, prefix: %q, access_key_id: %q, path_style: %t, .. }",
		c.Endpoint, c.Region, c.Bucket, c.Prefix, c.AccessKeyID, c.PathStyle)
}

func (c S3Config) GoString() string { return c.String() }

// SameLocation reports whether both configs store their objects under the same keys: the same bucket and prefix
// on the same endpoint host. Two names for one server (`localhost` and `127.0.0.1`) are not found.
func (c S3Config) SameLocation(other S3Config) bool {
	return c.location() == other.location()
}

// Overlaps reports whether the two configs can address the same objects: the same bucket on the same endpoint
// host, and one prefix equal to or inside the other.
func (c S3Config) Overlaps(other S3Config) bool {
	inside := func(inner, outer string) bool {
		if outer == "" {
			return true
		}
		rest, found := strings.CutPrefix(inner, outer)
		return found && (rest == "" || strings.HasPrefix(rest, "/"))
	}
	left, right := c.location(), other.location()
	return left.server == right.server && left.bucket == right.bucket &&
		(inside(left.prefix, right.prefix) || inside(right.prefix, left.prefix))
}

type location struct{ server, bucket, prefix string }

// location is the endpoint's `host[:port]` (lowercase, without a default port), the bucket and the prefix.
func (c S3Config) location() location {
	endpoint := strings.TrimSpace(c.Endpoint)
	server := asciiLower(endpoint)
	if parsed, err := parseURL(endpoint); err == nil && parsed.host != "" {
		server = parsed.authority()
	}
	return location{server, strings.TrimSpace(c.Bucket), strings.Trim(c.Prefix, "/")}
}

// parsedURL is a parsed endpoint URL: a lowercase host (in brackets for IPv6) and no default port.
type parsedURL struct {
	scheme, host, port string
	ip                 netip.Addr
	url                *url.URL
}

func (p parsedURL) authority() string {
	if p.port == "" {
		return p.host
	}
	return p.host + ":" + p.port
}

var defaultPorts = map[string]string{"http": "80", "https": "443", "ws": "80", "wss": "443", "ftp": "21"}

func parseURL(raw string) (parsedURL, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return parsedURL{}, err
	}
	if parsed.Scheme == "" {
		return parsedURL{}, errors.New("relative URL without a base")
	}
	host := asciiLower(parsed.Hostname())
	var ip netip.Addr
	if address, err := netip.ParseAddr(host); err == nil {
		ip = address
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
	}
	port := parsed.Port()
	if defaultPorts[parsed.Scheme] == port {
		port = ""
	}
	if (parsed.Scheme == "http" || parsed.Scheme == "https") && host == "" {
		return parsedURL{}, errors.New("empty host")
	}
	return parsedURL{scheme: parsed.Scheme, host: host, port: port, ip: ip, url: parsed}, nil
}

// S3ErrorKind is the variant of an S3Error.
type S3ErrorKind int

const (
	S3ErrorConfig S3ErrorKind = iota
	S3ErrorRequest
	S3ErrorStatus
	S3ErrorIO
	S3ErrorResponse
	S3ErrorTimeout
)

// S3Error is an object storage failure. Background loops treat it as "retry on the next round"; find it with
// errors.As.
type S3Error struct {
	Kind S3ErrorKind
	// Config, Response: the detail.
	Detail string
	// Status: the HTTP status and the S3 error code and message.
	Status  int
	Code    string
	Message string
	// IO: the local file.
	Path string
	// Request, IO: the cause.
	Err error
	// Timeout: the limit that passed.
	Timeout time.Duration
}

func (e *S3Error) Error() string {
	switch e.Kind {
	case S3ErrorConfig:
		return "invalid object storage settings: " + e.Detail
	case S3ErrorRequest:
		return fmt.Sprintf("object storage request failed: %v", e.Err)
	case S3ErrorStatus:
		return fmt.Sprintf("object storage answered %d: %s %s", e.Status, e.Code, e.Message)
	case S3ErrorIO:
		return fmt.Sprintf("object storage file I/O failed at %s: %v", e.Path, e.Err)
	case S3ErrorResponse:
		return "object storage returned an invalid response: " + e.Detail
	default:
		return "object storage request timed out after " + rustDuration(e.Timeout)
	}
}

func (e *S3Error) Unwrap() error { return e.Err }

// rustDuration writes whole seconds as in the error texts of Orbit 0.5.1 (`60s`).
func rustDuration(d time.Duration) string {
	if d%time.Second == 0 {
		return strconv.FormatInt(int64(d/time.Second), 10) + "s"
	}
	return strconv.FormatFloat(d.Seconds(), 'f', -1, 64) + "s"
}

// Summary is a short cause for an API response: no endpoint or server text beyond the S3 error code. Log the full
// error.
func (e *S3Error) Summary() string {
	switch e.Kind {
	case S3ErrorConfig:
		return e.Detail
	case S3ErrorTimeout:
		return "the storage endpoint did not answer in time"
	case S3ErrorRequest:
		if isTimeout(e.Err) {
			return "the storage endpoint did not answer in time"
		}
		if isConnectError(e.Err) {
			return "the connection to the storage endpoint failed"
		}
		return "the request to the storage endpoint failed"
	case S3ErrorStatus:
		code := ""
		if e.Code != "" && len(e.Code) <= 64 && isASCIIAlphanumeric(e.Code) {
			code = " " + e.Code
		}
		return fmt.Sprintf("the S3 request was refused (%d%s)", e.Status, code)
	case S3ErrorIO:
		return "a local file could not be read or written"
	default:
		return "object storage returned an invalid response"
	}
}

// isConnectError: the connection to the endpoint could not be made (its name did not resolve, or nothing
// answered on its port), reqwest's is_connect.
func isConnectError(err error) bool {
	var opError *net.OpError
	return errors.As(err, &opError) && opError.Op == "dial"
}

// IsUnreachable reports whether err is an object storage request that could not connect to the bucket, so every
// other request to it fails too (BlobStoreError::is_unreachable). A loop over many files stops on it instead of
// trying each file.
func IsUnreachable(err error) bool {
	var s3Error *S3Error
	return errors.As(err, &s3Error) && s3Error.Kind == S3ErrorRequest && isConnectError(s3Error.Err)
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netError net.Error
	return errors.As(err, &netError) && netError.Timeout()
}

func isASCIIAlphanumeric(value string) bool {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

func configError(detail string) *S3Error   { return &S3Error{Kind: S3ErrorConfig, Detail: detail} }
func responseError(detail string) *S3Error { return &S3Error{Kind: S3ErrorResponse, Detail: detail} }
func requestError(err error) *S3Error      { return &S3Error{Kind: S3ErrorRequest, Err: err} }
func s3IOError(path string, err error) *S3Error {
	return &S3Error{Kind: S3ErrorIO, Path: path, Err: unwrapPathError(err)}
}

// S3Object is an object found by List. Key is relative to the configured prefix.
type S3Object struct {
	Key                string
	LastModifiedMillis int64
	Size               uint64
}

// S3Bucket is a client for one bucket. It is immutable and safe for concurrent use.
type S3Bucket struct {
	config S3Config
	scheme string
	// authority is `host[:port]` of the endpoint.
	authority string
	client    *http.Client
	// transfers has no wait limit for the response headers, for requests whose time depends on the size of a file:
	// a PUT or a server-side copy answers only at its end. Its requests are bounded by transferTimeout.
	transfers *http.Client
}

type target struct{ url, host, path string }

func NewS3Bucket(config S3Config) (*S3Bucket, error) { return buildBucket(config, false) }

// NewPublicS3Bucket is a bucket that a workspace member picked: only `https` on a public internet address, so the
// server cannot be made to reach its own network (SSRF).
func NewPublicS3Bucket(config S3Config) (*S3Bucket, error) { return buildBucket(config, true) }

func buildBucket(config S3Config, publicOnly bool) (*S3Bucket, error) {
	config.Prefix = strings.Trim(config.Prefix, "/")
	if strings.TrimSpace(config.Region) == "" {
		config.Region = "us-east-1"
	}
	endpoint, err := parseURL(strings.TrimSpace(config.Endpoint))
	if err != nil {
		return nil, configError("endpoint must be a URL")
	}
	if (endpoint.scheme != "http" && endpoint.scheme != "https") || endpoint.url.RawQuery != "" ||
		endpoint.url.ForceQuery || (endpoint.url.Path != "" && endpoint.url.Path != "/") ||
		endpoint.url.Opaque != "" || (endpoint.url.User != nil && endpoint.url.User.Username() != "") {
		return nil, configError("endpoint must be an http(s) URL without a path")
	}
	if endpoint.host == "" {
		return nil, configError("endpoint has no host")
	}
	if publicOnly {
		public := !endpoint.ip.IsValid() || isPublicIP(endpoint.ip)
		if endpoint.scheme != "https" || !public {
			return nil, configError("endpoint must be an https URL on the public internet")
		}
	}
	if config.Bucket == "" || strings.IndexFunc(config.Bucket, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.')
	}) >= 0 {
		return nil, configError("bucket must use lowercase letters, digits, '-' and '.'")
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	client := func(responseHeaderTimeout time.Duration) *http.Client {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.ResponseHeaderTimeout = responseHeaderTimeout
		transport.DialContext = dialer.DialContext
		if publicOnly {
			// A proxy from the environment would resolve the host itself, past the public-address filter.
			transport.Proxy = nil
			transport.DialContext = publicDialer(dialer)
		}
		return &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	return &S3Bucket{
		config:    config,
		scheme:    endpoint.scheme,
		authority: endpoint.authority(),
		client:    client(readTimeout),
		transfers: client(0),
	}, nil
}

func (b *S3Bucket) Config() S3Config { return b.config }

// Probe writes, reads back and deletes a small object: proves the endpoint, credentials and permissions work.
func (b *S3Bucket) Probe(ctx context.Context) error {
	key := ".orbit-probe/" + id.New().String()
	body := []byte("orbit storage check")
	if err := b.PutBytes(ctx, key, body); err != nil {
		return err
	}
	read, found, err := b.getCapped(ctx, key, smallBodyBytes)
	if err != nil {
		return err
	}
	if err := b.Delete(ctx, key); err != nil {
		return err
	}
	if !found || !bytes.Equal(read, body) {
		return responseError("the test object read back differently")
	}
	return nil
}

func (b *S3Bucket) PutBytes(ctx context.Context, key string, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, smallRequestTimeout)
	defer cancel()
	request := b.request(ctx, http.MethodPut, key, nil, nil, bytes.NewReader(body))
	request.ContentLength = int64(len(body))
	request.Header.Set("Content-Type", "application/octet-stream")
	response, err := b.send(request)
	if err != nil {
		return err
	}
	return closeSuccess(response)
}

// PutFile streams a local file into one object (a single PUT: S3 accepts up to 5 GiB).
func (b *S3Bucket) PutFile(ctx context.Context, key, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return s3IOError(path, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return s3IOError(path, err)
	}
	length := info.Size()
	ctx, cancel := context.WithTimeout(ctx, transferTimeout(uint64(length)))
	defer cancel()
	request := b.request(ctx, http.MethodPut, key, nil, nil, io.NopCloser(file))
	request.ContentLength = length
	if length == 0 {
		request.Body = http.NoBody
	}
	request.Header.Set("Content-Type", "application/octet-stream")
	response, err := b.sendTransfer(request)
	if err != nil {
		return err
	}
	return closeSuccess(response)
}

// Get is the object as a stream; false when it does not exist. A read waits at most two minutes for the next
// bytes.
func (b *S3Bucket) Get(ctx context.Context, key string) (io.ReadCloser, bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	request := b.request(ctx, http.MethodGet, key, nil, nil, nil)
	response, err := b.send(request)
	if err != nil {
		cancel()
		return nil, false, err
	}
	if response.StatusCode == http.StatusNotFound {
		response.Body.Close()
		cancel()
		return nil, false, nil
	}
	if err := expectSuccess(response); err != nil {
		cancel()
		return nil, false, err
	}
	return &idleTimeoutBody{body: response.Body, cancel: cancel, timer: time.AfterFunc(readTimeout, cancel)}, true, nil
}

// idleTimeoutBody ends the request when no bytes come for readTimeout.
type idleTimeoutBody struct {
	body   io.ReadCloser
	cancel context.CancelFunc
	timer  *time.Timer
}

func (r *idleTimeoutBody) Read(p []byte) (int, error) {
	count, err := r.body.Read(p)
	r.timer.Reset(readTimeout)
	if err != nil && err != io.EOF {
		err = requestError(err)
	}
	return count, err
}

func (r *idleTimeoutBody) Close() error {
	r.timer.Stop()
	err := r.body.Close()
	r.cancel()
	return err
}

// GetBytes is a small object (at most 16 MiB) read into memory; false when it does not exist.
func (b *S3Bucket) GetBytes(ctx context.Context, key string) ([]byte, bool, error) {
	return b.getCapped(ctx, key, objectBodyBytes)
}

func (b *S3Bucket) getCapped(ctx context.Context, key string, limit int) ([]byte, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, smallRequestTimeout)
	defer cancel()
	response, err := b.send(b.request(ctx, http.MethodGet, key, nil, nil, nil))
	if err != nil {
		return nil, false, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	if err := expectSuccess(response); err != nil {
		return nil, false, err
	}
	body, fits, err := readCapped(response, limit)
	if err != nil {
		return nil, false, err
	}
	if !fits {
		return nil, false, responseError(fmt.Sprintf("object %s is larger than %d bytes", key, limit))
	}
	return body, true, nil
}

// GetToFile downloads the object into path (created or truncated); false when the object does not exist.
func (b *S3Bucket) GetToFile(ctx context.Context, key, path string) (bool, error) {
	started := time.Now()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The request has a deadline until the headers come, the body one that its Content-Length sets.
	var timedOut atomic.Value
	deadline := func(limit time.Duration) *time.Timer {
		return time.AfterFunc(limit-time.Since(started), func() {
			timedOut.Store(limit)
			cancel()
		})
	}
	timeoutOr := func(err error) error {
		if limit, ok := timedOut.Load().(time.Duration); ok {
			return &S3Error{Kind: S3ErrorTimeout, Timeout: limit}
		}
		return err
	}
	timer := deadline(smallRequestTimeout)
	response, err := b.send(b.request(ctx, http.MethodGet, key, nil, nil, nil))
	timer.Stop()
	if err != nil {
		return false, timeoutOr(err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if err := expectSuccess(response); err != nil {
		return false, err
	}
	length := uint64(unknownObjectBytes)
	if response.ContentLength >= 0 {
		length = uint64(response.ContentLength)
	}
	timer = deadline(transferTimeout(length))
	defer timer.Stop()
	file, err := os.Create(path)
	if err != nil {
		return false, s3IOError(path, err)
	}
	defer file.Close()
	buffer := make([]byte, 64*1024)
	for {
		count, readErr := response.Body.Read(buffer)
		if count > 0 {
			if _, err := file.Write(buffer[:count]); err != nil {
				return false, s3IOError(path, err)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return false, timeoutOr(requestError(readErr))
		}
	}
	if err := file.Sync(); err != nil {
		return false, s3IOError(path, err)
	}
	if err := file.Close(); err != nil {
		return false, s3IOError(path, err)
	}
	return true, nil
}

// LastModified is the object's last-modified time in Unix milliseconds; false when it does not exist.
func (b *S3Bucket) LastModified(ctx context.Context, key string) (int64, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, quickRequestTimeout)
	defer cancel()
	response, err := b.send(b.request(ctx, http.MethodHead, key, nil, nil, nil))
	if err != nil {
		return 0, false, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return 0, false, nil
	}
	if err := expectSuccess(response); err != nil {
		return 0, false, err
	}
	value := response.Header.Get("Last-Modified")
	if value == "" {
		return 0, false, responseError("HEAD without Last-Modified")
	}
	modified, ok := parseRFC2822(value)
	if !ok {
		return 0, false, responseError("invalid Last-Modified " + value)
	}
	return modified.UnixMilli(), true, nil
}

func parseRFC2822(value string) (time.Time, bool) {
	for _, layout := range []string{time.RFC1123Z, time.RFC1123, "Mon, 2 Jan 2006 15:04:05 MST",
		"Mon, 2 Jan 2006 15:04:05 -0700", "2 Jan 2006 15:04:05 -0700"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

// Touch copies the object onto itself, which sets its last-modified time to now; false when it does not exist. The
// size (from a HEAD) sets the timeout and, above 5 GiB, makes it a multipart copy.
func (b *S3Bucket) Touch(ctx context.Context, key string) (bool, error) {
	return b.touchInParts(ctx, key, singleCopyBytes, copyPartBytes)
}

func (b *S3Bucket) touchInParts(ctx context.Context, key string, singleLimit, partSize uint64) (bool, error) {
	size, found, err := b.size(ctx, key)
	if err != nil || !found {
		return false, err
	}
	if size > singleLimit {
		err := b.copyLargeInParts(ctx, key, key, size, partSize)
		var s3Error *S3Error
		if errors.As(err, &s3Error) && s3Error.Kind == S3ErrorStatus && s3Error.Code == "NoSuchKey" {
			return false, nil
		}
		return err == nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, transferTimeout(size))
	defer cancel()
	source := "/" + b.config.Bucket + "/" + uriEncode(b.fullKey(key), false)
	request := b.request(ctx, http.MethodPut, key, nil,
		[][2]string{{"x-amz-copy-source", source}, {"x-amz-metadata-directive", "REPLACE"}}, nil)
	request.Header.Set("Content-Type", "application/octet-stream")
	request.ContentLength = 0
	request.Body = http.NoBody
	response, err := b.sendTransfer(request)
	if err != nil {
		return false, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if err := expectSuccess(response); err != nil {
		return false, err
	}
	body, err := readText(response, smallBodyBytes)
	if err != nil {
		return false, err
	}
	// S3 can report a failed copy with 200 and an <Error> body.
	if err := errorInOKBody(body); err != nil {
		if err.Code == "NoSuchKey" {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// size is the object's size from a HEAD (unknownObjectBytes without a Content-Length); false when it does not
// exist.
func (b *S3Bucket) size(ctx context.Context, key string) (uint64, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, quickRequestTimeout)
	defer cancel()
	response, err := b.send(b.request(ctx, http.MethodHead, key, nil, nil, nil))
	if err != nil {
		return 0, false, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return 0, false, nil
	}
	if err := expectSuccess(response); err != nil {
		return 0, false, err
	}
	size := uint64(unknownObjectBytes)
	if value, err := strconv.ParseUint(response.Header.Get("Content-Length"), 10, 64); err == nil {
		size = value
	} else if response.ContentLength >= 0 {
		size = uint64(response.ContentLength)
	}
	return size, true, nil
}

// GetRange is the bytes start..=endInclusive of the object as a stream; false when it does not exist. A range that
// starts past the end of the object is an S3Error with status 416. A read waits at most two minutes for the next
// bytes.
func (b *S3Bucket) GetRange(ctx context.Context, key string, start, endInclusive uint64) (io.ReadCloser, bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	request := b.request(ctx, http.MethodGet, key, nil,
		[][2]string{{"range", fmt.Sprintf("bytes=%d-%d", start, endInclusive)}}, nil)
	response, err := b.send(request)
	if err != nil {
		cancel()
		return nil, false, err
	}
	if response.StatusCode == http.StatusNotFound {
		response.Body.Close()
		cancel()
		return nil, false, nil
	}
	if err := expectSuccess(response); err != nil {
		cancel()
		return nil, false, err
	}
	if response.StatusCode != http.StatusPartialContent {
		// A server that ignores Range would send the whole object as if it were the range.
		response.Body.Close()
		cancel()
		return nil, false, responseError("the range request was not answered with 206")
	}
	return &idleTimeoutBody{body: response.Body, cancel: cancel, timer: time.AfterFunc(readTimeout, cancel)}, true, nil
}

// Multipart uploads. Every part but the last must be at least 5 MiB (S3's rule; the fake does not check it).

// CompletedPart is one uploaded part of a multipart upload: its number (from 1) and the ETag its upload returned.
type CompletedPart struct {
	Number uint32
	ETag   string
}

// CreateMultipart starts a multipart upload of key and returns its upload id.
func (b *S3Bucket) CreateMultipart(ctx context.Context, key string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, smallRequestTimeout)
	defer cancel()
	request := b.request(ctx, http.MethodPost, key, [][2]string{{"uploads", ""}},
		[][2]string{{"content-type", "application/octet-stream"}}, nil)
	request.ContentLength = 0
	request.Body = http.NoBody
	body, err := b.sendForText(request, b.send)
	if err != nil {
		return "", err
	}
	if err := errorInOKBody(body); err != nil {
		return "", err
	}
	uploadID, _ := xmlValue(body, "UploadId")
	if uploadID == "" {
		return "", responseError("multipart upload without an UploadId")
	}
	return uploadID, nil
}

// UploadPart uploads a whole local file as part partNumber (from 1) and returns the part's ETag.
func (b *S3Bucket) UploadPart(ctx context.Context, key, uploadID string, partNumber uint32, path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", s3IOError(path, err)
	}
	return b.UploadPartFromFileRange(ctx, key, uploadID, partNumber, path, 0, uint64(info.Size()))
}

// UploadPartFromFileRange uploads length bytes of a local file from offset as part partNumber (from 1) and returns
// the part's ETag. The bytes are streamed, not buffered.
func (b *S3Bucket) UploadPartFromFileRange(ctx context.Context, key, uploadID string, partNumber uint32, path string,
	offset, length uint64) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", s3IOError(path, err)
	}
	defer file.Close()
	if _, err := file.Seek(int64(min(offset, math.MaxInt64)), io.SeekStart); err != nil {
		return "", s3IOError(path, err)
	}
	if length > math.MaxInt64 {
		return "", responseError("part is too large")
	}
	ctx, cancel := context.WithTimeout(ctx, transferTimeout(length))
	defer cancel()
	request := b.request(ctx, http.MethodPut, key,
		[][2]string{{"partNumber", strconv.FormatUint(uint64(partNumber), 10)}, {"uploadId", uploadID}}, nil,
		io.NopCloser(io.LimitReader(file, int64(length))))
	request.ContentLength = int64(length)
	if length == 0 {
		request.Body = http.NoBody
	}
	response, err := b.sendTransfer(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if err := expectSuccess(response); err != nil {
		return "", err
	}
	etag := response.Header.Get("ETag")
	if etag == "" {
		return "", responseError("part upload without an ETag")
	}
	return etag, nil
}

// PutFileMultipart streams a local file into one object as a multipart upload in partSize parts (a single PUT is
// limited to 5 GiB). The upload is aborted when a part fails. An empty file is one PUT.
func (b *S3Bucket) PutFileMultipart(ctx context.Context, key, path string, partSize uint64) error {
	info, err := os.Stat(path)
	if err != nil {
		return s3IOError(path, err)
	}
	size := uint64(info.Size())
	if size == 0 {
		return b.PutBytes(ctx, key, nil)
	}
	partSize = max(partSize, 1)
	uploadID, err := b.CreateMultipart(ctx, key)
	if err != nil {
		return err
	}
	err = func() error {
		var parts []CompletedPart
		for start := uint64(0); start < size; {
			length := min(partSize, size-start)
			if len(parts) >= math.MaxUint32 {
				return responseError("too many parts")
			}
			number := uint32(len(parts) + 1)
			etag, err := b.UploadPartFromFileRange(ctx, key, uploadID, number, path, start, length)
			if err != nil {
				return err
			}
			parts = append(parts, CompletedPart{Number: number, ETag: etag})
			start += length
		}
		return b.CompleteMultipart(ctx, key, uploadID, parts, size)
	}()
	if err != nil {
		// The upload error is the one to report; a failed abort only leaves parts for the bucket's lifecycle rule.
		_ = b.AbortMultipart(context.WithoutCancel(ctx), key, uploadID)
	}
	return err
}

// UploadPartCopy copies the bytes start..=endInclusive of sourceKey (in this bucket) into part partNumber and
// returns the part's ETag.
func (b *S3Bucket) UploadPartCopy(ctx context.Context, key, uploadID string, partNumber uint32, sourceKey string,
	start, endInclusive uint64) (string, error) {
	length := uint64(0)
	if endInclusive >= start {
		length = endInclusive - start + 1
	}
	ctx, cancel := context.WithTimeout(ctx, transferTimeout(length))
	defer cancel()
	source := "/" + b.config.Bucket + "/" + uriEncode(b.fullKey(sourceKey), true)
	request := b.request(ctx, http.MethodPut, key,
		[][2]string{{"partNumber", strconv.FormatUint(uint64(partNumber), 10)}, {"uploadId", uploadID}},
		[][2]string{{"x-amz-copy-source", source},
			{"x-amz-copy-source-range", fmt.Sprintf("bytes=%d-%d", start, endInclusive)}}, nil)
	request.ContentLength = 0
	request.Body = http.NoBody
	body, err := b.sendForText(request, b.sendTransfer)
	if err != nil {
		return "", err
	}
	if err := errorInOKBody(body); err != nil {
		return "", err
	}
	etag, _ := xmlValue(body, "ETag")
	if etag == "" {
		return "", responseError("part copy without an ETag")
	}
	return etag, nil
}

// CompleteMultipart joins the uploaded parts (in ascending part order) into the object of size bytes. S3 takes
// longer to join a larger object, so the timeout grows with size as a transfer's does.
func (b *S3Bucket) CompleteMultipart(ctx context.Context, key, uploadID string, parts []CompletedPart, size uint64) error {
	var body strings.Builder
	body.WriteString("<CompleteMultipartUpload>")
	for _, part := range parts {
		fmt.Fprintf(&body, "<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>", part.Number, xmlEscape(part.ETag))
	}
	body.WriteString("</CompleteMultipartUpload>")
	ctx, cancel := context.WithTimeout(ctx, transferTimeout(size))
	defer cancel()
	request := b.request(ctx, http.MethodPost, key, [][2]string{{"uploadId", uploadID}},
		[][2]string{{"content-type", "application/xml"}}, strings.NewReader(body.String()))
	request.ContentLength = int64(body.Len())
	text, err := b.sendForText(request, b.sendTransfer)
	if err != nil {
		return err
	}
	// S3 can finish a slow join with 200 and report the failure in the body.
	if err := errorInOKBody(text); err != nil {
		return err
	}
	return nil
}

// AbortMultipart cancels a multipart upload and frees its parts. An upload that is already gone is not an error.
func (b *S3Bucket) AbortMultipart(ctx context.Context, key, uploadID string) error {
	ctx, cancel := context.WithTimeout(ctx, quickRequestTimeout)
	defer cancel()
	response, err := b.send(b.request(ctx, http.MethodDelete, key, [][2]string{{"uploadId", uploadID}}, nil, nil))
	if err != nil {
		return err
	}
	if response.StatusCode == http.StatusNotFound {
		response.Body.Close()
		return nil
	}
	return closeSuccess(response)
}

// Copy copies the object sourceKey of size bytes to destKey inside the bucket, on the server: one copy request up
// to 5 GiB, a multipart copy (CopyLarge) above.
func (b *S3Bucket) Copy(ctx context.Context, sourceKey, destKey string, size uint64) error {
	if size > singleCopyBytes {
		return b.CopyLarge(ctx, sourceKey, destKey, size)
	}
	ctx, cancel := context.WithTimeout(ctx, transferTimeout(size))
	defer cancel()
	source := "/" + b.config.Bucket + "/" + uriEncode(b.fullKey(sourceKey), true)
	request := b.request(ctx, http.MethodPut, destKey, nil, [][2]string{{"x-amz-copy-source", source}}, nil)
	request.ContentLength = 0
	request.Body = http.NoBody
	body, err := b.sendForText(request, b.sendTransfer)
	if err != nil {
		return err
	}
	// S3 can report a failed copy with 200 and an <Error> body.
	if err := errorInOKBody(body); err != nil {
		return err
	}
	return nil
}

// CopyLarge copies an object of size bytes inside the bucket as a multipart copy in 1 GiB parts (a single copy
// request is limited to 5 GiB).
func (b *S3Bucket) CopyLarge(ctx context.Context, sourceKey, destKey string, size uint64) error {
	return b.copyLargeInParts(ctx, sourceKey, destKey, size, copyPartBytes)
}

func (b *S3Bucket) copyLargeInParts(ctx context.Context, sourceKey, destKey string, size, partSize uint64) error {
	if size == 0 {
		return b.PutBytes(ctx, destKey, nil)
	}
	partSize = max(partSize, 1)
	uploadID, err := b.CreateMultipart(ctx, destKey)
	if err != nil {
		return err
	}
	err = func() error {
		var parts []CompletedPart
		for start := uint64(0); start < size; {
			end := min(saturatingAddUnsigned(start, partSize), size) - 1
			if len(parts) >= math.MaxUint32 {
				return responseError("too many parts")
			}
			number := uint32(len(parts) + 1)
			etag, err := b.UploadPartCopy(ctx, destKey, uploadID, number, sourceKey, start, end)
			if err != nil {
				return err
			}
			parts = append(parts, CompletedPart{Number: number, ETag: etag})
			start = end + 1
		}
		return b.CompleteMultipart(ctx, destKey, uploadID, parts, size)
	}()
	if err != nil {
		// The copy error is the one to report; a failed abort only leaves parts for the bucket's lifecycle rule.
		_ = b.AbortMultipart(context.WithoutCancel(ctx), destKey, uploadID)
	}
	return err
}

func saturatingAddUnsigned(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

// sendForText sends request with send, checks the status and reads the (small) body.
func (b *S3Bucket) sendForText(request *http.Request, send func(*http.Request) (*http.Response, error)) (string, error) {
	response, err := send(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if err := expectSuccess(response); err != nil {
		return "", err
	}
	return readText(response, smallBodyBytes)
}

// errorInOKBody: S3 can answer 200 with an `<Error>` body; that is a failure.
func errorInOKBody(body string) *S3Error {
	if !strings.Contains(body, "<Error>") {
		return nil
	}
	code, _ := xmlValue(body, "Code")
	message, _ := xmlValue(body, "Message")
	return &S3Error{Kind: S3ErrorStatus, Status: 200, Code: code, Message: message}
}

func xmlEscape(value string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(value)
}

// Delete deletes the object. A missing object is not an error.
func (b *S3Bucket) Delete(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, quickRequestTimeout)
	defer cancel()
	response, err := b.send(b.request(ctx, http.MethodDelete, key, nil, nil, nil))
	if err != nil {
		return err
	}
	if response.StatusCode == http.StatusNotFound {
		response.Body.Close()
		return nil
	}
	return closeSuccess(response)
}

// List is every object whose key starts with prefix, sorted by key.
func (b *S3Bucket) List(ctx context.Context, prefix string) ([]S3Object, error) {
	return b.listUpTo(ctx, prefix, -1)
}

// Any reports whether at least one object's key starts with prefix.
func (b *S3Bucket) Any(ctx context.Context, prefix string) (bool, error) {
	objects, err := b.listUpTo(ctx, prefix, 1)
	return len(objects) > 0, err
}

// listUpTo stops after limit objects (unsorted then); a negative limit lists all.
func (b *S3Bucket) listUpTo(ctx context.Context, prefix string, limit int) ([]S3Object, error) {
	fullPrefix := b.fullKey(prefix)
	strip := b.fullKey("")
	var objects []S3Object
	token := ""
	for {
		query := [][2]string{{"list-type", "2"}, {"max-keys", pageSize}, {"prefix", fullPrefix}}
		if token != "" {
			query = append(query, [2]string{"continuation-token", token})
		}
		body, err := b.listPage(ctx, query)
		if err != nil {
			return nil, err
		}
		for _, contents := range xmlElements(body, "Contents") {
			key, found := xmlValue(contents, "Key")
			if !found {
				return nil, responseError("listed object without a key")
			}
			value, _ := xmlValue(contents, "LastModified")
			lastModified, err := time.Parse(time.RFC3339Nano, value)
			if err != nil {
				return nil, responseError("invalid LastModified for " + key)
			}
			var size uint64
			if value, found := xmlValue(contents, "Size"); found {
				size, _ = strconv.ParseUint(value, 10, 64)
			}
			objects = append(objects, S3Object{
				Key:                strings.TrimPrefix(key, strip),
				LastModifiedMillis: lastModified.UnixMilli(),
				Size:               size,
			})
			if limit >= 0 && len(objects) >= limit {
				return objects, nil
			}
		}
		token = ""
		if truncated, _ := xmlValue(body, "IsTruncated"); truncated == "true" {
			next, found := xmlValue(body, "NextContinuationToken")
			if !found {
				return nil, responseError("truncated list without a continuation token")
			}
			token = next
		}
		if token == "" {
			sort.Slice(objects, func(i, j int) bool { return objects[i].Key < objects[j].Key })
			return objects, nil
		}
	}
}

func (b *S3Bucket) listPage(ctx context.Context, query [][2]string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, smallRequestTimeout)
	defer cancel()
	response, err := b.send(b.request(ctx, http.MethodGet, "", query, nil, nil))
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if err := expectSuccess(response); err != nil {
		return "", err
	}
	return readText(response, listBodyBytes)
}

func (b *S3Bucket) fullKey(key string) string {
	if b.config.Prefix == "" {
		return key
	}
	return b.config.Prefix + "/" + key
}

// target is the URL of key (an empty key addresses the bucket itself).
func (b *S3Bucket) target(key string) target {
	object := ""
	if key != "" {
		object = uriEncode(b.fullKey(key), true)
	}
	var host, path string
	if b.config.PathStyle {
		host = b.authority
		path = "/" + b.config.Bucket
		if object != "" {
			path += "/" + object
		}
	} else {
		host = b.config.Bucket + "." + b.authority
		path = "/" + object
	}
	return target{url: b.scheme + "://" + host + path, host: host, path: path}
}

func (b *S3Bucket) request(ctx context.Context, method, key string, query, headers [][2]string, body io.Reader) *http.Request {
	target := b.target(key)
	encoded := make([][2]string, 0, len(query))
	for _, pair := range query {
		encoded = append(encoded, [2]string{uriEncode(pair[0], false), uriEncode(pair[1], false)})
	}
	sort.Slice(encoded, func(i, j int) bool {
		if encoded[i][0] != encoded[j][0] {
			return encoded[i][0] < encoded[j][0]
		}
		return encoded[i][1] < encoded[j][1]
	})
	parts := make([]string, 0, len(encoded))
	for _, pair := range encoded {
		parts = append(parts, pair[0]+"="+pair[1])
	}
	queryString := strings.Join(parts, "&")
	address := target.url
	if queryString != "" {
		address += "?" + queryString
	}
	signed := append(append([][2]string{}, headers...), [2]string{"host", target.host})
	authorization := SigV4Authorization("s3", b.config.Region,
		SigV4Credentials{AccessKeyID: b.config.AccessKeyID, SecretAccessKey: b.config.SecretAccessKey},
		SigV4Request{Method: method, Path: target.path, Query: queryString, PayloadHash: unsignedPayload, Now: time.Now()},
		&signed)
	request, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		// The URL is built from a checked endpoint and encoded parts.
		panic(err)
	}
	for _, header := range signed {
		if header[0] != "host" {
			request.Header.Set(header[0], header[1])
		}
	}
	request.Header.Set("Authorization", authorization)
	return request
}

func (b *S3Bucket) send(request *http.Request) (*http.Response, error) {
	response, err := b.client.Do(request)
	if err != nil {
		return nil, requestError(err)
	}
	return response, nil
}

// sendTransfer sends a request for the bytes of a file; its context holds the deadline (transferTimeout).
func (b *S3Bucket) sendTransfer(request *http.Request) (*http.Response, error) {
	response, err := b.transfers.Do(request)
	if err != nil {
		return nil, requestError(err)
	}
	return response, nil
}

// transferTimeout is the whole of a file transfer: 60 s plus 1 s per MiB.
func transferTimeout(size uint64) time.Duration {
	return time.Duration(60+(size+1024*1024-1)/(1024*1024)) * time.Second
}

func closeSuccess(response *http.Response) error {
	defer response.Body.Close()
	return expectSuccess(response)
}

func expectSuccess(response *http.Response) error {
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return nil
	}
	// The start of the body is enough for its code and message; a file transfer has no request timeout, so the
	// read has its own.
	type result struct {
		body []byte
		fits bool
		err  error
	}
	read := make(chan result, 1)
	go func() {
		body, fits, err := readCapped(response, smallBodyBytes)
		read <- result{body, fits, err}
	}()
	text := ""
	select {
	case got := <-read:
		if got.err == nil && got.fits {
			text = strings.ToValidUTF8(string(got.body), "�")
		}
	case <-time.After(errorBodyTimeout):
		response.Body.Close()
	}
	code, _ := xmlValue(text, "Code")
	message, _ := xmlValue(text, "Message")
	return &S3Error{Kind: S3ErrorStatus, Status: response.StatusCode, Code: code, Message: message}
}

// readCapped is the body; false when it is longer than limit (the rest is not read).
func readCapped(response *http.Response, limit int) ([]byte, bool, error) {
	if response.ContentLength > int64(limit) {
		return nil, false, nil
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(limit)+1))
	if err != nil {
		return nil, false, requestError(err)
	}
	if len(body) > limit {
		return nil, false, nil
	}
	return body, true, nil
}

func readText(response *http.Response, limit int) (string, error) {
	body, fits, err := readCapped(response, limit)
	if err != nil {
		return "", err
	}
	if !fits {
		return "", responseError(fmt.Sprintf("response is larger than %d bytes", limit))
	}
	if !utf8.Valid(body) {
		return "", responseError("response is not UTF-8")
	}
	return string(body), nil
}

// SigV4Credentials is the access key that signs an AWS request.
type SigV4Credentials struct {
	AccessKeyID     string
	SecretAccessKey string
}

// SigV4Request is what SigV4Authorization signs besides the headers.
type SigV4Request struct {
	Method string
	// Path is the URI-encoded path.
	Path string
	// Query is already encoded and sorted; empty for none.
	Query string
	// PayloadHash is the lower-case hex SHA-256 of the body (or `UNSIGNED-PAYLOAD` where the service allows it).
	PayloadHash string
	Now         time.Time
}

// SigV4Authorization is AWS Signature V4 for service (`s3`, `ses`, …) in region. It adds `x-amz-date` and
// `x-amz-content-sha256` to headers (which must contain `host`, exactly as the request sends it), lower-cases and
// sorts them, and returns the `Authorization` value. Every header in headers is signed, so the request must send
// each of them unchanged.
func SigV4Authorization(service, region string, credentials SigV4Credentials, request SigV4Request, headers *[][2]string) string {
	now := request.Now.UTC()
	amzDate := now.Format("20060102T150405Z")
	date := now.Format("20060102")
	list := append(*headers, [2]string{"x-amz-date", amzDate}, [2]string{"x-amz-content-sha256", request.PayloadHash})
	for i := range list {
		list[i][0] = asciiLower(list[i][0])
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i][0] != list[j][0] {
			return list[i][0] < list[j][0]
		}
		return list[i][1] < list[j][1]
	})
	*headers = list
	var canonicalHeaders strings.Builder
	names := make([]string, 0, len(list))
	for _, header := range list {
		canonicalHeaders.WriteString(header[0] + ":" + strings.TrimSpace(header[1]) + "\n")
		names = append(names, header[0])
	}
	signedHeaders := strings.Join(names, ";")
	canonicalRequest := strings.Join([]string{request.Method, request.Path, request.Query,
		canonicalHeaders.String(), signedHeaders, request.PayloadHash}, "\n")
	scope := date + "/" + region + "/" + service + "/aws4_request"
	hashed := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(hashed[:])
	signingKey := hmacSHA256([]byte("AWS4"+credentials.SecretAccessKey), []byte(date))
	for _, part := range []string{region, service, "aws4_request"} {
		signingKey = hmacSHA256(signingKey, []byte(part))
	}
	signature := hex.EncodeToString(hmacSHA256(signingKey, []byte(stringToSign)))
	return fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		credentials.AccessKeyID, scope, signedHeaders, signature)
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

// uriEncode is S3's URI encoding: every byte except `A-Z a-z 0-9 - _ . ~` (and `/` in paths) as `%XX`.
func uriEncode(value string, keepSlash bool) string {
	var encoded strings.Builder
	encoded.Grow(len(value))
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '-' || c == '_' || c == '.' || c == '~' || (keepSlash && c == '/') {
			encoded.WriteByte(c)
		} else {
			fmt.Fprintf(&encoded, "%%%02X", c)
		}
	}
	return encoded.String()
}

// xmlElements is the inner text of every `<name>…</name>` element (S3 responses have no attributes on these
// elements).
func xmlElements(xml, name string) []string {
	open, close := "<"+name+">", "</"+name+">"
	var elements []string
	rest := xml
	for {
		start := strings.Index(rest, open)
		if start < 0 {
			return elements
		}
		after := rest[start+len(open):]
		end := strings.Index(after, close)
		if end < 0 {
			return elements
		}
		elements = append(elements, after[:end])
		rest = after[end+len(close):]
	}
}

func xmlValue(xml, name string) (string, bool) {
	elements := xmlElements(xml, name)
	if len(elements) == 0 {
		return "", false
	}
	return unescapeXML(elements[0]), true
}

// unescapeXML replaces the entities with `&amp;` last, so `&amp;lt;` becomes `&lt;`.
func unescapeXML(text string) string {
	for _, pair := range [][2]string{{"&lt;", "<"}, {"&gt;", ">"}, {"&quot;", "\""}, {"&apos;", "'"}, {"&#39;", "'"}, {"&amp;", "&"}} {
		text = strings.ReplaceAll(text, pair[0], pair[1])
	}
	return text
}
