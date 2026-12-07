package linear

// The Linear client against a local fake GraphQL API: paging, nested follow-ups, rate limits,
// errors and authenticated downloads.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const clientKey = "lin_api_good"

type clientFake struct {
	rateLimited atomic.Int32
	mu          sync.Mutex
	queries     []string
	// fileAuth is the Authorization header (or "<none>") each file route saw.
	fileAuth [][2]string
}

func (f *clientFake) record(route string, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	auth := "<none>"
	if values := r.Header.Values("Authorization"); len(values) > 0 {
		auth = values[0]
	}
	f.fileAuth = append(f.fileAuth, [2]string{route, auth})
}

func clientPage(nodes []any, next *string) object {
	return object{"nodes": nodes, "pageInfo": object{"hasNextPage": next != nil, "endCursor": next}}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func clientGraphqlError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, object{"errors": []any{object{"message": message, "extensions": object{"code": code}}}})
}

func (f *clientFake) graphql(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		json.Unmarshal(raw, &body)
		query := body.Query
		f.mu.Lock()
		f.queries = append(f.queries, query)
		f.mu.Unlock()
		if r.Header.Get("Authorization") != clientKey {
			clientGraphqlError(w, 400, "AUTHENTICATION_ERROR", "Authentication required, not authenticated")
			return
		}
		after, _ := body.Variables["after"].(string)
		s := func(v string) *string { return &v }
		switch {
		case strings.Contains(query, "viewer"):
			writeJSON(w, 200, object{"data": object{"viewer": object{"id": "u1", "name": "Ada Lovelace",
				"displayName": "ada", "email": "ada@example.com"}}})
		case strings.Contains(query, "teams("):
			if !strings.Contains(query, "first: 100") {
				t.Errorf("teams query %s", query)
			}
			if after == "t1" && f.rateLimited.Add(1) == 1 {
				// Linear may answer a rate limit with 400 and a RATELIMITED error.
				w.Header().Set("Retry-After", "1")
				clientGraphqlError(w, 400, "RATELIMITED", "Rate limit exceeded")
				return
			}
			if after == "" {
				writeJSON(w, 200, object{"data": object{"teams": clientPage([]any{object{"id": "a", "key": "ENG",
					"name": "Engineering", "issueCount": 3}}, s("t1"))}})
			} else {
				writeJSON(w, 200, object{"data": object{"teams": clientPage([]any{object{"id": "b", "key": "OPS",
					"name": "Ops", "issueCount": 0, "archivedAt": "2024-01-01T00:00:00.000Z"}}, nil)}})
			}
		case strings.Contains(query, "states("):
			clientGraphqlError(w, 200, "RATELIMITED", "Rate limit exceeded")
		case strings.Contains(query, "issues("):
			if !strings.Contains(query, "first: 25") || !strings.Contains(query, "comments(first: 10)") {
				t.Errorf("issues query %s", query)
			}
			issue := object{"id": "i1", "identifier": "ENG-1", "title": "First", "priority": 2,
				"labels":      clientPage([]any{object{"id": "l1", "name": "Bug", "parent": nil}}, nil),
				"relations":   clientPage([]any{}, nil),
				"attachments": clientPage([]any{}, nil),
				"comments":    clientPage([]any{object{"id": "c1", "body": "one"}}, s("c1"))}
			if after == "" {
				writeJSON(w, 200, object{"data": object{"team": object{"issues": clientPage([]any{issue}, s("p2"))}}})
			} else {
				writeJSON(w, 200, object{"data": object{"team": object{"issues": clientPage([]any{object{"id": "i2",
					"identifier": "ENG-2", "title": "Second"}}, nil)}}})
			}
		case strings.Contains(query, "issue(id: $id) { comments(first: 50"):
			if body.Variables["id"] != "i1" {
				t.Errorf("follow-up of %v", body.Variables["id"])
			}
			if after == "c1" {
				writeJSON(w, 200, object{"data": object{"issue": object{"comments": clientPage([]any{object{"id": "c2",
					"body": "two"}}, s("c2"))}}})
			} else {
				writeJSON(w, 200, object{"data": object{"issue": object{"comments": clientPage([]any{object{"id": "c3",
					"body": "three"}}, nil)}}})
			}
		case strings.Contains(query, "organization"):
			clientGraphqlError(w, 200, "FORBIDDEN", "Forbidden")
		default:
			clientGraphqlError(w, 200, "INVALID_INPUT", "Entity not found: Issue")
		}
	}
}

func serveClientFake(t *testing.T) (port, elsewherePort uint16, fake *clientFake) {
	fake = &clientFake{}
	foreign := http.NewServeMux()
	foreign.HandleFunc("GET /signed/a.png", func(w http.ResponseWriter, r *http.Request) {
		fake.record("foreign", r)
		w.Write(make([]byte, 12))
	})
	elsewhere := httptest.NewServer(foreign)
	t.Cleanup(elsewhere.Close)
	elsewherePort = portOf(elsewhere.URL)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /graphql", fake.graphql(t))
	mux.HandleFunc("GET /uploads/org/file", func(w http.ResponseWriter, r *http.Request) {
		fake.record("upload", r)
		w.Header().Set("Content-Disposition", `attachment; filename="diagram.png"`)
		w.Write([]byte{7, 7, 7, 7, 7, 7, 7, 7, 7, 7})
	})
	mux.HandleFunc("GET /uploads/org/moved", func(w http.ResponseWriter, r *http.Request) {
		fake.record("moved", r)
		http.Redirect(w, r, elsewhere.URL+"/signed/a.png", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("GET /uploads/org/big", func(w http.ResponseWriter, r *http.Request) { w.Write(make([]byte, 4096)) })
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return portOf(server.URL), elsewherePort, fake
}

func portOf(raw string) uint16 {
	port, _ := strconv.Atoi(raw[strings.LastIndex(raw, ":")+1:])
	return uint16(port)
}

func testClient(t *testing.T, port uint16, key string) *Client {
	config := DefaultClientConfig()
	config.Endpoint = "http://127.0.0.1:" + strconv.Itoa(int(port)) + "/graphql"
	config.RequestsPerSecond = 1000
	config.MaxAttempts = 3
	config.InitialBackoff = 5 * time.Millisecond
	config.MaxRetryAfter = 2 * time.Second
	config.LoopbackFilePort = port
	client, err := NewClient(key, config)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func wantKind(t *testing.T, label string, err error, kind ErrorKind) *Error {
	t.Helper()
	got, ok := err.(*Error)
	if !ok || got.Kind != kind {
		t.Fatalf("%s: %v, want kind %v", label, err, kind)
	}
	return got
}

func TestPagesTeamsAndWaitsOutARateLimit(t *testing.T) {
	port, _, fake := serveClientFake(t)
	started := time.Now()
	teams, err := testClient(t, port, clientKey).Teams(context.Background(), int(^uint(0)>>1))
	if err != nil {
		t.Fatal(err)
	}
	if len(teams) != 2 || *teams[0].Key != "ENG" || *teams[1].Key != "OPS" || teams[0].IssueCount != 3 ||
		teams[1].ArchivedAt == nil {
		t.Fatalf("teams %+v", teams)
	}
	if time.Since(started) < time.Second {
		t.Fatal("waited for Retry-After")
	}
	if len(fake.queries) != 3 {
		t.Fatalf("two pages and one retry: %d", len(fake.queries))
	}
}

func TestCompletesNestedConnectionsOfEachIssue(t *testing.T) {
	port, _, _ := serveClientFake(t)
	linear := testClient(t, port, clientKey)
	issues, next, err := linear.IssuePage(context.Background(), "a", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 1 || next == nil || *next != "p2" {
		t.Fatalf("page %+v %v", issues, next)
	}
	comments := []string{}
	for _, comment := range issues[0].Comments.Nodes {
		comments = append(comments, *comment.Body)
	}
	if !reflect.DeepEqual(comments, []string{"one", "two", "three"}) || issues[0].Comments.PageInfo.HasNextPage ||
		*issues[0].Labels.Nodes[0].Name != "Bug" || issues[0].Priority != 2 {
		t.Fatalf("issue %+v", issues[0])
	}
	after := "p2"
	last, next, err := linear.IssuePage(context.Background(), "a", &after)
	if err != nil || last[0].ID != "i2" || next != nil {
		t.Fatalf("the last page has no next cursor: %v %v %v", last, next, err)
	}
}

func TestMapsGraphqlErrors(t *testing.T) {
	port, _, _ := serveClientFake(t)
	ctx := context.Background()
	_, err := testClient(t, port, "lin_api_wrong").Viewer(ctx)
	wantKind(t, "wrong key", err, KindUnauthorized)
	viewer, err := testClient(t, port, clientKey).Viewer(ctx)
	if err != nil || *viewer.Email != "ada@example.com" {
		t.Fatalf("viewer %v %v", viewer, err)
	}
	started := time.Now()
	_, err = testClient(t, port, clientKey).States(ctx, "a")
	wantKind(t, "states", err, KindRateLimited)
	if time.Since(started) >= 2*time.Second {
		t.Fatal("bounded retries")
	}
	_, err = testClient(t, port, clientKey).Organization(ctx)
	wantKind(t, "organization", err, KindForbidden)
}

func TestDownloadsUploadsWithTheKeyAndRedirectsWithoutIt(t *testing.T) {
	port, elsewhere, fake := serveClientFake(t)
	linear := testClient(t, port, clientKey)
	ctx := context.Background()
	base := "http://127.0.0.1:" + strconv.Itoa(int(port))
	file, err := linear.DownloadFile(ctx, base+"/uploads/org/file", 1024)
	if err != nil || len(file.Bytes) != 10 || file.FileName != "diagram.png" {
		t.Fatalf("file %v %q %v", len(file.Bytes), file.FileName, err)
	}
	moved, err := linear.DownloadFile(ctx, base+"/uploads/org/moved", 1024)
	if err != nil || len(moved.Bytes) != 12 {
		t.Fatalf("moved %v %v", moved, err)
	}
	want := [][2]string{{"upload", clientKey}, {"moved", clientKey}, {"foreign", "<none>"}}
	if !reflect.DeepEqual(fake.fileAuth, want) {
		t.Fatalf("the key goes only to the Linear host: %v", fake.fileAuth)
	}
	_, err = linear.DownloadFile(ctx, "http://127.0.0.1:"+strconv.Itoa(int(elsewhere))+"/signed/a.png", 1024)
	wantKind(t, "elsewhere", err, KindFileNotAllowed)
	if len(fake.fileAuth) != 3 {
		t.Fatal("refused before any request")
	}
	_, err = linear.DownloadFile(ctx, base+"/uploads/org/big", 100)
	if got := wantKind(t, "big", err, KindFileTooLarge); got.Limit != 100 {
		t.Fatalf("limit %d", got.Limit)
	}
	if !linear.IsUploadURL(base+"/uploads/org/file") || linear.IsUploadURL("https://uploads.linear.app/org/file") {
		t.Fatal("upload urls")
	}
}
