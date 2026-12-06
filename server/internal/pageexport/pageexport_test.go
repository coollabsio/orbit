package pageexport_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/export"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/pageexport"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

const origin = "https://orbit.example"

var png = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89" +
	"\x00\x00\x00\rIDATx\x9cc\xf8\x0f\x00\x00\x01\x01\x00\x05\x18\xd8N\x00\x00\x00\x00IEND\xaeB`\x82")

type fixture struct {
	t        *testing.T
	database *db.Database
	router   *httpx.Router
	owner    string
	ownerID  id.ID
	ws       id.ID
	base     string
}

func setup(t *testing.T, database *db.Database, limits export.Limits) *fixture {
	router := httpx.NewRouter()
	auth := session.NewAuthenticator(database, session.SecureCookies())
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()),
		files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
	store := pagefiles.NewStore(database, uploads)
	pages.Register(router, auth, pages.NewStore(database))
	pagefiles.Register(router, auth, store)
	pageexport.Register(router, auth, pageexport.NewLoader(database), store, origin+"/", limits)
	ownerID := testdb.User(t, database, "owner@example.com")
	ws := testdb.Workspace(t, database, ownerID, "Acme")
	ctx := context.Background()
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := teamspaces.InsertDefault(ctx, tx, ws, ownerID, timestamp.Now()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, database: database, router: router, owner: testdb.Session(t, database, ownerID),
		ownerID: ownerID, ws: ws, base: "/api/v1/workspaces/" + ws.String() + "/pages"}
}

func (f *fixture) member(email string) string {
	userID := testdb.User(f.t, f.database, email)
	testdb.Member(f.t, f.database, f.ws, userID, "member")
	return testdb.Session(f.t, f.database, userID)
}

func (f *fixture) do(token, method, path, contentType string, body io.Reader) *httptest.ResponseRecorder {
	f.t.Helper()
	request := httptest.NewRequest(method, path, body)
	request.Header.Set("Content-Type", contentType)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	f.router.ServeHTTP(response, request)
	return response
}

func (f *fixture) json(token, method, path, body string, status int) map[string]any {
	f.t.Helper()
	response := f.do(token, method, path, "application/json", strings.NewReader(body))
	var decoded map[string]any
	_ = json.Unmarshal(response.Body.Bytes(), &decoded)
	if response.Code != status {
		f.t.Fatalf("%s %s: %d %s", method, path, response.Code, response.Body)
	}
	return decoded
}

func (f *fixture) create(token, body string) string {
	return f.json(token, "POST", f.base, body, 201)["id"].(string)
}

func (f *fixture) setContent(token, page, content string) {
	current := f.json(token, "GET", f.base+"/"+page, "", 200)
	f.json(token, "PATCH", f.base+"/"+page, fmt.Sprintf(`{"expected_version":%v,"content":%s}`,
		current["version"], content), 200)
}

func (f *fixture) upload(token, page, name string, data []byte) string {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, _ := writer.CreateFormFile("file", name)
	part.Write(data)
	writer.Close()
	response := f.do(token, "POST", f.base+"/"+page+"/files", writer.FormDataContentType(), &body)
	if response.Code != 201 {
		f.t.Fatalf("upload: %d %s", response.Code, response.Body)
	}
	var decoded map[string]any
	json.Unmarshal(response.Body.Bytes(), &decoded)
	return decoded["url"].(string)
}

func (f *fixture) uri(page string, children bool) string {
	return fmt.Sprintf("%s/%s/export?format=markdown&children=%v", f.base, page, children)
}

type archive struct {
	disposition string
	names       []string
	files       map[string][]byte
}

func (f *fixture) export(token, page string, children bool) archive {
	f.t.Helper()
	response := f.do(token, "GET", f.uri(page, children), "", nil)
	if response.Code != 200 || response.Header().Get("Content-Type") != "application/zip" ||
		response.Header().Get("Cache-Control") != "no-store" {
		f.t.Fatalf("export: %d %v %s", response.Code, response.Header(), response.Body)
	}
	reader, err := zip.NewReader(bytes.NewReader(response.Body.Bytes()), int64(response.Body.Len()))
	if err != nil {
		f.t.Fatal(err)
	}
	out := archive{disposition: response.Header().Get("Content-Disposition"), files: map[string][]byte{}}
	for _, file := range reader.File {
		r, _ := file.Open()
		data, _ := io.ReadAll(r)
		r.Close()
		out.names = append(out.names, file.Name)
		out.files[file.Name] = data
	}
	return out
}

func (a archive) text(name string) string { return string(a.files[name]) }

func paragraphLink(href, text string) string {
	return `{"type":"paragraph","content":[{"type":"link","href":"` + href + `","content":[{"type":"text","text":"` +
		text + `","styles":{}}]}]}`
}

func run(t *testing.T, limits export.Limits, test func(t *testing.T, f *fixture)) {
	testdb.EachBackendNamed(t, "go_d4_", func(t *testing.T, database *db.Database) {
		test(t, setup(t, database, limits))
	})
}

func contains(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("missing %q in\n%s", part, text)
		}
	}
}

func TestExportsASubtreeAsMarkdownFoldersWithAssetsAndRelativeLinks(t *testing.T) {
	run(t, export.DefaultLimits, func(t *testing.T, f *fixture) {
		o := f.owner
		root := f.create(o, `{"title":"Plan: Q1/Q2"}`)
		notes := f.create(o, `{"title":"Notes","parent_id":"`+root+`"}`)
		f.create(o, `{"title":"notes","parent_id":"`+root+`"}`)
		f.create(o, `{"title":"assets","parent_id":"`+root+`"}`)
		deep := f.create(o, `{"title":"../../etc/passwd","parent_id":"`+notes+`"}`)
		trashed := f.create(o, `{"title":"Old","parent_id":"`+root+`"}`)
		outside := f.create(o, `{"title":"Elsewhere"}`)
		f.json(o, "DELETE", f.base+"/"+trashed+"?expected_version=0", "", 204)
		image := f.upload(o, root, "shot one.png", png)
		otherFile := f.upload(o, outside, "x.png", png)
		if unused := f.upload(o, root, "unused.png", png); unused == image {
			t.Fatal("same file url")
		}
		f.setContent(o, root, `[
			{"type":"heading","props":{"level":2},"content":"Intro"},
			{"type":"image","props":{"url":"`+image+`","name":"shot one.png"}},
			{"type":"file","props":{"url":"`+image+`","name":"again"}},
			{"type":"page","props":{"pageId":"`+notes+`"}},
			{"type":"page","props":{"pageId":"`+outside+`"}},
			{"type":"page","props":{"pageId":"`+trashed+`"}},
			`+paragraphLink("/docs/"+deep, "deep")+`,
			`+paragraphLink("/docs/"+outside, "out")+`,
			{"type":"file","props":{"url":"`+otherFile+`","name":"their file"}},
			`+paragraphLink("https://example.com/x", "web")+`]`)
		f.setContent(o, deep, `[`+paragraphLink("/docs/"+root, "up")+`,{"type":"image","props":{"url":"`+image+`"}}]`)

		a := f.export(o, root, true)
		want := []string{"Plan- Q1-Q2.md", "Plan- Q1-Q2/Notes.md", "Plan- Q1-Q2/Notes/-..-etc-passwd.md",
			"Plan- Q1-Q2/notes (2).md", "Plan- Q1-Q2/assets (2).md", "Plan- Q1-Q2/assets/shot one.png"}
		if fmt.Sprint(a.names) != fmt.Sprint(want) {
			t.Fatalf("names %q", a.names)
		}
		contains(t, a.disposition, `filename="Plan- Q1-Q2.zip"`)
		if !bytes.Equal(a.files["Plan- Q1-Q2/assets/shot one.png"], png) {
			t.Fatal("asset bytes")
		}
		rootMD := a.text("Plan- Q1-Q2.md")
		if !strings.HasPrefix(rootMD, "---\ntitle: \"Plan: Q1/Q2\"\nexported_at: \"") {
			t.Fatalf("front matter:\n%s", rootMD)
		}
		contains(t, rootMD, "\n# Plan: Q1/Q2\n\n## Intro\n",
			"![shot one.png](Plan-%20Q1-Q2/assets/shot%20one.png)",
			"[again](Plan-%20Q1-Q2/assets/shot%20one.png)",
			"[Notes](Plan-%20Q1-Q2/Notes.md)",
			"[Elsewhere]("+origin+"/docs/"+outside+")",
			"*Missing page*",
			"[deep](Plan-%20Q1-Q2/Notes/-..-etc-passwd.md)",
			"[out]("+origin+"/docs/"+outside+")",
			"[their file]("+origin+otherFile+")",
			"[web](https://example.com/x)")
		contains(t, a.text("Plan- Q1-Q2/Notes/-..-etc-passwd.md"), "[up](../../Plan-%20Q1-Q2.md)",
			"![](../assets/shot%20one.png)")

		single := f.export(o, root, false)
		if fmt.Sprint(single.names) != fmt.Sprint([]string{"Plan- Q1-Q2.md", "Plan- Q1-Q2/assets/shot one.png"}) {
			t.Fatalf("single %q", single.names)
		}
		contains(t, single.text("Plan- Q1-Q2.md"), "[Notes]("+origin+"/docs/"+notes+")",
			"[deep]("+origin+"/docs/"+deep+")")
	})
}

func TestDownloadNamesAreASCIIWithAnUTF8Variant(t *testing.T) {
	run(t, export.DefaultLimits, func(t *testing.T, f *fixture) {
		page := f.create(f.owner, `{"title":"Café \"notes\" 🚀"}`)
		a := f.export(f.owner, page, false)
		if a.disposition != `attachment; filename="Caf_ -notes- _.zip"; filename*=UTF-8''Caf%C3%A9%20-notes-%20%F0%9F%9A%80.zip` {
			t.Fatalf("disposition %s", a.disposition)
		}
		if fmt.Sprint(a.names) != "[Café -notes- 🚀.md]" {
			t.Fatalf("names %q", a.names)
		}
		untitled := f.create(f.owner, `{"title":"  "}`)
		a = f.export(f.owner, untitled, false)
		if fmt.Sprint(a.names) != "[Untitled.md]" || !strings.Contains(a.text("Untitled.md"), "\n# Untitled\n") {
			t.Fatalf("untitled %q %s", a.names, a.text("Untitled.md"))
		}
	})
}

func TestExportsFollowPageVisibility(t *testing.T) {
	run(t, export.DefaultLimits, func(t *testing.T, f *fixture) {
		o := f.owner
		member := f.member("member@example.com")
		private := f.create(o, `{"title":"Secret","private":true}`)
		privateChild := f.create(o, `{"title":"Secret child","parent_id":"`+private+`"}`)
		shared := f.create(o, `{"title":"Shared"}`)
		f.create(o, `{"title":"Shared child","parent_id":"`+shared+`"}`)
		f.setContent(o, shared, `[{"type":"page","props":{"pageId":"`+private+`"}}]`)
		if a := f.export(o, private, true); fmt.Sprint(a.names) != "[Secret.md Secret/Secret child.md]" {
			t.Fatalf("owner %q", a.names)
		}
		for _, c := range []struct {
			page     string
			children bool
		}{{private, false}, {private, true}, {privateChild, true}, {id.New().String(), false}} {
			response := f.do(member, "GET", f.uri(c.page, c.children), "", nil)
			if response.Code != 404 || !strings.Contains(response.Body.String(), `"page_not_found"`) {
				t.Errorf("member %v: %d %s", c, response.Code, response.Body)
			}
		}
		a := f.export(member, shared, true)
		if fmt.Sprint(a.names) != "[Shared.md Shared/Shared child.md]" {
			t.Fatalf("member %q", a.names)
		}
		if text := a.text("Shared.md"); !strings.Contains(text, "*Missing page*") || strings.Contains(text, "Secret") {
			t.Fatalf("shared:\n%s", text)
		}
		trashed := f.create(o, `{"title":"Gone"}`)
		f.json(o, "DELETE", f.base+"/"+trashed+"?expected_version=0", "", 204)
		if code := f.do(o, "GET", f.uri(trashed, false), "", nil).Code; code != 404 {
			t.Fatalf("trashed: %d", code)
		}
		outsiderID := testdb.User(t, f.database, "outsider@example.com")
		other := testdb.Workspace(t, f.database, outsiderID, "Other")
		if code := f.do(testdb.Session(t, f.database, outsiderID), "GET", f.uri(shared, false), "", nil).Code; code != 404 {
			t.Fatalf("outsider: %d", code)
		}
		otherURI := "/api/v1/workspaces/" + other.String() + "/pages/" + shared + "/export?format=markdown"
		if code := f.do(o, "GET", otherURI, "", nil).Code; code != 404 {
			t.Fatalf("other workspace: %d", code)
		}
		if code := f.do("", "GET", f.uri(shared, false), "", nil).Code; code != 401 {
			t.Fatalf("anonymous: %d", code)
		}
		if code := f.do(o, "GET", f.base+"/"+shared+"/export?format=pdf", "", nil).Code; code != 400 {
			t.Fatalf("pdf: %d", code)
		}
	})
}

func TestExportsOverTheLimitsAreRefused(t *testing.T) {
	run(t, export.Limits{MaxPages: 2, MaxBytes: 400}, func(t *testing.T, f *fixture) {
		o := f.owner
		root := f.create(o, `{"title":"Root"}`)
		f.create(o, `{"title":"One","parent_id":"`+root+`"}`)
		f.create(o, `{"title":"Two","parent_id":"`+root+`"}`)
		response := f.do(o, "GET", f.uri(root, true), "", nil)
		if response.Code != 413 || !strings.Contains(response.Body.String(), `"export_too_many_pages"`) {
			t.Fatalf("pages: %d %s", response.Code, response.Body)
		}
		f.export(o, root, false)
		image := f.upload(o, root, "big.png", append(append([]byte{}, png...), make([]byte, 512)...))
		f.setContent(o, root, `[{"type":"image","props":{"url":"`+image+`"}}]`)
		response = f.do(o, "GET", f.uri(root, false), "", nil)
		if response.Code != 413 || !strings.Contains(response.Body.String(), `"export_too_large"`) {
			t.Fatalf("bytes: %d %s", response.Code, response.Body)
		}
	})
}
