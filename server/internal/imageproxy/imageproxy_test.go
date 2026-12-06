package imageproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

var png = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDRpng-bytes")

// imageHost is a local image host the proxy reaches only through its test host table.
func imageHost(t *testing.T) (*ImageProxy, func(path string) string) {
	t.Helper()
	mux := http.NewServeMux()
	image := func(body []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			w.Write(body)
		}
	}
	redirect := func(status int, location string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(status)
		}
	}
	mux.Handle("GET /a.png", image(png))
	mux.HandleFunc("GET /page", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html>hi</html>"))
	})
	mux.Handle("GET /lying.png", image([]byte("<svg></svg>")))
	big := append(append([]byte{}, png...), make([]byte, 6*1024*1024-len(png))...)
	mux.Handle("GET /big.png", image(big))
	mux.HandleFunc("GET /big-chunked.png", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		for range 6 {
			w.Write(big[:1024*1024])
			w.(http.Flusher).Flush()
		}
	})
	mux.Handle("GET /to-metadata", redirect(http.StatusFound, "http://169.254.169.254/latest/meta-data/"))
	mux.Handle("GET /to-localhost", redirect(http.StatusFound, "http://localhost:9/a.png"))
	mux.Handle("GET /to-decimal-loopback", redirect(http.StatusFound, "http://2130706433/a.png"))
	mux.Handle("GET /to-image", redirect(http.StatusMovedPermanently, "/a.png"))
	mux.HandleFunc("GET /hop/{n}", func(w http.ResponseWriter, r *http.Request) {
		var n int
		fmt.Sscan(r.PathValue("n"), &n)
		redirect(http.StatusFound, fmt.Sprintf("/hop/%d", n+1))(w, r)
	})
	mux.HandleFunc("GET /cookie", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Referer") != "" ||
			r.Header.Get("User-Agent") != userAgent || r.Header.Get("Accept") != imageAccept {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		image(png)(w, r)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	address := strings.TrimPrefix(server.URL, "http://")
	port := address[strings.LastIndexByte(address, ':')+1:]
	proxy := WithTestHosts(map[string]string{"images.test": address})
	return proxy, func(path string) string { return "http://images.test:" + port + path }
}

func TestTheImageProxyRefusesPrivateTargetsBeforeConnecting(t *testing.T) {
	proxy := New()
	for _, raw := range []string{
		"http://127.0.0.1/a.png",
		"http://10.0.0.1/a.png",
		"http://192.168.1.1/a.png",
		"http://172.16.0.1/a.png",
		"http://100.64.0.1/a.png",
		"http://169.254.169.254/latest/meta-data/",
		"http://0.0.0.0/a.png",
		"http://224.0.0.1/a.png",
		"http://255.255.255.255/a.png",
		"http://192.0.2.10/a.png",
		"http://[::1]/a.png",
		"http://[::ffff:127.0.0.1]/a.png",
		"http://[::ffff:10.0.0.1]/a.png",
		"http://[fd00:ec2::254]/a.png",
		"http://[fe80::1]/a.png",
		"http://[fc00::1]/a.png",
		"http://[64:ff9b::a00:1]/a.png",
		// The URL standard reads these hosts as 127.0.0.1.
		"http://2130706433/a.png",
		"http://0x7f.1/a.png",
		"http://127.1/a.png",
		"http://0177.0.0.1/a.png",
		// A name that resolves to loopback (resolved here; nothing is fetched).
		"http://localhost:9/a.png",
		"ftp://example.com/a.png",
		"file:///etc/passwd",
		"http://user:pass@example.com/a.png",
		"http://user@example.com/a.png",
		"not a url",
		"https://example.com/" + strings.Repeat("a", maxURLBytes),
	} {
		_, err := proxy.Fetch(context.Background(), raw)
		if !errors.Is(err, ErrImageRefused) {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

func TestTheImageProxyChecksEveryRedirectAndTheBody(t *testing.T) {
	proxy, url := imageHost(t)
	ctx := context.Background()
	image, err := proxy.Fetch(ctx, url("/a.png"))
	if err != nil || image.ContentType != "image/png" || !bytes.Equal(image.Bytes, png) {
		t.Fatalf("a.png: %+v %v", image, err)
	}
	if image, err := proxy.Fetch(ctx, url("/to-image")); err != nil || !bytes.Equal(image.Bytes, png) {
		t.Fatalf("a redirect to a public target is followed: %v", err)
	}
	if _, err := proxy.Fetch(ctx, url("/cookie")); err != nil {
		t.Fatalf("cookie: %v", err)
	}
	for _, c := range []struct {
		path string
		want ErrorKind
	}{
		{"/to-metadata", Refused},
		{"/to-localhost", Refused},
		{"/to-decimal-loopback", Refused},
		{"/page", NotImage},
		{"/lying.png", NotImage},
		{"/big.png", TooLarge},
		{"/big-chunked.png", TooLarge},
		{"/hop/1", TooManyRedirects},
		{"/missing", Status},
	} {
		_, err := proxy.Fetch(ctx, url(c.path))
		var got ImageProxyError
		if !errors.As(err, &got) || got.Kind != c.want {
			t.Errorf("%s: %v", c.path, err)
		}
	}
}

func TestProviderFetchIsHTTPSOnlyAndFollowsNoRedirect(t *testing.T) {
	fetch := NewSafeFetch()
	if _, err := fetch.Get(context.Background(), "http://example.com/x", 10, "*/*", nil, time.Second,
		FetchingProvider); !errors.Is(err, ErrRefused) {
		t.Fatalf("http for a provider: %v", err)
	}
	proxy, url := imageHost(t)
	_, err := proxy.fetch.Get(context.Background(), url("/to-image"), 1024, "*/*", nil, time.Second,
		FetchingImage)
	if err != nil {
		t.Fatalf("image redirect: %v", err)
	}
	// the test host table turns https into http, so the provider rules can be tested on a local server
	httpsURL := strings.Replace(url("/to-image"), "http://", "https://", 1)
	_, err = proxy.fetch.Get(context.Background(), httpsURL, 1024, "*/*", nil, time.Second, FetchingProvider)
	if !errors.Is(err, FetchError{Kind: Status, Status: http.StatusMovedPermanently}) {
		t.Fatalf("a provider redirect is an error: %v", err)
	}
}

// A user who waits past six content images does not block another user.
func TestOneUserWaitsPastSixContentImagesWhileAnotherUserGoesOn(t *testing.T) {
	var arrived atomic.Int32
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /a.png", func(w http.ResponseWriter, _ *http.Request) { w.Write(png) })
	mux.HandleFunc("GET /slow.png", func(w http.ResponseWriter, _ *http.Request) {
		arrived.Add(1)
		<-release
		w.Write(png)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	address := strings.TrimPrefix(server.URL, "http://")
	proxy := WithTestHosts(map[string]string{"images.test": address})
	image := func(path string) string { return "http://images.test" + path }
	busy, other := id.New(), id.New()
	ctx := context.Background()

	slow := make(chan error, MaxUserFetches)
	for range MaxUserFetches {
		go func() {
			image, err := proxy.FetchFor(ctx, busy, image("/slow.png"))
			if err == nil && !bytes.Equal(image.Bytes, png) {
				err = errors.New("wrong bytes")
			}
			slow <- err
		}()
	}
	for arrived.Load() < MaxUserFetches {
		time.Sleep(10 * time.Millisecond)
	}

	// The busy user's next image waits for one of their own fetches; another user's does not.
	waiting, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	_, err := proxy.FetchFor(waiting, busy, image("/a.png"))
	cancel()
	if err == nil {
		t.Fatal("the busy user's seventh image did not wait")
	}
	if got, err := proxy.FetchFor(ctx, other, image("/a.png")); err != nil || !bytes.Equal(got.Bytes, png) {
		t.Fatalf("another user does not wait: %v", err)
	}

	close(release)
	for range MaxUserFetches {
		if err := <-slow; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := proxy.FetchFor(ctx, busy, image("/a.png")); err != nil {
		t.Fatal(err)
	}
	proxy.users.mu.Lock()
	left := len(proxy.users.users)
	proxy.users.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d user gates left after the last turn", left)
	}
}
