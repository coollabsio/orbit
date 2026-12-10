package publicapi_test

// The public mail API on the dev mail seed: the owner's personal mailbox (dev@), the
// member's (member@) and a shared one (support@) with sample mail. These follow
// the rules of the token API mail.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mailintake"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/publicapi"
	"github.com/coollabsio/orbit/server/internal/search"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// mailSetup is setup with the dev mail seed and a router whose API has mail.
func mailSetup(t *testing.T, database *db.Database) *fixture {
	t.Helper()
	f := contentSetup(t, database)
	ctx := context.Background()
	if _, err := database.Pool().ExecContext(ctx, "UPDATE users SET installation_admin = 1 WHERE id = $1",
		f.owner.String()); err != nil {
		t.Fatal(err)
	}
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()),
		files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
	store := mailstore.NewStore(database, uploads, [32]byte{9, 9, 9})
	if err := mailintake.SeedMail(ctx, database, store, f.workspace, f.owner, f.member); err != nil {
		t.Fatal(err)
	}
	f.mount(tokenapi.New(database, "http://orbit.test").WithUploads(uploads).WithMail(store).
		WithSearch(search.NewService(database, chat.NewStore(database).WithUploads(uploads), store)))
	return f
}

// mount replaces the fixture's router with one for api.
func (f *fixture) mount(api *tokenapi.TokenApi) {
	f.router = httpx.NewRouter()
	publicapi.Register(f.router, publicapi.Deps{Tokens: apitokens.NewStore(f.database), API: api})
}

// memberToken is a token of the member (members cannot make tokens here, so the owner's token is handed over).
func (f *fixture) memberToken(scopes ...apitokens.Scope) client {
	f.t.Helper()
	ctx := context.Background()
	issued, err := apitokens.NewStore(f.database).Create(ctx, f.workspace, f.owner, "member", apitokens.Projects{All: true},
		scopes, false, nil, "test", timestamp.Now())
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.database.Pool().ExecContext(ctx, "UPDATE api_tokens SET created_by = $1 WHERE id = $2",
		f.member.String(), issued.ID.String()); err != nil {
		f.t.Fatal(err)
	}
	return client{f: f, token: issued.Token}
}

func items(t *testing.T, r response) []map[string]any {
	t.Helper()
	list, ok := r.body["items"].([]any)
	if !ok {
		t.Fatalf("no items: %d %s", r.status, r.raw)
	}
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		out = append(out, item.(map[string]any))
	}
	return out
}

// upload sends one multipart `file` field.
func (c client) upload(path, name, contentType string, content []byte) response {
	c.f.t.Helper()
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	header := make(map[string][]string)
	header["Content-Disposition"] = []string{fmt.Sprintf(`form-data; name="file"; filename=%q`, name)}
	header["Content-Type"] = []string{contentType}
	part, err := writer.CreatePart(header)
	if err != nil {
		c.f.t.Fatal(err)
	}
	_, _ = part.Write(content)
	_ = writer.Close()
	request := httptest.NewRequest("POST", path, &buffer)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+c.token)
	recorder := httptest.NewRecorder()
	c.f.router.ServeHTTP(recorder, request)
	out := response{status: recorder.Code, header: recorder.Header(), raw: recorder.Body.String()}
	if strings.HasPrefix(out.raw, "{") {
		if err := json.Unmarshal([]byte(out.raw), &out.body); err != nil {
			c.f.t.Fatalf("%v: %s", err, out.raw)
		}
	}
	return out
}

func TestMailReadsFollowTheWebAppRules(t *testing.T) {
	eachContentBackend(t, func(t *testing.T, database *db.Database) {
		f := mailSetup(t, database)
		owner := f.token(f.owner, nil, apitokens.MailRead)
		member := f.memberToken(apitokens.MailRead)
		tasksOnly := f.token(f.owner, nil, apitokens.TasksRead)
		bot := f.serviceToken(apitokens.TasksRead)
		m := f.base + "/mail"

		boxes := items(t, owner.call("GET", m+"/mailboxes", ""))
		if len(boxes) != 2 || boxes[0]["primary_address"] != "dev@orbit.test" || boxes[1]["kind"] != "shared" {
			t.Fatalf("owner mailboxes: %v", boxes)
		}
		memberBoxes := items(t, member.call("GET", m+"/mailboxes", ""))
		if len(memberBoxes) != 2 || memberBoxes[0]["primary_address"] != "member@orbit.test" {
			t.Fatalf("member mailboxes: %v", memberBoxes)
		}
		expect(t, tasksOnly.call("GET", m+"/mailboxes", ""), http.StatusForbidden, "insufficient_scope")
		expect(t, bot.call("GET", m+"/mailboxes", ""), http.StatusForbidden, "insufficient_scope")

		threads := items(t, owner.call("GET", m+"/threads?mailbox_id="+boxes[0]["id"].(string), ""))
		if len(threads) == 0 {
			t.Fatal("no threads in dev@")
		}
		thread := threads[0]["id"].(string)
		expect(t, owner.call("GET", m+"/threads/"+thread, ""), http.StatusOK, "")
		// Another member's personal mailbox is not readable: the same 404 as a missing thread.
		expect(t, member.call("GET", m+"/threads/"+thread, ""), http.StatusNotFound, "not_found")
		expect(t, owner.call("GET", m+"/threads/bad", ""), http.StatusNotFound, "not_found")
		expect(t, owner.call("GET", m+"/threads?folder=bogus", ""), http.StatusBadRequest, "invalid_request")
		page := owner.call("GET", m+"/threads?limit=1", "")
		if len(items(t, page)) != 1 || page.body["next_cursor"] == nil {
			t.Fatalf("first page: %s", page.raw)
		}

		long := owner.call("GET", m+"/search?q="+strings.Repeat("x", 1001), "")
		expect(t, long, http.StatusBadRequest, "invalid_request")
		if long.body["detail"] != "q must be at most 1,000 bytes" {
			t.Fatalf("long query: %s", long.raw)
		}
		found := items(t, owner.call("GET", m+"/search?q=invoice", ""))
		if len(found) != 1 {
			t.Fatalf("search: %v", found)
		}
		detail := owner.call("GET", m+"/threads/"+found[0]["id"].(string), "")
		attachments := detail.body["messages"].([]any)[0].(map[string]any)["attachments"].([]any)
		attachment := attachments[0].(map[string]any)["id"].(string)
		download := owner.call("GET", m+"/attachments/"+attachment, "")
		if download.status != http.StatusOK || !strings.HasPrefix(download.raw, "%PDF") ||
			download.header.Get("Content-Type") != "application/octet-stream" ||
			download.header.Get("Content-Disposition") !=
				`attachment; filename="invoice-2041.pdf"; filename*=UTF-8''invoice-2041.pdf` ||
			download.header.Get("Cache-Control") != "private, no-store" {
			t.Fatalf("download: %d %v %q", download.status, download.header, download.raw)
		}
		expect(t, member.call("GET", m+"/attachments/"+attachment, ""), http.StatusNotFound, "not_found")

		mailBot := f.mailServiceToken()
		expect(t, mailBot.call("GET", m+"/mailboxes", ""), http.StatusNotFound, "not_found")
	})
}

// mailServiceToken is a service-account token with the mail scopes, which the token form refuses; one made
// another way still gets no mail.
func (f *fixture) mailServiceToken() client {
	f.t.Helper()
	plain := f.serviceToken(apitokens.TasksRead)
	if _, err := f.database.Pool().ExecContext(context.Background(),
		"UPDATE api_tokens SET scopes = 'mail:read mail:write' WHERE service_account_id IS NOT NULL"); err != nil {
		f.t.Fatal(err)
	}
	return plain
}

func TestMailDraftsAreSentHeldAndUndone(t *testing.T) {
	eachContentBackend(t, func(t *testing.T, database *db.Database) {
		f := mailSetup(t, database)
		writer := f.token(f.owner, nil, apitokens.MailRead, apitokens.MailWrite)
		reader := f.token(f.owner, nil, apitokens.MailRead)
		member := f.memberToken(apitokens.MailRead, apitokens.MailWrite)
		m := f.base + "/mail"
		expect(t, writer.call("PUT", m+"/settings", `{"undo_send_seconds":30}`), http.StatusOK, "")
		invalid := writer.call("PUT", m+"/settings", `{"undo_send_seconds":7}`)
		expect(t, invalid, http.StatusUnprocessableEntity, "validation_failed")
		if _, ok := invalid.body["errors"].(map[string]any)["undo_send_seconds"]; !ok {
			t.Fatalf("settings: %s", invalid.raw)
		}

		address := items(t, writer.call("GET", m+"/from-addresses", ""))[0]["address_id"].(string)
		created := writer.call("POST", m+"/drafts", fmt.Sprintf(
			`{"mode":"new","from_address_id":%q,"to":["member@orbit.test"],"subject":"Hello"}`, address))
		expect(t, created, http.StatusCreated, "")
		draft := created.body["id"].(string)
		expect(t, reader.call("POST", m+"/drafts", `{"mode":"new"}`), http.StatusForbidden, "insufficient_scope")
		expect(t, member.call("GET", m+"/drafts/"+draft, ""), http.StatusNotFound, "not_found")

		files := m + "/drafts/" + draft + "/files"
		notImage := writer.upload(files+"?inline=true", "a.txt", "text/plain", []byte("text"))
		expect(t, notImage, http.StatusUnprocessableEntity, "inline_not_image")
		if notImage.body["title"] != "Unprocessable Entity" {
			t.Fatalf("inline: %s", notImage.raw)
		}
		attached := writer.upload(files, "a.txt", "text/plain", []byte("text"))
		expect(t, attached, http.StatusCreated, "")
		linked := writer.call("PATCH", files+"/"+attached.body["id"].(string), `{"as_link":true}`)
		if linked.status != http.StatusOK || linked.body["as_link"] != true {
			t.Fatalf("as link: %s", linked.raw)
		}

		sent := writer.call("POST", m+"/drafts/"+draft+"/send", "")
		expect(t, sent, http.StatusOK, "")
		outbound := sent.body["outbound"].(map[string]any)
		if outbound["status"] != "held" || outbound["scheduled"] != false {
			t.Fatalf("sent: %s", sent.raw)
		}
		// A second send returns the same message.
		again := writer.call("POST", m+"/drafts/"+draft+"/send", " \n")
		if again.body["outbound"].(map[string]any)["id"] != outbound["id"] {
			t.Fatalf("second send: %s", again.raw)
		}
		version := num(writer.call("GET", m+"/drafts/"+draft, "").body["version"])
		busy := writer.call("PATCH", m+"/drafts/"+draft, `{"version":`+version+`,"subject":"Changed"}`)
		expect(t, busy, http.StatusConflict, "")
		outbox := items(t, reader.call("GET", m+"/outbound?view=outbox", ""))
		if len(outbox) != 1 || outbox[0]["draft_id"] != draft {
			t.Fatalf("outbox: %v", outbox)
		}
		bad := reader.call("GET", m+"/outbound?view=later", "")
		expect(t, bad, http.StatusBadRequest, "invalid_request")
		if bad.body["detail"] != "view must be `scheduled` or `outbox`" {
			t.Fatalf("view: %s", bad.raw)
		}
		cancel := m + "/outbound/" + outbound["id"].(string) + "/cancel"
		expect(t, member.call("POST", cancel, ""), http.StatusNotFound, "not_found")
		back := writer.call("POST", cancel, "")
		if back.status != http.StatusOK || back.body["id"] != draft {
			t.Fatalf("cancel: %s", back.raw)
		}
		expect(t, writer.call("POST", cancel, ""), http.StatusConflict, "already_sent")

		expect(t, writer.call("POST", m+"/drafts/"+draft+"/send", `{"scheduled_at":"tomorrow"}`),
			http.StatusBadRequest, "invalid_request")
		expect(t, writer.call("DELETE", m+"/drafts/"+draft, ""), http.StatusNoContent, "")
		expect(t, writer.call("GET", m+"/drafts/"+draft, ""), http.StatusNotFound, "not_found")
	})
}

func TestMailRefusalsKeepTheWebAppCodes(t *testing.T) {
	eachContentBackend(t, func(t *testing.T, database *db.Database) {
		f := mailSetup(t, database)
		owner := f.token(f.owner, nil, apitokens.MailRead, apitokens.MailWrite)
		member := f.memberToken(apitokens.MailRead, apitokens.MailWrite)
		m := f.base + "/mail"

		// Labels need a creator who manages mail.
		denied := member.call("POST", m+"/labels", `{"name":"Mine","color":"#000000"}`)
		expect(t, denied, http.StatusForbidden, "mail_forbidden")
		if denied.body["title"] != "Forbidden" {
			t.Fatalf("label: %s", denied.raw)
		}
		expect(t, owner.call("POST", m+"/labels", `{"name":"Clients","color":"#aabbcc"}`), http.StatusCreated, "")
		expect(t, owner.call("POST", m+"/labels", `{"name":"Clients","color":"#aabbcc"}`), http.StatusConflict, "")
		expect(t, owner.call("POST", m+"/labels", `{"name":"Clients"}`), http.StatusBadRequest, "invalid_request")

		contacts := owner.call("GET", m+"/contacts?q="+strings.Repeat("x", 321), "")
		expect(t, contacts, http.StatusBadRequest, "invalid_request")
		if contacts.body["detail"] != "q must be at most 320 bytes" {
			t.Fatalf("contacts: %s", contacts.raw)
		}

		if _, err := database.Pool().ExecContext(context.Background(),
			"UPDATE instance_settings SET mail_enabled = 0 WHERE id = 1"); err != nil {
			t.Fatal(err)
		}
		off := owner.call("GET", m+"/mailboxes", "")
		expect(t, off, http.StatusForbidden, "mail_disabled")
		if off.body["detail"] != "Mail is off on this Orbit server. An instance admin can turn it on." {
			t.Fatalf("mail off: %s", off.raw)
		}

		// A server without mail answers every mail route as a missing resource.
		f.mount(tokenapi.New(database, "http://orbit.test"))
		expect(t, owner.call("GET", m+"/mailboxes", ""), http.StatusNotFound, "not_found")
	})
}
