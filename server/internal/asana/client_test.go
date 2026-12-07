package asana

// The Asana client against a local fake API: pagination, rate limits, errors and downloads.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClientAPI struct {
	rateLimited     atomic.Int64
	projectRequests atomic.Int64
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprint(w, body)
}

func serveClientFake(t *testing.T) (uint16, *fakeClientAPI) {
	t.Helper()
	fake := &fakeClientAPI{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/1.0/users/me", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			writeJSON(w, http.StatusUnauthorized, `{"errors": [{"message": "Not Authorized"}]}`)
			return
		}
		writeJSON(w, http.StatusOK, `{"data": {"gid": "1", "name": "Ada", "email": "ada@example.com"}}`)
	})
	// Three pages of two projects; the second page is rate limited once with Retry-After: 1.
	mux.HandleFunc("GET /api/1.0/projects", func(w http.ResponseWriter, r *http.Request) {
		fake.projectRequests.Add(1)
		query := r.URL.Query()
		if query.Get("workspace") != "100" || query.Get("limit") != "100" {
			t.Errorf("query %v", query)
		}
		offset := query.Get("offset")
		if offset == "page2" && fake.rateLimited.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusTooManyRequests, `{"errors": [{"message": "You have made too many requests recently."}]}`)
			return
		}
		gids, next := []string{"1", "2"}, `{"offset": "page2", "path": "/projects?offset=page2", "uri": "x"}`
		switch offset {
		case "":
		case "page2":
			gids, next = []string{"3", "4"}, `{"offset": "page3", "path": "/projects?offset=page3", "uri": "x"}`
		default:
			gids, next = []string{"5"}, "null"
		}
		var data []string
		for _, gid := range gids {
			data = append(data, fmt.Sprintf(`{"gid": %q, "name": "P%s", "archived": %t, "team": {"gid": "9", "name": "Eng"}}`,
				gid, gid, gid == "5"))
		}
		writeJSON(w, http.StatusOK, `{"data": [`+strings.Join(data, ",")+`], "next_page": `+next+`}`)
	})
	// Always rate limited for longer than the client waits.
	mux.HandleFunc("GET /api/1.0/projects/{gid}/sections", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		writeJSON(w, http.StatusTooManyRequests, `{"errors": [{"message": "slow down"}]}`)
	})
	mux.HandleFunc("GET /api/1.0/projects/{gid}/tasks", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusForbidden, `{"errors": [{"message": "You do not have access"}]}`)
	})
	mux.HandleFunc("GET /files/a.png", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat("\x07", 10)))
	})
	mux.HandleFunc("GET /files/big.bin", func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, 4096))
	})
	mux.HandleFunc("GET /files/out", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://asana-user-private-us-east-1.s3.amazonaws.com/x", http.StatusTemporaryRedirect)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	port, _ := strconv.Atoi(server.URL[strings.LastIndex(server.URL, ":")+1:])
	return uint16(port), fake
}

func testClient(t *testing.T, port uint16, token string) *Client {
	t.Helper()
	config := DefaultClientConfig()
	config.Endpoint = fmt.Sprintf("http://127.0.0.1:%d/api/1.0", port)
	config.RequestsPerSecond = 1000
	config.MaxAttempts = 3
	config.InitialBackoff = 5 * time.Millisecond
	config.MaxRetryAfter = 2 * time.Second
	config.LoopbackFilePort = port
	client, err := NewClient(token, config)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func wantKind(t *testing.T, err error, kind ErrorKind) *Error {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Kind != kind {
		t.Fatalf("error %v, want kind %d", err, kind)
	}
	return e
}

func TestClientFollowsNextPageAndWaitsForRetryAfter(t *testing.T) {
	port, fake := serveClientFake(t)
	started := time.Now()
	projects, err := testClient(t, port, "good").Projects(context.Background(), "100", math.MaxInt)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, project := range projects {
		names = append(names, *project.Name)
	}
	if strings.Join(names, ",") != "P1,P2,P3,P4,P5" || !projects[4].Archived || *projects[0].Team.Name != "Eng" {
		t.Fatalf("projects %v", names)
	}
	if time.Since(started) < time.Second {
		t.Fatal("did not wait for Retry-After")
	}
	if got := fake.projectRequests.Load(); got != 4 {
		t.Fatalf("project requests %d", got)
	}
}

func TestClientStopsAtTheRequestedMaximum(t *testing.T) {
	port, fake := serveClientFake(t)
	projects, err := testClient(t, port, "good").Projects(context.Background(), "100", 2)
	if err != nil || len(projects) != 2 || fake.projectRequests.Load() != 1 {
		t.Fatalf("%d projects, %d requests, %v", len(projects), fake.projectRequests.Load(), err)
	}
}

func TestClientMapsErrors(t *testing.T) {
	port, _ := serveClientFake(t)
	ctx := context.Background()
	me, err := testClient(t, port, "good").Me(ctx)
	if err != nil || *me.Name != "Ada" || *me.Email != "ada@example.com" {
		t.Fatalf("me %+v %v", me, err)
	}
	_, err = testClient(t, port, "bad").Me(ctx)
	if e := wantKind(t, err, KindUnauthorized); e.Message != "Not Authorized" {
		t.Fatalf("message %q", e.Message)
	}
	_, err = testClient(t, port, "good").Sections(ctx, "7")
	if e := wantKind(t, err, KindRateLimited); e.RetryAfter == nil || *e.RetryAfter != 30*time.Second {
		t.Fatalf("retry after %v", e.RetryAfter)
	}
	_, err = testClient(t, port, "good").ProjectTasks(ctx, "7", 10)
	wantKind(t, err, KindForbidden)
	_, err = testClient(t, port, "good").Sections(ctx, "7/../../users")
	wantKind(t, err, KindInvalidGID)
	if _, err := NewClient("bad\ntoken", DefaultClientConfig()); err == nil {
		t.Fatal("a token with a newline was accepted")
	}
	client, _ := NewClient("2/secret", DefaultClientConfig())
	if strings.Contains(client.String(), "secret") {
		t.Fatal("String shows the token")
	}
}

func TestClientDownloadsOnlyAllowlistedFilesWithinTheSizeCap(t *testing.T) {
	port, _ := serveClientFake(t)
	ctx := context.Background()
	client := testClient(t, port, "good")
	file, err := client.DownloadFile(ctx, fmt.Sprintf("http://127.0.0.1:%d/files/a.png?X-Amz-Expires=120", port), 100)
	if err != nil || string(file.Bytes) != strings.Repeat("\x07", 10) || file.FileName != "a.png" {
		t.Fatalf("file %+v %v", file, err)
	}
	_, err = client.DownloadFile(ctx, fmt.Sprintf("http://127.0.0.1:%d/files/big.bin", port), 1000)
	if e := wantKind(t, err, KindFileTooLarge); e.Limit != 1000 {
		t.Fatalf("limit %d", e.Limit)
	}
	// A redirect off the loopback port.
	_, err = client.DownloadFile(ctx, fmt.Sprintf("http://127.0.0.1:%d/files/out", port), 100)
	wantKind(t, err, KindFileNotAllowed)
	for _, raw := range []string{"https://drive.google.com/file/d/1", fmt.Sprintf("http://localhost:%d/files/a.png", port)} {
		_, err := client.DownloadFile(ctx, raw, 100)
		wantKind(t, err, KindFileNotAllowed)
	}
	production, _ := NewClient("good", DefaultClientConfig())
	_, err = production.DownloadFile(ctx, fmt.Sprintf("http://127.0.0.1:%d/files/a.png", port), 100)
	wantKind(t, err, KindFileNotAllowed)
}

func TestAllowlistsOnlyAsanaFileHosts(t *testing.T) {
	allowed := func(raw string) bool {
		u, err := url.Parse(raw)
		return err == nil && IsAllowedAsanaFile(u)
	}
	for _, raw := range []string{
		"https://asana-user-private-us-east-1.s3.amazonaws.com/assets/1/2/a.png?X-Amz-Expires=120",
		"https://asana-user-private-eu-west-1.s3.eu-west-1.amazonaws.com/a.pdf",
		"https://asana-user-private-us-east-1.s3-us-east-1.amazonaws.com/a",
		"https://asanausercontent.com/us1/assets/1/2/a.png?X-Amz-Expires=120",
		"https://ASANAUSERCONTENT.com:443/eu1/assets/a.pdf",
	} {
		if !allowed(raw) {
			t.Errorf("refused %s", raw)
		}
	}
	for _, raw := range []string{
		"http://asana-user-private-us-east-1.s3.amazonaws.com/a.png",
		"https://asana-user-private-us-east-1.s3.amazonaws.com:8443/a.png",
		"https://user:pw@asana-user-private-us-east-1.s3.amazonaws.com/a.png",
		"https://evil-bucket.s3.amazonaws.com/a.png",
		"https://s3.amazonaws.com/asana-user-private-us-east-1/a.png",
		"https://asana-user-private-x.evil.amazonaws.com/a.png",
		"https://asana-user-private-x.s3.amazonaws.com.evil.com/a.png",
		"https://app.asana.com/app/asana/-/get_asset?asset_id=1",
		"https://drive.google.com/file/d/1",
		"http://asanausercontent.com/us1/assets/a.png",
		"https://asanausercontent.com:8443/us1/assets/a.png",
		"https://user@asanausercontent.com/us1/assets/a.png",
		"https://evil.asanausercontent.com/a.png",
		"https://asanausercontent.com.evil.com/a.png",
	} {
		if allowed(raw) {
			t.Errorf("allowed %s", raw)
		}
	}
	for raw, ok := range map[string]bool{"1204": true, "12/../users": false, "": false} {
		if _, err := checkedGID(raw); (err == nil) != ok {
			t.Errorf("gid %q", raw)
		}
	}
}
