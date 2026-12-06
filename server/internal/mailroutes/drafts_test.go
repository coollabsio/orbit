package mailroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

type draftsClient struct {
	t      *testing.T
	router *httpx.Router
	token  string
}

func (c draftsClient) do(method, path, contentType string, body io.Reader) (int, http.Header, string) {
	c.t.Helper()
	request := httptest.NewRequest(method, path, body)
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	recorder := httptest.NewRecorder()
	c.router.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Header(), recorder.Body.String()
}

func (c draftsClient) json(method, path, body string) (int, string) {
	c.t.Helper()
	status, _, text := c.do(method, path, "application/json", strings.NewReader(body))
	return status, text
}

var draftsMask = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[0-9a-f]{4}-[0-9a-f]{12}|` +
	`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z`)

// draftsMasked is a response body with its ids and times replaced, to compare the JSON as sent.
func draftsMasked(text string) string { return draftsMask.ReplaceAllString(text, "*") }

func draftsField(t *testing.T, text, name string) string {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatal(err, text)
	}
	got, _ := value[name].(string)
	return got
}

func TestDraftRoutes(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		exec := func(query string, args ...any) {
			t.Helper()
			if _, err := database.Pool().ExecContext(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
		}
		ownerUser := testdb.User(t, database, "owner@example.com")
		workspace := testdb.Workspace(t, database, ownerUser, "Orbit")
		memberUser := testdb.User(t, database, "member@example.com")
		testdb.Member(t, database, workspace, memberUser, "member")
		exec("UPDATE instance_settings SET mail_enabled = 1 WHERE id = 1")
		var owner id.ID
		if err := database.Pool().QueryRowContext(ctx, "SELECT id FROM memberships WHERE user_id = $1", ownerUser).
			Scan(&owner); err != nil {
			t.Fatal(err)
		}
		now := timestamp.Now()
		domain, box, address := id.New(), id.New(), id.New()
		exec("INSERT INTO mail_domains (id, workspace_id, name, status, verify_token, created_at, updated_at) "+
			"VALUES ($1, $2, 'one.test', 'verified', 'token', $3, $3)", domain, workspace, now)
		exec("INSERT INTO mailboxes (id, workspace_id, kind, name, owner_membership_id, status, created_at, updated_at) "+
			"VALUES ($1, $2, 'personal', 'Owner', $3, 'active', $4, $4)", box, workspace, owner, now)
		exec("INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) VALUES ($1, $2, $3)", box, owner, now)
		exec("INSERT INTO mail_addresses (id, domain_id, mailbox_id, local_part, kind, created_at) "+
			"VALUES ($1, $2, $3, 'owner', 'primary', $4)", address, domain, box, now)

		uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()),
			files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
		router := httpx.NewRouter()
		Register(router, &State{Auth: session.NewAuthenticator(database, session.SecureCookies()),
			Mail: mailstore.NewStore(database, uploads, [32]byte{1}), Instance: instance.NewStore(database)})
		ownerClient := draftsClient{t, router, testdb.Session(t, database, ownerUser)}
		memberClient := draftsClient{t, router, testdb.Session(t, database, memberUser)}
		base := "/api/v1/workspaces/" + workspace.String() + "/mail"

		status, created := ownerClient.json("POST", base+"/drafts", `{"mode":"new","from_address_id":"`+
			address.String()+`","to":[" a@b.test ",""],"subject":" Hi ","body_html":"<p>x</p><script>y()</script>"}`)
		if status != http.StatusCreated || draftsMasked(created) != `{"id":"*","mailbox_id":"*","from_address_id":"*",`+
			`"thread_id":null,"parent_message_id":null,"mode":"new","to":["a@b.test"],"cc":[],"bcc":[],"subject":"Hi",`+
			`"body_html":"<p>x</p>","version":1,"files":[],"created_at":"*","updated_at":"*"}` {
			t.Fatal(status, created)
		}
		draft := base + "/drafts/" + draftsField(t, created, "id")
		// A stale version is a 409 that carries the current draft.
		if status, _ := ownerClient.json("PATCH", draft, `{"version":1,"subject":"Two"}`); status != http.StatusOK {
			t.Fatal(status)
		}
		status, conflict := ownerClient.json("PATCH", draft, `{"version":1,"subject":"Three"}`)
		var problem struct {
			Code     string `json:"code"`
			Conflict struct {
				CurrentVersion int64 `json:"current_version"`
				Current        struct {
					Subject string `json:"subject"`
					Version int64  `json:"version"`
				} `json:"current"`
			} `json:"conflict"`
		}
		if err := json.Unmarshal([]byte(conflict), &problem); err != nil || status != http.StatusConflict ||
			problem.Code != "draft_conflict" || problem.Conflict.CurrentVersion != 2 ||
			problem.Conflict.Current.Subject != "Two" {
			t.Fatal(status, conflict)
		}
		if status, body := ownerClient.json("PATCH", draft, `{"version":2,"mode":"draft"}`); status != http.StatusBadRequest {
			t.Fatal(status, body)
		}
		if status, body := memberClient.json("GET", draft, ""); status != http.StatusNotFound ||
			draftsField(t, body, "code") != "mail_not_found" {
			t.Fatal(status, body)
		}
		// A file: uploaded, then served as a download.
		var form bytes.Buffer
		writer := multipart.NewWriter(&form)
		part, _ := writer.CreateFormFile("file", "notes.txt")
		part.Write([]byte("hello"))
		writer.Close()
		status, _, uploaded := ownerClient.do("POST", draft+"/files", writer.FormDataContentType(), &form)
		if status != http.StatusCreated || draftsMasked(uploaded) != `{"id":"*","filename":"notes.txt",`+
			`"content_type":"application/octet-stream","size":5,"content_id":null,"as_link":false,`+
			`"source_attachment_id":null}` {
			t.Fatal(status, uploaded)
		}
		status, header, bytes := ownerClient.do("GET", draft+"/files/"+draftsField(t, uploaded, "id"), "", nil)
		if status != http.StatusOK || bytes != "hello" || header.Get("Content-Type") != "application/octet-stream" ||
			!strings.HasPrefix(header.Get("Content-Disposition"), "attachment; filename=\"notes.txt\"") ||
			header.Get("X-Content-Type-Options") != "nosniff" || header.Get("Cache-Control") != "private, no-store" {
			t.Fatal(status, header, bytes)
		}
		// The composer's settings.
		if status, body := ownerClient.json("GET", base+"/settings/me", ""); status != http.StatusOK ||
			body != `{"undo_send_seconds":10}` {
			t.Fatal(status, body)
		}
		if status, body := ownerClient.json("PUT", base+"/settings/me", `{"undo_send_seconds":7}`); status != 422 ||
			draftsField(t, body, "detail") != "undo_send_seconds" {
			t.Fatal(status, body)
		}
		status, from := ownerClient.json("GET", base+"/from-addresses", "")
		if status != http.StatusOK || !strings.HasPrefix(draftsMasked(from), `[{"address_id":"*","mailbox_id":"*",`+
			`"address":"owner@one.test","display_name":"Owner","signature_html":null,"ready":`) {
			t.Fatal(status, from)
		}
		status, snippet := ownerClient.json("POST", base+"/snippets", `{"name":"Hi"}`)
		if status != http.StatusCreated || draftsMasked(snippet) != `{"id":"*","name":"Hi","body_html":"",`+
			`"created_at":"*","updated_at":"*"}` {
			t.Fatal(status, snippet)
		}
		if status, _ := ownerClient.json("DELETE", draft, ""); status != http.StatusNoContent {
			t.Fatal(status)
		}
	})
}
