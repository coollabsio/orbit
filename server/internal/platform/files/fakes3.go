package files

// An in-memory S3 server for tests: path-style URLs and only the requests Orbit sends. It checks that
// requests are signed, not the signature itself (SigV4Authorization has its own test against AWS's example).

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

type fakeObject struct {
	data     []byte
	modified time.Time
}

// StartFakeS3 starts the server on a free local port and returns a bucket configuration for it (access key
// `key`) and a function that stops it.
func StartFakeS3() (S3Config, func()) {
	var mu sync.Mutex
	objects := map[string]fakeObject{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=key/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		mu.Lock()
		defer mu.Unlock()
		noSuchKey := func() {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, "<Error><Code>NoSuchKey</Code><Message>missing</Message></Error>")
		}
		query := r.URL.Query()
		switch {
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
		case r.Method == http.MethodPut && r.Header.Get("x-amz-copy-source") != "":
			object, found := objects[key]
			if !found {
				noSuchKey()
				return
			}
			object.modified = time.Now()
			objects[key] = object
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
	}, server.Close
}
