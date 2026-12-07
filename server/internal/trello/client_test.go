package trello

// The Trello client against a local fake REST
// API (the OAuth header, error mapping, retries, comment paging, authenticated downloads) and the pure helpers.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/taskimport"
)

const (
	clientKey      = "trellokey1"
	clientToken    = "trellotoken1"
	clientAuth     = `OAuth oauth_consumer_key="trellokey1", oauth_token="trellotoken1"`
	clientBoard    = "b1b1b1b1b1b1b1b1b1b1b1b1"
	clientFileBase = "/1/cards/c1/attachments"
)

type fakeAPI struct {
	mu           sync.Mutex
	uris         []string
	apiAuth      []string
	hits         map[string]int
	commentPages []*string
	fileAuth     [][2]string
}

func (f *fakeAPI) hit(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hits[name]++
	return f.hits[name]
}

func (f *fakeAPI) record(route string, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fileAuth = append(f.fileAuth, [2]string{route, r.Header.Get("Authorization")})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func plain(w http.ResponseWriter, status int, text string) {
	w.WriteHeader(status)
	w.Write([]byte(text))
}

func clientComment(commentID string) map[string]any {
	return map[string]any{"id": commentID, "date": "2024-05-01T09:30:00.000Z",
		"data":          map[string]any{"text": "hi", "card": map[string]any{"id": "c1"}},
		"memberCreator": map[string]any{"id": "m1", "fullName": "Ada Lovelace", "username": "ada"}}
}

// serveClientFake is the fake API and its file routes on one port, and a second "file store" port.
func serveClientFake(t *testing.T) (uint16, uint16, *fakeAPI) {
	fake := &fakeAPI{hits: map[string]int{}}
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/signed/a.png" {
			plain(w, http.StatusNotFound, "")
			return
		}
		fake.record("store", r)
		w.Write(make([]byte, 12))
	}))
	t.Cleanup(store.Close)
	storePort := portOf(t, store.URL)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case clientFileBase + "/a1/download/shot.png":
			fake.record("upload", r)
			w.Header().Set("Content-Disposition", `attachment; filename="diagram.png"`)
			w.Write(repeat(7, 10))
			return
		case clientFileBase + "/a2/download/moved.png":
			fake.record("moved", r)
			http.Redirect(w, r, fmt.Sprintf("http://127.0.0.1:%d/signed/a.png", storePort), http.StatusTemporaryRedirect)
			return
		case clientFileBase + "/a3/download/big.bin":
			w.Write(make([]byte, 4096))
			return
		case clientFileBase + "/a4/download/locked.png":
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fake.mu.Lock()
		fake.uris = append(fake.uris, r.URL.RequestURI())
		fake.apiAuth = append(fake.apiAuth, r.Header.Get("Authorization"))
		fake.mu.Unlock()
		if r.Header.Get("Authorization") != clientAuth {
			plain(w, http.StatusUnauthorized, "invalid key")
			return
		}
		query := r.URL.Query()
		boards := "/1/boards/" + clientBoard
		switch r.URL.Path {
		case "/1/members/me":
			if query.Get("fields") != "fullName,username" {
				t.Errorf("fields = %q", query.Get("fields"))
			}
			writeJSON(w, map[string]any{"id": "m1", "fullName": "Ada Lovelace", "username": "ada"})
		case "/1/members/me/organizations":
			if fake.hit("organizations") == 1 {
				w.Header().Set("Retry-After", "1")
				plain(w, http.StatusTooManyRequests, "API_TOKEN_LIMIT_EXCEEDED")
				return
			}
			writeJSON(w, []any{map[string]any{"id": "o1", "displayName": "Acme", "name": "acme"}})
		case "/1/members/me/boards":
			if fake.hit("boards") <= 2 {
				plain(w, http.StatusBadGateway, "upstream")
				return
			}
			if query.Get("filter") != "all" {
				t.Errorf("filter = %q", query.Get("filter"))
			}
			writeJSON(w, []any{map[string]any{"id": clientBoard, "name": "Roadmap", "closed": false,
				"idOrganization": "o1"}})
		case boards + "/labels":
			fake.hit("labels")
			plain(w, http.StatusServiceUnavailable, "down")
		case boards + "/members":
			w.Header().Set("Retry-After", "30")
			plain(w, http.StatusTooManyRequests, "slow down")
		case boards + "/actions":
			if got := [3]string{query.Get("filter"), query.Get("limit"), query.Get("memberCreator")}; got !=
				[3]string{"commentCard", "1000", "true"} {
				t.Errorf("actions query %v", got)
			}
			var before *string
			if query.Has("before") {
				before = new(string)
				*before = query.Get("before")
			}
			fake.mu.Lock()
			fake.commentPages = append(fake.commentPages, before)
			fake.mu.Unlock()
			var page []any
			switch {
			case before == nil:
				for n := range 1000 {
					page = append(page, clientComment(fmt.Sprintf("p1-%04d", n)))
				}
			case *before == "p1-0999":
				for n := range 3 {
					page = append(page, clientComment(fmt.Sprintf("p2-%04d", n)))
				}
			default:
				t.Errorf("unexpected before=%s", *before)
			}
			writeJSON(w, page)
		default:
			plain(w, http.StatusNotFound, "The requested resource was not found.")
		}
	}))
	t.Cleanup(api.Close)
	return portOf(t, api.URL), storePort, fake
}

func portOf(t *testing.T, raw string) uint16 {
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(u.Host)
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	return uint16(n)
}

func repeat(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}

func testClient(t *testing.T, port uint16, key string) *Client {
	config := DefaultClientConfig()
	config.BaseURL = fmt.Sprintf("http://127.0.0.1:%d/1", port)
	config.RequestsPerSecond = 1000
	config.MaxAttempts = 3
	config.InitialBackoff = 5 * time.Millisecond
	config.MaxBackoff = 20 * time.Millisecond
	config.MaxRetryAfter = 2 * time.Second
	config.LoopbackFilePort = port
	client, err := NewClient(key, clientToken, config)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func trelloError(t *testing.T, err error) *Error {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("expected a Trello error, got %v", err)
	}
	return e
}

func TestClientSendsTheCredentialsOnlyInTheOAuthHeader(t *testing.T) {
	port, _, fake := serveClientFake(t)
	member, err := testClient(t, port, clientKey).Me(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if member.ID != "m1" || member.FullName == nil || *member.FullName != "Ada Lovelace" {
		t.Errorf("member %+v", member)
	}
	if !reflect.DeepEqual(fake.apiAuth, []string{clientAuth}) {
		t.Errorf("auth %q", fake.apiAuth)
	}
	if !reflect.DeepEqual(fake.uris, []string{"/1/members/me?fields=fullName%2Cusername"}) {
		t.Errorf("uris %q", fake.uris)
	}
}

func TestClientMapsARejectedKeyToUnauthorizedWithTrellosText(t *testing.T) {
	port, _, fake := serveClientFake(t)
	_, err := testClient(t, port, "wrongkey").Me(context.Background())
	if e := trelloError(t, err); e.Kind != KindUnauthorized || e.Message != "invalid key" {
		t.Errorf("got %v", err)
	}
	if len(fake.uris) != 1 {
		t.Errorf("a 401 is not retried: %d requests", len(fake.uris))
	}
}

func TestClientWaitsOutARateLimitAndRetries(t *testing.T) {
	port, _, fake := serveClientFake(t)
	started := time.Now()
	organizations, err := testClient(t, port, clientKey).Organizations(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(organizations) != 1 || *organizations[0].DisplayName != "Acme" {
		t.Errorf("organizations %+v", organizations)
	}
	if time.Since(started) < time.Second {
		t.Error("did not wait for Retry-After")
	}
	if fake.hits["organizations"] != 2 {
		t.Errorf("hits %d", fake.hits["organizations"])
	}

	started = time.Now()
	_, err = testClient(t, port, clientKey).Members(context.Background(), clientBoard)
	if e := trelloError(t, err); e.Kind != KindRateLimited || e.RetryAfter == nil || *e.RetryAfter != 30*time.Second {
		t.Errorf("got %+v", e)
	}
	if time.Since(started) >= time.Second {
		t.Error("a wait over MaxRetryAfter fails at once")
	}
}

func TestClientRetriesServerErrorsWithBackoff(t *testing.T) {
	port, _, fake := serveClientFake(t)
	boards, err := testClient(t, port, clientKey).Boards(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(boards) != 1 || *boards[0].Name != "Roadmap" {
		t.Errorf("boards %+v", boards)
	}
	if fake.hits["boards"] != 3 {
		t.Errorf("two 502s, then success: %d", fake.hits["boards"])
	}
	_, err = testClient(t, port, clientKey).Labels(context.Background(), clientBoard)
	if e := trelloError(t, err); e.Kind != KindAPI || e.Status != 503 || e.Message != "down" {
		t.Errorf("got %+v", e)
	}
	if fake.hits["labels"] != 3 {
		t.Errorf("MaxAttempts: %d", fake.hits["labels"])
	}
}

func TestClientPagesCommentsBeforeTheLastIDUntilAShortPage(t *testing.T) {
	port, _, fake := serveClientFake(t)
	comments, err := testClient(t, port, clientKey).Comments(context.Background(), clientBoard)
	if err != nil {
		t.Fatal(err)
	}
	if len(comments) != 1003 || comments[0].ID != "p1-0000" || comments[1002].ID != "p2-0002" {
		t.Fatalf("%d comments", len(comments))
	}
	if *comments[0].Data.Text != "hi" {
		t.Errorf("text %q", *comments[0].Data.Text)
	}
	if name, _ := comments[0].MemberCreator.Display(); name != "Ada Lovelace" {
		t.Errorf("author %q", name)
	}
	if len(fake.commentPages) != 2 || fake.commentPages[0] != nil || *fake.commentPages[1] != "p1-0999" {
		t.Errorf("pages %v", fake.commentPages)
	}
}

func TestClientRefusesIDsThatAreNotTrelloIDs(t *testing.T) {
	port, _, fake := serveClientFake(t)
	_, err := testClient(t, port, clientKey).Lists(context.Background(), "../members/me")
	if e := trelloError(t, err); e.Kind != KindNotFound || e.Message != "invalid Trello id" {
		t.Errorf("got %+v", e)
	}
	if len(fake.uris) != 0 {
		t.Error("refused before any request")
	}
}

func TestClientDownloadsWithTheCredentialsAndFollowsRedirectsWithoutThem(t *testing.T) {
	port, elsewhere, fake := serveClientFake(t)
	ctx := context.Background()
	trello := testClient(t, port, clientKey)
	files := fmt.Sprintf("http://127.0.0.1:%d%s", port, clientFileBase)
	file, err := trello.DownloadFile(ctx, files+"/a1/download/shot.png", 1024)
	if err != nil || !reflect.DeepEqual(file.Bytes, repeat(7, 10)) || file.FileName != "diagram.png" {
		t.Errorf("upload %+v %v", file, err)
	}
	moved, err := trello.DownloadFile(ctx, files+"/a2/download/moved.png", 1024)
	if err != nil || !reflect.DeepEqual(moved.Bytes, make([]byte, 12)) || moved.FileName != "moved.png" {
		t.Errorf("moved %+v %v", moved, err)
	}
	if want := [][2]string{{"upload", clientAuth}, {"moved", clientAuth}, {"store", ""}}; !reflect.DeepEqual(
		fake.fileAuth, want) {
		t.Errorf("the credentials go only to the Trello host: %q", fake.fileAuth)
	}
	_, err = trello.DownloadFile(ctx, files+"/a3/download/big.bin", 100)
	if e := trelloError(t, err); e.Kind != KindFileTooLarge || e.Limit != 100 {
		t.Errorf("big %+v", e)
	}
	_, err = trello.DownloadFile(ctx, files+"/a4/download/locked.png", 1024)
	if e := trelloError(t, err); e.Kind != KindFileRefused || e.Status != 401 {
		t.Errorf("locked %+v", e)
	}
	before := len(fake.fileAuth)
	for _, raw := range []string{
		files + "/a1/preview/shot.png",
		fmt.Sprintf("http://127.0.0.1:%d/signed/download/a.png", elsewhere),
		"https://trello-attachments.s3.amazonaws.com/a/download/b.png",
		"not a url",
	} {
		_, err := trello.DownloadFile(ctx, raw, 1024)
		if e := trelloError(t, err); e.Kind != KindFileNotAllowed {
			t.Errorf("%s: %+v", raw, e)
		}
		if trello.IsDownloadURL(raw) {
			t.Errorf("%s is a download", raw)
		}
	}
	if len(fake.fileAuth) != before {
		t.Error("refused before any request")
	}
	if !trello.IsDownloadURL(files + "/a1/download/shot.png") {
		t.Error("the upload is a download")
	}
}

func TestSendsTheCredentialsOnlyToTrelloHosts(t *testing.T) {
	policy := filePolicy{}
	parse := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	for _, raw := range []string{"https://trello.com/1/cards/a/attachments/b/download/x.png",
		"https://api.trello.com/1/members/me"} {
		if !policy.sendsCredentials(parse(raw)) {
			t.Errorf("%s", raw)
		}
	}
	for _, raw := range []string{
		"http://trello.com/1/cards/a/attachments/b/download/x.png",
		"https://trello.com:8443/a",
		"https://user:pw@trello.com/a",
		"https://trello.com.evil.com/a",
		"https://eviltrello.com/a",
		"https://trello-attachments.s3.amazonaws.com/a/b/x.png",
	} {
		if policy.sendsCredentials(parse(raw)) {
			t.Errorf("%s", raw)
		}
	}
	if !policy.isDownload(parse("https://trello.com/1/cards/a/attachments/b/download/x.png")) ||
		policy.isDownload(parse("https://trello.com/c/abc/1-card")) {
		t.Error("download URLs")
	}
}

func TestReadsRateLimitHeadersAndErrorMessages(t *testing.T) {
	headers := http.Header{}
	headers.Set("x-rate-limit-api-token-remaining", "1")
	headers.Set("x-rate-limit-api-token-interval-ms", "10000")
	headers.Set("x-rate-limit-api-key-remaining", "250")
	limits := rateLimitsFrom(headers)
	if limits.retryAfter != nil || *limits.tokenRemaining != 1 || *limits.tokenInterval != 10*time.Second ||
		*limits.keyRemaining != 250 || limits.keyInterval != nil {
		t.Errorf("limits %+v", limits)
	}
	if wait, ok := limits.nearlySpent(); !ok || wait != 10*time.Second {
		t.Errorf("nearly spent %v %v", wait, ok)
	}
	if _, ok := (rateLimits{}).nearlySpent(); ok {
		t.Error("no headers, no wait")
	}
	if got := errorMessage([]byte("invalid key\n")); got != "invalid key" {
		t.Errorf("%q", got)
	}
	if got := errorMessage([]byte(`{"message": "unauthorized permission requested"}`)); got !=
		"unauthorized permission requested" {
		t.Errorf("%q", got)
	}
}

func TestChecksIDsAndHidesTheCredentials(t *testing.T) {
	if checkedID("5f0c7c1d2e3f4a5b6c7d8e9f") != nil || checkedID("../members/me") == nil {
		t.Error("checkedID")
	}
	client, err := NewClient("abc123", "secrettoken", DefaultClientConfig())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(client.String(), "secret") || strings.Contains(fmt.Sprintf("%v", client), "secret") {
		t.Error("the token shows")
	}
	if _, err := NewClient("abc\"", "token", DefaultClientConfig()); err == nil ||
		trelloError(t, err).Kind != KindConfig {
		t.Errorf("got %v", err)
	}
}

func TestDecodesSparseCardsAndStoresThemAsSerdeDoes(t *testing.T) {
	var card Card
	if err := json.Unmarshal([]byte(`{"id": "c", "pos": "16384.5", "idLabels": null, `+
		`"attachments": [{"id": "a", "isUpload": true}], "unknown": 1}`), &card); err != nil {
		t.Fatal(err)
	}
	if card.ID != "c" || card.Pos != 16_384.5 || len(card.IDLabels) != 0 || !card.Attachments[0].IsUpload {
		t.Errorf("card %+v", card)
	}
	username := "ada"
	if name, _ := (Member{Username: &username}).Display(); name != "ada" {
		t.Errorf("display %q", name)
	}
	if _, ok := (Member{}).Display(); ok {
		t.Error("no name")
	}
	card.Pos = 1
	card.CustomFieldItems = []CustomFieldItem{{IDCustomField: "f", Value: &value{v: map[string]any{
		"text": "x", "number": json.Number("3")}}}}
	want := `{"id":"c","name":null,"desc":null,"closed":false,"idList":"","idLabels":[],"idMembers":[],` +
		`"start":null,"due":null,"dueComplete":false,"pos":1.0,"url":null,"shortUrl":null,"dateLastActivity":null,` +
		`"attachments":[{"id":"a","name":null,"url":null,"isUpload":true,"bytes":null}],` +
		`"customFieldItems":[{"idCustomField":"f","idValue":null,"value":{"number":3,"text":"x"}}],` +
		`"checklists":[],"comments":[]}`
	if got := marshal(card.stored()); got != want {
		t.Errorf("stored card\n got %s\nwant %s", got, want)
	}
}

func TestMapsLabelColorsAndRejectedCredentials(t *testing.T) {
	for color, want := range map[string]string{"green": "#4bce97", "red_dark": "#f87168", "plaid": ""} {
		if got, _ := labelColor(color); got != want {
			t.Errorf("%s: %q", color, got)
		}
	}
	for message, want := range map[string]Credential{"invalid key": CredentialKey, "invalid token": CredentialToken,
		"expired token": CredentialToken, "": CredentialToken} {
		if got := rejectedCredential(message); got != want {
			t.Errorf("%q: %v", message, got)
		}
	}
}

func TestWritesChecklistsAsTaskLists(t *testing.T) {
	name, write, ship := "Launch *list*", "Write post", "Ship\nit"
	complete, incomplete := "complete", "incomplete"
	checklist := Checklist{Name: &name, CheckItems: []CheckItem{{Name: &write, State: &complete, Pos: 1},
		{Name: &ship, State: &incomplete, Pos: 2}}}
	if got := withChecklists("Body", []Checklist{checklist}); got !=
		"Body\n\n**Launch \\*list\\***\n\n- [x] Write post\n- [ ] Ship it" {
		t.Errorf("%q", got)
	}
}

func TestReadsCustomFieldValues(t *testing.T) {
	field := func(fieldID, kind string) storedField {
		return storedField{ID: fieldID, Name: strings.ToUpper(fieldID), Kind: kind, Options: [][2]string{{"o1", "High"}}}
	}
	board := &boardContext{projectID: id.New(), fields: map[string]storedField{}}
	for _, f := range []storedField{field("list", "list"), field("check", "checkbox"), field("num", "number")} {
		board.fields[f.ID] = f
	}
	option := "o1"
	card := Card{CustomFieldItems: []CustomFieldItem{
		{IDCustomField: "list", IDValue: &option},
		{IDCustomField: "check", Value: &value{v: map[string]any{"checked": "true"}}},
		{IDCustomField: "num", Value: &value{v: map[string]any{"number": "3.5"}}},
		{IDCustomField: "gone", Value: &value{v: map[string]any{"text": "x"}}},
	}}
	want := []taskimport.FieldValue{{Name: "LIST", Value: "High"}, {Name: "CHECK", Value: "yes"},
		{Name: "NUM", Value: "3.5"}}
	if got := customFieldLines(board, card); !reflect.DeepEqual(got, want) {
		t.Errorf("%v", got)
	}
}
