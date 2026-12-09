package files

// An in-memory S3 server for tests: path-style URLs and only the requests Orbit sends. It checks that
// requests are signed, not the signature itself (SigV4Authorization has its own test against AWS's example).

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type fakeObject struct {
	data     []byte
	modified time.Time
}

// fakeUpload is a multipart upload in progress: its target key and the parts uploaded so far, by part number.
type fakeUpload struct {
	key   string
	parts map[uint32]fakePart
}

type fakePart struct {
	data []byte
	etag string
}

// FakePartCopy is an UploadPartCopy the fake saw: the destination key and the copied bytes Start..=End.
type FakePartCopy struct {
	Key        string
	Start, End uint64
}

// FakePartUpload is an UploadPart (not a copy) the fake saw: the destination key, the part number and its size.
type FakePartUpload struct {
	Key    string
	Number uint32
	Bytes  int
}

// FakeS3Stats is what the fake saw, for tests that check how a client talked to it. Safe for concurrent use.
type FakeS3Stats struct {
	mu               sync.Mutex
	partCopies       []FakePartCopy
	partUploads      []FakePartUpload
	objectCopies     [][2]string
	selfCopies       int
	completedUploads int
	uploads          map[string]*fakeUpload
}

// PartCopies is every UploadPartCopy so far, in arrival order.
func (s *FakeS3Stats) PartCopies() []FakePartCopy {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]FakePartCopy(nil), s.partCopies...)
}

// PartUploads is every UploadPart (not a copy) so far, in arrival order.
func (s *FakeS3Stats) PartUploads() []FakePartUpload {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]FakePartUpload(nil), s.partUploads...)
}

// ObjectCopies is every CopyObject from another key so far as (source key, destination key), in arrival order.
func (s *FakeS3Stats) ObjectCopies() [][2]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][2]string(nil), s.objectCopies...)
}

// SelfCopies is how many CopyObject requests onto the same key (Touch) came so far.
func (s *FakeS3Stats) SelfCopies() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.selfCopies
}

// CompletedUploads is how many multipart uploads were completed.
func (s *FakeS3Stats) CompletedUploads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.completedUploads
}

// UploadsInFlight is how many multipart uploads were started and neither completed nor aborted.
func (s *FakeS3Stats) UploadsInFlight() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.uploads)
}

// StartFakeS3 starts the server on a free local port and returns a bucket configuration for it (access key
// `key`) and a function that stops it.
func StartFakeS3() (S3Config, func()) {
	config, _, stop := StartFakeS3WithStats()
	return config, stop
}

// fakeETag is a quoted hex digest of data, as S3 sends an ETag.
func fakeETag(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// parseFakeRange is `bytes=a-b` as an inclusive range.
func parseFakeRange(value string) (int, int, bool) {
	rest, found := strings.CutPrefix(value, "bytes=")
	if !found {
		return 0, 0, false
	}
	first, last, found := strings.Cut(rest, "-")
	start, startErr := strconv.Atoi(first)
	end, endErr := strconv.Atoi(last)
	return start, end, found && startErr == nil && endErr == nil
}

// StartFakeS3WithStats is StartFakeS3 and a handle on the requests the server saw.
func StartFakeS3WithStats() (S3Config, *FakeS3Stats, func()) {
	stats := &FakeS3Stats{uploads: map[string]*fakeUpload{}}
	objects := map[string]fakeObject{}
	nextUpload := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=key/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		stats.mu.Lock()
		defer stats.mu.Unlock()
		fail := func(status int, code string) {
			w.WriteHeader(status)
			io.WriteString(w, "<Error><Code>"+code+"</Code><Message>missing</Message></Error>")
		}
		noSuchKey := func() { fail(http.StatusNotFound, "NoSuchKey") }
		// copySource is the key of an x-amz-copy-source header (`/bucket/key`, percent-encoded).
		copySource := func() string {
			decoded, _ := url.PathUnescape(r.Header.Get("x-amz-copy-source"))
			_, source, _ := strings.Cut(strings.TrimPrefix(decoded, "/"), "/")
			return source
		}
		query := r.URL.Query()
		uploadID := query.Get("uploadId")
		switch {
		case r.Method == http.MethodPost && query.Has("uploads"):
			nextUpload++
			id := fmt.Sprintf("upload-%d", nextUpload)
			stats.uploads[id] = &fakeUpload{key: key, parts: map[uint32]fakePart{}}
			io.WriteString(w, "<InitiateMultipartUploadResult><UploadId>"+id+"</UploadId></InitiateMultipartUploadResult>")
		case r.Method == http.MethodPost:
			upload, found := stats.uploads[uploadID]
			if !found {
				fail(http.StatusNotFound, "NoSuchUpload")
				return
			}
			var assembled []byte
			last := uint32(0)
			for _, part := range strings.Split(string(body), "<Part>")[1:] {
				numberText, _ := xmlValue(part, "PartNumber")
				wanted, _ := xmlValue(part, "ETag")
				number, err := strconv.ParseUint(numberText, 10, 32)
				stored, found := upload.parts[uint32(number)]
				if err != nil || !found || uint32(number) <= last || stored.etag != wanted {
					// Like S3, a rejected part list leaves the upload open.
					w.WriteHeader(http.StatusBadRequest)
					io.WriteString(w, "<Error><Code>InvalidPart</Code><Message>bad part list</Message></Error>")
					return
				}
				last = uint32(number)
				assembled = append(assembled, stored.data...)
			}
			delete(stats.uploads, uploadID)
			objects[upload.key] = fakeObject{data: assembled, modified: time.Now()}
			stats.completedUploads++
			io.WriteString(w, "<CompleteMultipartUploadResult/>")
		case r.Method == http.MethodPut && query.Has("partNumber"):
			upload, found := stats.uploads[uploadID]
			if !found {
				fail(http.StatusNotFound, "NoSuchUpload")
				return
			}
			number, err := strconv.ParseUint(query.Get("partNumber"), 10, 32)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.Header.Get("x-amz-copy-source") != "" {
				start, end, ranged := parseFakeRange(r.Header.Get("x-amz-copy-source-range"))
				if ranged {
					stats.partCopies = append(stats.partCopies, FakePartCopy{upload.key, uint64(start), uint64(end)})
				}
				object, found := objects[copySource()]
				if !found || (ranged && (start > end || end >= len(object.data))) {
					noSuchKey()
					return
				}
				data := object.data
				if ranged {
					data = data[start : end+1]
				}
				etag := fakeETag(data)
				upload.parts[uint32(number)] = fakePart{data: append([]byte(nil), data...), etag: etag}
				io.WriteString(w, "<CopyPartResult><ETag>"+strings.ReplaceAll(etag, `"`, "&quot;")+"</ETag></CopyPartResult>")
				return
			}
			etag := fakeETag(body)
			stats.partUploads = append(stats.partUploads, FakePartUpload{upload.key, uint32(number), len(body)})
			upload.parts[uint32(number)] = fakePart{data: body, etag: etag}
			w.Header().Set("ETag", etag)
		case r.Method == http.MethodDelete && query.Has("uploadId"):
			if _, found := stats.uploads[uploadID]; !found {
				fail(http.StatusNotFound, "NoSuchUpload")
				return
			}
			delete(stats.uploads, uploadID)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && query.Get("list-type") == "2":
			prefix, _ := url.QueryUnescape(query.Get("prefix"))
			names := make([]string, 0, len(objects))
			for name := range objects {
				if strings.HasPrefix(name, prefix) {
					names = append(names, name)
				}
			}
			sort.Strings(names)
			var contents strings.Builder
			for _, name := range names {
				object := objects[name]
				fmt.Fprintf(&contents, "<Contents><Key>%s</Key><LastModified>%s</LastModified><Size>%d</Size></Contents>",
					strings.ReplaceAll(name, "&", "&amp;"), object.modified.UTC().Format("2006-01-02T15:04:05.000Z"), len(object.data))
			}
			io.WriteString(w, "<ListBucketResult><IsTruncated>false</IsTruncated>"+contents.String()+"</ListBucketResult>")
		case r.Method == http.MethodGet && r.Header.Get("Range") != "":
			object, found := objects[key]
			if !found {
				noSuchKey()
				return
			}
			start, end, ok := parseFakeRange(r.Header.Get("Range"))
			if !ok || start >= len(object.data) || start > end {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			end = min(end, len(object.data)-1)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(object.data)))
			w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(object.data[start : end+1])
		case r.Method == http.MethodPut && r.Header.Get("x-amz-copy-source") != "":
			source := copySource()
			object, found := objects[source]
			if !found {
				noSuchKey()
				return
			}
			// A copy onto itself only refreshes the modified time.
			if source == key {
				stats.selfCopies++
			} else {
				stats.objectCopies = append(stats.objectCopies, [2]string{source, key})
			}
			objects[key] = fakeObject{data: object.data, modified: time.Now()}
			io.WriteString(w, "<CopyObjectResult/>")
		case r.Method == http.MethodPut:
			objects[key] = fakeObject{data: body, modified: time.Now()}
		case r.Method == http.MethodGet || r.Method == http.MethodHead:
			object, found := objects[key]
			if !found {
				noSuchKey()
				return
			}
			w.Header().Set("Last-Modified", object.modified.UTC().Format(http.TimeFormat))
			w.Header().Set("Content-Length", fmt.Sprint(len(object.data)))
			if r.Method == http.MethodGet {
				w.Write(object.data)
			}
		case r.Method == http.MethodDelete:
			delete(objects, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	return S3Config{
		Endpoint:        server.URL,
		Region:          "us-east-1",
		Bucket:          "orbit",
		AccessKeyID:     "key",
		SecretAccessKey: "secret",
		PathStyle:       true,
	}, stats, server.Close
}
