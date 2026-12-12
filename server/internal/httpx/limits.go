package httpx

import (
	"net/http"
	"strings"
	"time"
	"unicode"
)

// Limits are the request limits applied before handlers run.
type Limits struct {
	// The largest multipart/form-data body: file uploads. The upload routes check their own limits too.
	MaxBodyBytes int64
	// One upload route that may go above MaxBodyBytes (a whole-workspace archive import).
	LargeUpload *LargeUpload
	// Raw resumable-upload chunks (tus PATCH) may go above MaxOtherBodyBytes.
	RawUpload *RawUpload
	// The largest body of any other request (JSON, forms, webhooks). MaxBodyBytes caps it too.
	MaxOtherBodyBytes int64
	MaxURIBytes       int
	MaxHeaderCount    int
	MaxHeaderBytes    int
	// How long a normal request may take until its response starts; 0 is no timeout. See requestTimeout.
	RequestTimeout time.Duration
}

// LargeUpload lets a multipart request whose path ends with PathSuffix send up to MaxBytes.
type LargeUpload struct {
	PathSuffix string
	MaxBytes   int64
}

// RawUpload lets a request to a path containing PathMarker with a raw `application/offset+octet-stream` body (a
// tus chunk) send up to MaxBytes, with no request timeout.
type RawUpload struct {
	PathMarker string
	MaxBytes   int64
}

// DefaultLimits are the request limits of a server without its own settings.
func DefaultLimits() Limits {
	return Limits{
		MaxBodyBytes:      1024 * 1024,
		MaxOtherBodyBytes: 2 * 1024 * 1024,
		MaxURIBytes:       8 * 1024,
		MaxHeaderCount:    100,
		MaxHeaderBytes:    32 * 1024,
		RequestTimeout:    60 * time.Second,
	}
}

// bodyLimit is the body limit of r: only uploads (multipart) may use the large one.
func (l Limits) bodyLimit(r *http.Request, path string) int64 {
	if l.isRawUpload(r, path) {
		return l.RawUpload.MaxBytes
	}
	contentType, ok := headerStr(r.Header, "Content-Type")
	multipart := ok && strings.HasPrefix(strings.ToLower(strings.TrimLeftFunc(contentType, unicode.IsSpace)),
		"multipart/form-data")
	if !multipart {
		return min(l.MaxOtherBodyBytes, l.MaxBodyBytes)
	}
	if l.LargeUpload != nil && strings.HasSuffix(path, l.LargeUpload.PathSuffix) {
		return max(l.LargeUpload.MaxBytes, l.MaxBodyBytes)
	}
	return l.MaxBodyBytes
}

// requestTimeout is the timeout of r, 0 for none: WebSockets, uploads, downloads (files and Drive folder ZIPs) and
// exports (which can take long by design), and the admin routes (backups, storage moves, image compression) have
// none.
func (l Limits) requestTimeout(r *http.Request, path string) time.Duration {
	contentType, ok := headerStr(r.Header, "Content-Type")
	multipart := ok && strings.HasPrefix(strings.ToLower(contentType), "multipart/")
	long := len(r.Header.Values("Upgrade")) > 0 ||
		r.Method == http.MethodConnect ||
		multipart ||
		l.isRawUpload(r, path) ||
		strings.HasPrefix(path, "/api/v1/admin/") ||
		strings.HasSuffix(path, "/download") ||
		isDriveZip(r, path) ||
		strings.HasSuffix(path, "/export")
	if long {
		return 0
	}
	return l.RequestTimeout
}

// isRawUpload is a tus chunk: the configured path marker and the raw offset content type.
func (l Limits) isRawUpload(r *http.Request, path string) bool {
	if l.RawUpload == nil || !strings.Contains(path, l.RawUpload.PathMarker) {
		return false
	}
	contentType, ok := headerStr(r.Header, "Content-Type")
	return ok && strings.HasPrefix(strings.ToLower(strings.TrimLeftFunc(contentType, unicode.IsSpace)),
		"application/offset+octet-stream")
}

// isDriveZip is `GET /api/v1/workspaces/{workspace}/drive/items/{item}/zip`: a folder ZIP streams for as long as it
// takes.
func isDriveZip(r *http.Request, path string) bool {
	if r.Method != http.MethodGet {
		return false
	}
	segments := strings.Split(path, "/")
	return len(segments) == 9 && segments[0] == "" && segments[1] == "api" && segments[2] == "v1" &&
		segments[3] == "workspaces" && segments[4] != "" && segments[5] == "drive" && segments[6] == "items" &&
		segments[7] != "" && segments[8] == "zip"
}

func (l Limits) requestIsTooLarge(r *http.Request, path string) bool {
	// hyper keeps Host and Transfer-Encoding in the header map; net/http moves them to fields.
	count, bytes := 0, 0
	if r.Host != "" {
		count, bytes = 1, len("host")+len(r.Host)
	}
	if len(r.TransferEncoding) > 0 {
		count++
		bytes += len("transfer-encoding") + len(strings.Join(r.TransferEncoding, ", "))
	}
	for name, values := range r.Header {
		count += len(values)
		for _, value := range values {
			bytes += len(name) + len(value)
		}
	}
	if len(requestTarget(r)) > l.MaxURIBytes || count > l.MaxHeaderCount || bytes > l.MaxHeaderBytes {
		return true
	}
	return r.ContentLength > l.bodyLimit(r, path)
}

// requestTarget is the request target as the client sent it.
func requestTarget(r *http.Request) string {
	if r.RequestURI != "" {
		return r.RequestURI
	}
	return r.URL.RequestURI()
}

// rawPath is the path of the request target as sent, still percent-encoded.
func rawPath(r *http.Request) string {
	if path, _, _ := strings.Cut(r.RequestURI, "?"); strings.HasPrefix(path, "/") {
		return path
	}
	if path := r.URL.EscapedPath(); path != "" {
		return path
	}
	return "/"
}

// headerStr is the first value of name when it is visible ASCII.
func headerStr(header http.Header, name string) (string, bool) {
	values := header.Values(name)
	if len(values) == 0 || !visibleASCII(values[0]) {
		return "", false
	}
	return values[0], true
}

func visibleASCII(value string) bool {
	for i := 0; i < len(value); i++ {
		if b := value[i]; b != '\t' && (b < 0x20 || b > 0x7e) {
			return false
		}
	}
	return true
}
