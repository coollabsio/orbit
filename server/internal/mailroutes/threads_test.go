package mailroutes

// HTTP-level tests of the thread routes: status codes, problem codes and the JSON as sent. The
// store behavior (search, folders, counts) is tested in package mailstore. The fixture (rr*) is shared with
// content_test.go.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

var rrAppKey = [32]byte{7, 7, 7}

type rrFixture struct {
	t         *testing.T
	ctx       context.Context
	database  *db.Database
	uploads   *files.UploadService
	store     *mailstore.Store
	state     *State
	router    *httpx.Router
	workspace id.ID
	// owner and ann read the shared mailbox; bob is a member who reads none; outsider is not a member.
	owner, ann, bob, outsider id.ID
	tokens                    map[id.ID]string
	annMembership             id.ID
	domain, mailbox, address  id.ID
	base                      string
}

func rrSetup(t *testing.T, database *db.Database) *rrFixture {
	t.Helper()
	f := &rrFixture{t: t, ctx: context.Background(), database: database, tokens: map[id.ID]string{}}
	f.owner = testdb.User(t, database, "owner@example.com")
	f.workspace = testdb.Workspace(t, database, f.owner, "Orbit")
	f.ann = testdb.User(t, database, "ann@example.com")
	testdb.Member(t, database, f.workspace, f.ann, "member")
	f.bob = testdb.User(t, database, "bob@example.com")
	testdb.Member(t, database, f.workspace, f.bob, "member")
	f.outsider = testdb.User(t, database, "outsider@example.com")
	for _, user := range []id.ID{f.owner, f.ann, f.bob, f.outsider} {
		f.tokens[user] = testdb.Session(t, database, user)
	}
	f.exec("UPDATE instance_settings SET mail_enabled = 1 WHERE id = 1")
	now := timestamp.Now()
	f.domain, f.mailbox, f.address = id.New(), id.New(), id.New()
	f.exec("INSERT INTO mail_domains (id, workspace_id, name, status, verify_token, created_at, updated_at) "+
		"VALUES ($1, $2, 'one.test', 'verified', 'token', $3, $3)", f.domain, f.workspace, now)
	f.exec("INSERT INTO mailboxes (id, workspace_id, kind, name, owner_membership_id, status, created_at, "+
		"updated_at) VALUES ($1, $2, 'shared', 'Team', NULL, 'active', $3, $3)", f.mailbox, f.workspace, now)
	f.exec("INSERT INTO mail_addresses (id, domain_id, mailbox_id, local_part, kind, created_at) "+
		"VALUES ($1, $2, $3, 'team', 'primary', $4)", f.address, f.domain, f.mailbox, now)
	f.annMembership = f.membership(f.ann)
	for _, membership := range []id.ID{f.membership(f.owner), f.annMembership} {
		f.exec("INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) VALUES ($1, $2, $3)",
			f.mailbox, membership, now)
	}
	f.uploads = files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()),
		files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
	f.store = mailstore.NewStore(database, f.uploads, rrAppKey)
	f.state = &State{Auth: session.NewAuthenticator(database, session.SecureCookies()), Mail: f.store,
		Instance: instance.NewStore(database), PublicOrigin: "https://orbit.test"}
	f.router = httpx.NewRouter()
	Register(f.router, f.state)
	f.base = "/api/v1/workspaces/" + f.workspace.String() + "/mail"
	return f
}

func (f *rrFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.database.Pool().ExecContext(f.ctx, query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *rrFixture) membership(user id.ID) id.ID {
	f.t.Helper()
	var membership string
	if err := f.database.Pool().QueryRowContext(f.ctx, "SELECT id FROM memberships WHERE workspace_id = $1 "+
		"AND user_id = $2", f.workspace, user).Scan(&membership); err != nil {
		f.t.Fatal(err)
	}
	return id.MustParse(membership)
}

// deliver stores raw as received for the shared mailbox and ingests it: the thread and the message.
func (f *rrFixture) deliver(raw []byte, dmarc mail.DmarcVerdict) (id.ID, id.ID) {
	f.t.Helper()
	ctx := f.ctx
	tx, err := f.database.ImmediateTransaction(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	version, key, err := f.store.Keys().Current(ctx, tx, f.workspace)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatal(err)
	}
	receiptID := id.New()
	sealed, err := mailstore.SealBlob(&key, mailstore.ReceiptAAD(receiptID), raw)
	if err != nil {
		f.t.Fatal(err)
	}
	finalization, err := f.uploads.BeginFinalization(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer finalization.Close()
	prepared, err := finalization.PrepareBytes(ctx, f.workspace, sealed)
	if err != nil {
		f.t.Fatal(err)
	}
	domain := "sender.test"
	auth, _ := jsonx.Marshal(mail.NewAuthOutcome(mail.VerdictPass, mail.VerdictPass, dmarc, &domain, &domain, &domain))
	now := timestamp.Now()
	tx, err = f.database.ImmediateTransaction(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
	if err != nil {
		f.t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	from := "carl@sender.test"
	if err := mailstore.InsertReceipt(ctx, tx, &mailstore.NewReceipt{ID: receiptID, WorkspaceID: f.workspace,
		Source: "smtp", BlobID: blob.ID, KeyVersion: version, RawSha256: hex.EncodeToString(sum[:]),
		Size: int64(len(raw)), MailFrom: &from, PeerIP: "192.0.2.1", Helo: "mx.sender.test", Auth: string(auth)},
		now); err != nil {
		f.t.Fatal(err)
	}
	if err := mailstore.InsertReceiptRecipient(ctx, tx, receiptID, f.address, "team@one.test"); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatal(err)
	}
	outcome, err := f.store.Ingest(ctx, receiptID, timestamp.Now())
	if err != nil || len(outcome.Deliveries) != 1 {
		f.t.Fatalf("ingest: %+v %v", outcome, err)
	}
	return outcome.Deliveries[0].ThreadID, outcome.MessageID
}

type rrReply struct {
	status int
	header http.Header
	body   string
}

func (r rrReply) json(t *testing.T) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(r.body), &value); err != nil {
		t.Fatalf("%v: %s", err, r.body)
	}
	return value
}

func (r rrReply) code(t *testing.T) string {
	t.Helper()
	code, _ := r.json(t)["code"].(string)
	return code
}

// call sends a request as user (the zero id: no session); host is the Host header ("" keeps the default).
func (f *rrFixture) call(user id.ID, method, path, body, host string) rrReply {
	f.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request := httptest.NewRequest(method, path, reader)
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if token, ok := f.tokens[user]; ok {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if host != "" {
		request.Host = host
	}
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, request)
	return rrReply{recorder.Code, recorder.Header(), recorder.Body.String()}
}

func (f *rrFixture) ok(user id.ID, method, path, body string) map[string]any {
	f.t.Helper()
	reply := f.call(user, method, path, body, "")
	if reply.status != http.StatusOK {
		f.t.Fatalf("%s %s: %d %s", method, path, reply.status, reply.body)
	}
	return reply.json(f.t)
}

var rrMask = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[0-9a-f]{4}-[0-9a-f]{12}|` +
	`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z`)

func rrMasked(text string) string { return rrMask.ReplaceAllString(text, "*") }

func rrMail(messageID, subject, body string) []byte {
	return []byte(fmt.Sprintf("From: Carl <carl@sender.test>\r\nTo: Team <team@one.test>\r\nSubject: %s\r\n"+
		"Message-ID: <%s@sender.test>\r\nDate: Thu, 22 Oct 2026 10:00:00 +0000\r\n\r\n%s\r\n", subject, messageID, body))
}

func TestThreadRoutesAnswerAsRust(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rrSetup(t, database)
		thread, _ := f.deliver(rrMail("t1", "Team news", "Hello team."), mail.DmarcVerdictPass)
		path := f.base + "/threads/" + thread.String()

		// The JSON as sent: field names and order of MailThreadSummary and MailMessageView.
		list := f.call(f.ann, "GET", f.base+"/threads", "", "")
		if want := `{"items":[{"id":"*","mailbox_id":"*","subject":"Team news","snippet":"Hello team.",` +
			`"from":[{"name":"Carl","address":"carl@sender.test"}],"last_message_at":"*","last_sent_at":null,` +
			`"message_count":1,"unread":true,"starred":false,"labels":[],"has_attachments":false,` +
			`"folder":"inbox","sent_to":[],"sent_to_more":0}],"cursor":null}`; list.status != http.StatusOK ||
			rrMasked(list.body) != want {
			t.Fatalf("list: %d %s", list.status, list.body)
		}
		detail := f.call(f.ann, "GET", path, "", "")
		if want := `"messages":[{"id":"*","from":{"name":"Carl","address":"carl@sender.test"},"sender":null,` +
			`"reply_to":[],"to":[{"name":"Team","address":"team@one.test"}],"cc":[],"subject":"Team news",` +
			`"sent_at":"*","received_at":"*","body_text":"Hello team.\r\n","has_html":false,"attachments":[],` +
			`"auth":{"spf":"pass","dkim":"pass","dmarc":"pass","aligned_domain":"sender.test"},` +
			`"from_external":true,"external":false,"load_images_default":false,"lookalike_member":null,` +
			`"warning":null,"file_links":[],"delivery":null}]}`; detail.status != http.StatusOK ||
			!strings.HasSuffix(rrMasked(detail.body), want) {
			t.Fatalf("detail: %d %s", detail.status, detail.body)
		}
		me := f.call(f.ann, "GET", f.base+"/me", "", "")
		if want := `{"mailboxes":[{"id":"*","name":"Team","kind":"shared","status":"active",` +
			`"primary_address":"team@one.test","unread":1}],"labels":[],"can_manage":false}`; me.status != http.StatusOK ||
			rrMasked(me.body) != want {
			t.Fatalf("me: %d %s", me.status, me.body)
		}
		counts := f.call(f.ann, "GET", f.base+"/counts", "", "")
		if want := `{"mailboxes":[{"mailbox_id":"*","inbox":1,"archive":0,"spam":0,"trash":0}]}`; rrMasked(counts.body) != want {
			t.Fatalf("counts: %s", counts.body)
		}
		patched := f.ok(f.ann, "PATCH", path, `{"starred":true,"read":true,"folder":"archive"}`)
		if patched["starred"] != true || patched["unread"] != false || patched["folder"] != "archive" {
			t.Fatalf("patch: %v", patched)
		}
		bulk := f.ok(f.ann, "POST", f.base+"/threads/bulk", `{"ids":["`+thread.String()+`"],"restore":false,"folder":"inbox"}`)
		if items, _ := bulk["items"].([]any); len(items) != 1 {
			t.Fatalf("bulk: %v", bulk)
		}
		search := f.ok(f.ann, "GET", f.base+"/search?q="+url.QueryEscape("from:carl is:starred team"), "")
		if items, _ := search["items"].([]any); len(items) != 1 {
			t.Fatalf("search: %v", search)
		}
		relevant := f.ok(f.ann, "GET", f.base+"/search?relevant=true&limit=1&q=team", "")
		if items, _ := relevant["items"].([]any); len(items) != 1 || relevant["cursor"] != nil {
			t.Fatalf("relevant search: %v", relevant)
		}
		if empty := f.ok(f.ann, "GET", f.base+"/search", ""); fmt.Sprint(empty) != "map[cursor:<nil> items:[]]" {
			t.Fatalf("empty search: %v", empty)
		}

		for _, c := range []struct {
			user         id.ID
			method, path string
			body         string
			status       int
			code         string
		}{
			{id.ID{}, "GET", f.base + "/threads", "", 401, "authentication_required"},
			{f.outsider, "GET", f.base + "/threads", "", 404, "mail_not_found"},
			{f.outsider, "GET", path, "", 404, "mail_not_found"},
			{f.bob, "GET", path, "", 404, "mail_not_found"},
			{f.bob, "PATCH", path, `{"starred":true}`, 404, "mail_not_found"},
			{f.ann, "GET", f.base + "/threads/nope", "", 404, "mail_not_found"},
			{f.ann, "GET", "/api/v1/workspaces/nope/mail/threads", "", 404, "mail_not_found"},
			// The query and the body are read before the session.
			{id.ID{}, "GET", f.base + "/threads?folder=sent", "", 400, "invalid_request"},
			{id.ID{}, "GET", f.base + "/threads?unknown=1", "", 400, "invalid_request"},
			{id.ID{}, "PATCH", path, `{"folder":"sent"}`, 400, "invalid_request"},
			{id.ID{}, "POST", f.base + "/threads/bulk", `{"starred":true}`, 400, "invalid_request"},
			{f.ann, "GET", f.base + "/threads?limit=0", "", 422, "validation_failed"},
			{f.ann, "GET", f.base + "/threads?limit=-1", "", 400, "invalid_request"},
			{f.ann, "GET", f.base + "/threads?cursor=garbage", "", 422, "validation_failed"},
			{f.ann, "GET", f.base + "/threads?folder=inbox&sent=true", "", 422, "validation_failed"},
			{f.ann, "GET", f.base + "/threads?mailbox_id=nope", "", 422, "validation_failed"},
			{f.ann, "PATCH", path, `{"folder":"inbox","restore":true}`, 422, "validation_failed"},
			{f.ann, "PATCH", path, `{"add_labels":["nope"]}`, 422, "validation_failed"},
			{f.ann, "POST", f.base + "/threads/bulk", `{"ids":[]}`, 422, "validation_failed"},
			{f.ann, "POST", f.base + "/threads/bulk", `{"ids":["nope"]}`, 422, "validation_failed"},
		} {
			reply := f.call(c.user, c.method, c.path, c.body, "")
			if reply.status != c.status || reply.code(t) != c.code {
				t.Fatalf("%s %s %s: %d %s", c.method, c.path, c.body, reply.status, reply.body)
			}
		}
		// The field of a validation error.
		if detail := f.call(f.ann, "GET", f.base+"/threads?limit=0", "", "").json(t)["detail"]; detail != "limit" {
			t.Fatalf("limit detail: %v", detail)
		}
		f.exec("UPDATE instance_settings SET mail_enabled = 0 WHERE id = 1")
		if reply := f.call(f.ann, "GET", f.base+"/threads", "", ""); reply.status != 403 || reply.code(t) != "mail_disabled" {
			t.Fatalf("mail off: %d %s", reply.status, reply.body)
		}
	})
}
