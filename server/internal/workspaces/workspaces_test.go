package workspaces_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/password"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/workspaces"
)

// The behaviors of the workspace routes, through the router (without the platform middleware).

type response struct {
	status int
	header http.Header
	raw    []byte
}

func (r response) obj(t *testing.T) map[string]any {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal(r.raw, &decoded); err != nil {
		t.Fatalf("%d: %v: %s", r.status, err, r.raw)
	}
	return decoded
}

func (r response) arr(t *testing.T) []any {
	t.Helper()
	var decoded []any
	if err := json.Unmarshal(r.raw, &decoded); err != nil {
		t.Fatalf("%d: %v: %s", r.status, err, r.raw)
	}
	return decoded
}

// client calls the routes as one signed-in user (bearer token), or with a cookie, or anonymously.
type client struct {
	t      *testing.T
	router *httpx.Router
	userID id.ID
	token  string
	cookie string
}

func (c client) do(method, path string, body any) response {
	c.t.Helper()
	var reader *strings.Reader
	switch b := body.(type) {
	case nil:
		reader = strings.NewReader("")
	case string:
		reader = strings.NewReader(b)
	default:
		encoded, err := json.Marshal(b)
		if err != nil {
			c.t.Fatal(err)
		}
		reader = strings.NewReader(string(encoded))
	}
	request := httptest.NewRequest(method, path, reader)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		request.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.cookie != "" {
		request.Header.Set("Cookie", c.cookie)
	}
	recorder := httptest.NewRecorder()
	c.router.ServeHTTP(recorder, request)
	return response{status: recorder.Code, header: recorder.Header(), raw: recorder.Body.Bytes()}
}

type env struct {
	t         *testing.T
	database  *db.Database
	router    *httpx.Router
	store     *workspaces.Store
	outbox    *mailer.Outbox
	owner     client // the root user, an installation admin, owner of the workspace
	anonymous client
	workspace string // the id of the workspace "Orbit"
	base      string // /api/v1/workspaces/<workspace>
}

// newEnv is setup_owner: a root user who owns the workspace "Orbit", made through POST /api/v1/workspaces.
func newEnv(t *testing.T, database *db.Database) *env {
	t.Helper()
	router := httpx.NewRouter()
	store := workspaces.NewStore(database, false)
	passwords, err := password.NewExecutor(password.NewService(), 2)
	if err != nil {
		t.Fatal(err)
	}
	m, outbox := mailer.Recording(database, "https://orbit.test")
	workspaces.Register(router, &workspaces.Routes{
		Auth:         session.NewAuthenticator(database, session.SecureCookies()),
		Store:        store,
		Mailer:       m,
		RateLimits:   testRateLimits(),
		PublicOrigin: "https://orbit.test/",
		Passwords:    passwords,
		Registration: identity.NewThrottler("registration", database),
		Identity:     identity.NewStore(database),
	})
	e := &env{t: t, database: database, router: router, store: store, outbox: outbox,
		anonymous: client{t: t, router: router}}
	e.owner = e.person("owner@example.com")
	e.exec("UPDATE users SET installation_admin = 1 WHERE id = $1", e.owner.userID)
	e.exec("INSERT INTO installation_state (id, initialized, root_user_id) VALUES (1, 1, $1) "+
		"ON CONFLICT (id) DO UPDATE SET initialized = 1, root_user_id = $1", e.owner.userID)
	created := e.owner.do("POST", "/api/v1/workspaces", map[string]any{"name": "Orbit"})
	if created.status != http.StatusCreated {
		t.Fatalf("create workspace: %d %s", created.status, created.raw)
	}
	e.workspace = created.obj(t)["id"].(string)
	e.base = "/api/v1/workspaces/" + e.workspace
	return e
}

// person is create_user: a user with a live session and no membership.
func (e *env) person(email string) client {
	e.t.Helper()
	userID := testdb.User(e.t, e.database, email)
	return client{t: e.t, router: e.router, userID: userID, token: testdb.Session(e.t, e.database, userID)}
}

func (e *env) exec(query string, args ...any) {
	e.t.Helper()
	if _, err := e.database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) scalar(query string, args ...any) any {
	e.t.Helper()
	var value any
	if err := e.database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		e.t.Fatal(err)
	}
	return value
}

func (e *env) count(query string, args ...any) int64 {
	e.t.Helper()
	var n int64
	if err := e.database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// invite is create_invitation: a manual invitation, 201.
func (e *env) invite(inviter client, email, role string) map[string]any {
	e.t.Helper()
	created := inviter.do("POST", e.base+"/invitations", map[string]any{"email": email, "role": role, "delivery": "manual"})
	if created.status != http.StatusCreated {
		e.t.Fatalf("invite %s: %d %s", email, created.status, created.raw)
	}
	return created.obj(e.t)
}

func token(invitation map[string]any) string {
	return strings.SplitN(invitation["url"].(string), "token=", 2)[1]
}

func accept(c client, invitation map[string]any) response {
	return c.do("POST", "/api/v1/workspaces/invitations/accept", map[string]any{"token": token(invitation)})
}

// inviteAndAccept is invite_and_accept.
func (e *env) inviteAndAccept(inviter client, email, role string, recipient client) {
	e.t.Helper()
	if accepted := accept(recipient, e.invite(inviter, email, role)); accepted.status != http.StatusOK {
		e.t.Fatalf("accept %s: %d %s", email, accepted.status, accepted.raw)
	}
}

// members is the member list as the owner sees it.
func (e *env) members() []map[string]any {
	e.t.Helper()
	listed := e.owner.do("GET", e.base+"/members?limit=100", nil)
	if listed.status != http.StatusOK {
		e.t.Fatalf("members: %d %s", listed.status, listed.raw)
	}
	var items []map[string]any
	for _, item := range listed.obj(e.t)["items"].([]any) {
		items = append(items, item.(map[string]any))
	}
	return items
}

func (e *env) memberOf(userID id.ID) map[string]any {
	e.t.Helper()
	for _, item := range e.members() {
		if item["user_id"] == userID.String() {
			return item
		}
	}
	e.t.Fatalf("no member %s", userID)
	return nil
}

func (e *env) ownerMembership() string {
	e.t.Helper()
	for _, item := range e.members() {
		if item["role"] == "owner" {
			return item["id"].(string)
		}
	}
	e.t.Fatal("no owner")
	return ""
}

// addMember inserts a membership row in SQL.
func (e *env) addMember(userID id.ID, role string) id.ID {
	e.t.Helper()
	membershipID := id.New()
	e.exec("INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, 0, 1, 1)", membershipID, e.workspace, userID, role)
	return membershipID
}

func code(t *testing.T, r response) any {
	t.Helper()
	return r.obj(t)["code"]
}

func TestInvitationPreviewIsPublicReadOnlyAndRejectsInactiveTokens(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		const path = "/api/v1/workspaces/invitations/preview"
		for _, state := range []string{"pending", "existing_account", "expired", "accepted_at", "revoked_at", "replaced_at"} {
			email := state + "@example.com"
			if state == "existing_account" {
				e.person(email)
			}
			invitation := e.invite(e.owner, email, "member")
			invitationID := invitation["invitation"].(map[string]any)["id"]
			switch {
			case state == "expired":
				e.exec("UPDATE workspace_invitations SET expires_at = 0 WHERE id = $1", invitationID)
			case strings.HasSuffix(state, "_at"):
				e.exec("UPDATE workspace_invitations SET "+state+" = 1 WHERE id = $1", invitationID)
			}
			for range 2 {
				preview := e.anonymous.do("POST", path, map[string]any{"token": token(invitation)})
				if preview.header.Get("Cache-Control") != "no-store" {
					t.Fatalf("%s: cache-control %q", state, preview.header.Get("Cache-Control"))
				}
				if state == "pending" || state == "existing_account" {
					body := preview.obj(t)
					channels, _ := body["channels"].([]any)
					if preview.status != http.StatusOK || body["email"] != email || body["workspace_name"] != "Orbit" ||
						channels == nil || len(channels) != 0 || len(body) != 3 {
						t.Fatalf("%s: %d %s", state, preview.status, preview.raw)
					}
				} else if preview.status != http.StatusNotFound || code(t, preview) != "invitation_not_found" {
					t.Fatalf("%s: %d %s", state, preview.status, preview.raw)
				}
			}
			if state == "pending" {
				if accepted := accept(e.person(email), invitation); accepted.status != http.StatusOK {
					t.Fatalf("accept after preview: %d %s", accepted.status, accepted.raw)
				}
			}
		}
		for _, unknown := range []string{"unknown", ""} {
			preview := e.anonymous.do("POST", path, map[string]any{"token": unknown})
			if preview.status != http.StatusNotFound || preview.header.Get("Cache-Control") != "no-store" ||
				code(t, preview) != "invitation_not_found" {
				t.Fatalf("%q: %d %s", unknown, preview.status, preview.raw)
			}
		}
	})
}

func TestInvitationAcceptanceEnforcesIdentityAndSingleUse(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		member := e.person("member@example.com")
		wrong := e.person("wrong@example.com")
		invitation := e.invite(e.owner, "MEMBER@example.com", "member")

		mismatch := accept(wrong, invitation)
		if mismatch.status != http.StatusForbidden || code(t, mismatch) != "invitation_email_mismatch" {
			t.Fatalf("mismatch: %d %s", mismatch.status, mismatch.raw)
		}
		accepted := accept(member, invitation)
		body := accepted.obj(t)
		if accepted.status != http.StatusOK || body["created"] != true || body["email_verified"] != false {
			t.Fatalf("accept: %d %s", accepted.status, accepted.raw)
		}
		if verified := e.scalar("SELECT email_verified_at FROM users WHERE id = $1", member.userID); verified != nil {
			t.Fatalf("a manual link verified the email: %v", verified)
		}
		if reused := accept(member, invitation); reused.status != http.StatusNotFound {
			t.Fatalf("reuse: %d %s", reused.status, reused.raw)
		}
		// A workspace the caller is not in looks like one that does not exist.
		real := wrong.do("GET", e.base+"/members", nil)
		unknown := wrong.do("GET", "/api/v1/workspaces/"+id.New().String()+"/members", nil)
		if real.status != http.StatusNotFound || unknown.status != http.StatusNotFound || code(t, real) != code(t, unknown) {
			t.Fatalf("outsider: %d %s / %d %s", real.status, real.raw, unknown.status, unknown.raw)
		}
	})
}

// An emailed invitation proves the address, so accepting it verifies the email; a manual one does not.
func TestEmailedInvitationVerifiesTheEmail(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		recipient := e.person("smtp@example.com")
		sent := e.owner.do("POST", e.base+"/invitations",
			map[string]any{"email": "smtp@example.com", "role": "member", "delivery": "email"})
		if sent.status != http.StatusCreated {
			t.Fatalf("invite: %d %s", sent.status, sent.raw)
		}
		if _, hasURL := sent.obj(t)["url"]; hasURL {
			t.Fatalf("an emailed invitation returned its link: %s", sent.raw)
		}
		messages := e.outbox.Messages()
		if len(messages) != 1 {
			t.Fatalf("outbox: %d messages", len(messages))
		}
		encoded, _ := json.Marshal(messages[0])
		link := string(encoded)
		start := strings.Index(link, "token=")
		if start < 0 {
			t.Fatalf("no link in %s", encoded)
		}
		tokenValue := link[start+len("token="):]
		tokenValue = tokenValue[:strings.IndexFunc(tokenValue, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
		})]
		accepted := recipient.do("POST", "/api/v1/workspaces/invitations/accept", map[string]any{"token": tokenValue})
		if accepted.status != http.StatusOK || accepted.obj(t)["email_verified"] != true {
			t.Fatalf("accept: %d %s", accepted.status, accepted.raw)
		}
		if e.scalar("SELECT email_verified_at FROM users WHERE id = $1", recipient.userID) == nil {
			t.Fatal("the email is not verified")
		}
	})
}

// Inviting the same address twice at once leaves one pending invitation; an expired one cannot be accepted.
func TestInvitationResendAndExpiry(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		expired := e.invite(e.owner, "expired@example.com", "member")
		e.exec("UPDATE workspace_invitations SET expires_at = 1 WHERE id = $1", expired["invitation"].(map[string]any)["id"])
		if accepted := accept(e.person("expired@example.com"), expired); accepted.status != http.StatusNotFound {
			t.Fatalf("expired: %d %s", accepted.status, accepted.raw)
		}

		results := make(chan map[string]any, 2)
		for _, email := range []string{"resend@example.com", "RESEND@example.com"} {
			go func() {
				created := e.owner.do("POST", e.base+"/invitations", map[string]any{"email": email, "role": "member", "delivery": "manual"})
				if created.status != http.StatusCreated {
					results <- nil
					return
				}
				var body map[string]any
				_ = json.Unmarshal(created.raw, &body)
				results <- body
			}()
		}
		first, second := <-results, <-results
		if first == nil || second == nil {
			t.Fatal("a concurrent invitation failed")
		}
		if pending := e.count("SELECT COUNT(*) FROM workspace_invitations WHERE workspace_id = $1 AND normalized_email = "+
			"'resend@example.com' AND accepted_at IS NULL AND revoked_at IS NULL AND replaced_at IS NULL", e.workspace); pending != 1 {
			t.Fatalf("pending: %d", pending)
		}
		recipient := e.person("resend@example.com")
		successes := 0
		for _, invitation := range []map[string]any{first, second} {
			if accept(recipient, invitation).status == http.StatusOK {
				successes++
			}
		}
		if successes != 1 {
			t.Fatalf("successes: %d", successes)
		}
	})
}

func TestOwnersAndAdminsManageMembers(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		admin := e.person("admin@example.com")
		member := e.person("member2@example.com")
		existing := e.person("existing@example.com")
		e.inviteAndAccept(e.owner, "admin@example.com", "admin", admin)

		revoked := e.invite(admin, "member2@example.com", "member")
		revokedID := revoked["invitation"].(map[string]any)["id"].(string)
		if revoke := admin.do("DELETE", e.base+"/invitations/"+revokedID, nil); revoke.status != http.StatusNoContent {
			t.Fatalf("revoke: %d %s", revoke.status, revoke.raw)
		}
		if accepted := accept(member, revoked); accepted.status != http.StatusNotFound {
			t.Fatalf("revoked accept: %d", accepted.status)
		}
		old := e.invite(admin, "member2@example.com", "member")
		replacement := e.invite(admin, "MEMBER2@example.com", "member")
		if accepted := accept(member, old); accepted.status != http.StatusNotFound {
			t.Fatalf("replaced accept: %d", accepted.status)
		}
		if accepted := accept(member, replacement); accepted.status != http.StatusOK {
			t.Fatalf("replacement accept: %d %s", accepted.status, accepted.raw)
		}

		// Accepting while already a member keeps the membership.
		idempotent := e.invite(admin, "existing@example.com", "member")
		existingMembership := e.addMember(existing.userID, "member")
		accepted := accept(existing, idempotent)
		body := accepted.obj(t)
		if accepted.status != http.StatusOK || body["created"] != false || body["membership_id"] != existingMembership.String() {
			t.Fatalf("idempotent accept: %d %s", accepted.status, accepted.raw)
		}

		// The caller is the owner: the owner row is protected, the others are fully manageable.
		for _, item := range e.members() {
			manageable := item["role"] != "owner"
			if item["can_change_role"] != manageable || item["can_remove"] != manageable ||
				item["can_transfer_ownership"] != manageable {
				t.Fatalf("flags: %v", item)
			}
		}
		ownerMembership := e.ownerMembership()
		adminMembership := e.memberOf(admin.userID)["id"].(string)

		protected := e.owner.do("DELETE", e.base+"/members/"+ownerMembership+"?expected_version=0", nil)
		if protected.status != http.StatusConflict || code(t, protected) != "ownership_transfer_required" {
			t.Fatalf("owner removal: %d %s", protected.status, protected.raw)
		}
		if denied := admin.do("DELETE", e.base+"/members/"+ownerMembership+"?expected_version=0", nil); denied.status != http.StatusForbidden {
			t.Fatalf("admin removes owner: %d %s", denied.status, denied.raw)
		}
		transfer := e.owner.do("POST", e.base+"/transfer-ownership",
			map[string]any{"membership_id": adminMembership, "expected_version": 0, "membership_version": 0})
		if transfer.status != http.StatusNoContent {
			t.Fatalf("transfer: %d %s", transfer.status, transfer.raw)
		}
		if removed := admin.do("DELETE", e.base+"/members/"+ownerMembership+"?expected_version=1", nil); removed.status != http.StatusNoContent {
			t.Fatalf("new owner removes the old: %d %s", removed.status, removed.raw)
		}
		if role := e.scalar("SELECT memberships.role FROM workspaces JOIN memberships ON memberships.id = "+
			"workspaces.owner_membership_id WHERE workspaces.id = $1", e.workspace); role != "owner" {
			t.Fatalf("owner pointer role: %v", role)
		}

		if deleted := admin.do("DELETE", e.base+"?expected_version=1", nil); deleted.status != http.StatusNoContent {
			t.Fatalf("delete: %d %s", deleted.status, deleted.raw)
		}
		trash := admin.do("GET", "/api/v1/workspaces/trash", nil).arr(t)
		if len(trash) != 1 || trash[0].(map[string]any)["id"] != e.workspace {
			t.Fatalf("trash: %v", trash)
		}
		if restored := admin.do("POST", e.base+"/restore", map[string]any{"expected_version": 2}); restored.status != http.StatusNoContent {
			t.Fatalf("restore: %d %s", restored.status, restored.raw)
		}
	})
}

func TestMalformedWorkspaceDTOsUseProblemDetails(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		query := e.owner.do("GET", e.base+"/members?limit=not-a-number", nil)
		if query.status != http.StatusBadRequest || query.header.Get("Content-Type") != "application/problem+json" ||
			code(t, query) != "invalid_request" {
			t.Fatalf("query: %d %v %s", query.status, query.header, query.raw)
		}
		unknown := e.owner.do("POST", "/api/v1/workspaces", map[string]any{"name": "Nope", "unexpected": true})
		if unknown.status != http.StatusBadRequest || code(t, unknown) != "invalid_request" {
			t.Fatalf("unknown field: %d %s", unknown.status, unknown.raw)
		}
	})
}

func TestInvitedRegistrationCreatesAnAccountAndASession(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		invitation := e.invite(e.owner, "new@example.com", "member")
		accepted := e.anonymous.do("POST", "/api/v1/workspaces/invitations/accept", map[string]any{
			"token": token(invitation), "email": "NEW@example.com", "display_name": "New User",
			"password": "long enough passphrase",
		})
		if accepted.status != http.StatusCreated {
			t.Fatalf("register: %d %s", accepted.status, accepted.raw)
		}
		cookie := accepted.header.Get("Set-Cookie")
		if !strings.HasPrefix(cookie, "__Host-orbit_session=") {
			t.Fatalf("cookie: %q", cookie)
		}
		maxAge := -1
		for _, part := range strings.Split(cookie, ";") {
			if value, ok := strings.CutPrefix(strings.TrimSpace(part), "Max-Age="); ok {
				if err := json.Unmarshal([]byte(value), &maxAge); err != nil {
					t.Fatal(err)
				}
			}
		}
		const ninetyDays = 90 * 24 * 60 * 60
		if maxAge < ninetyDays-60 || maxAge > ninetyDays {
			t.Fatalf("max-age %d", maxAge)
		}
		body := accepted.obj(t)
		if body["created"] != true || body["email_verified"] != false {
			t.Fatalf("body: %s", accepted.raw)
		}
		var hash string
		var verified *int64
		if err := database.Pool().QueryRowContext(context.Background(), "SELECT password_hash, email_verified_at FROM users "+
			"WHERE normalized_email = 'new@example.com'").Scan(&hash, &verified); err != nil {
			t.Fatal(err)
		}
		if hash == "long enough passphrase" || verified != nil {
			t.Fatalf("stored: %q %v", hash, verified)
		}
		signedIn := client{t: t, router: e.router, cookie: strings.SplitN(cookie, ";", 2)[0]}
		if me := signedIn.do("GET", "/api/v1/workspaces", nil); me.status != http.StatusOK {
			t.Fatalf("session: %d %s", me.status, me.raw)
		}
	})
}

// failInserts is fail_inserts: inserts into table fail.
func (e *env) failInserts(name, table string) {
	e.t.Helper()
	if e.database.Backend() == db.Postgres {
		e.exec("CREATE FUNCTION " + name + "_fn() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fail'; END $$")
		e.exec("CREATE TRIGGER " + name + " BEFORE INSERT ON " + table + " FOR EACH ROW EXECUTE FUNCTION " + name + "_fn()")
		return
	}
	e.exec("CREATE TRIGGER " + name + " BEFORE INSERT ON " + table + " BEGIN SELECT RAISE(ABORT, 'fail'); END")
}

func TestInvitedRegistrationRollsBackWhenTheSessionFails(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		invitation := e.invite(e.owner, "rollback@example.com", "member")
		e.failInserts("fail_invited_session", "sessions")
		failed := e.anonymous.do("POST", "/api/v1/workspaces/invitations/accept", map[string]any{
			"token": token(invitation), "email": "rollback@example.com", "display_name": "Rollback",
			"password": "long enough passphrase",
		})
		if failed.status != http.StatusInternalServerError {
			t.Fatalf("register: %d %s", failed.status, failed.raw)
		}
		if users := e.count("SELECT COUNT(*) FROM users WHERE normalized_email = 'rollback@example.com'"); users != 0 {
			t.Fatalf("users: %d", users)
		}
		if acceptedAt := e.scalar("SELECT accepted_at FROM workspace_invitations WHERE normalized_email = 'rollback@example.com'"); acceptedAt != nil {
			t.Fatalf("accepted_at: %v", acceptedAt)
		}
	})
}

func TestWorkspaceCreationInstallsTheDefaultProjectAndWorkflow(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		created := e.owner.do("POST", "/api/v1/workspaces", map[string]any{"name": "Production"})
		if created.status != http.StatusCreated {
			t.Fatalf("create: %d %s", created.status, created.raw)
		}
		workspaceID := created.obj(t)["id"]
		if projects := e.count("SELECT COUNT(*) FROM projects WHERE workspace_id = $1", workspaceID); projects != 1 {
			t.Fatalf("projects: %d", projects)
		}
		rows, err := database.Pool().QueryContext(context.Background(),
			"SELECT name FROM task_statuses WHERE workspace_id = $1 ORDER BY position", workspaceID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var names []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			names = append(names, name)
		}
		if strings.Join(names, ",") != "Backlog,Todo,In Progress,Done,Cancelled,Duplicate" {
			t.Fatalf("statuses: %v", names)
		}
	})
}

func TestStaleWorkspaceVersionsReturnRefreshMetadataWithoutMutation(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		renamed := e.owner.do("PATCH", e.base, map[string]any{"name": "Fresh", "expected_version": 0})
		if renamed.status != http.StatusOK || renamed.obj(t)["version"] != 1.0 {
			t.Fatalf("rename: %d %s", renamed.status, renamed.raw)
		}
		stale := e.owner.do("PATCH", e.base, map[string]any{"name": "Lost update", "expected_version": 0})
		body := stale.obj(t)
		conflict, _ := body["conflict"].(map[string]any)
		if stale.status != http.StatusConflict || body["code"] != "conflict" || conflict["current_version"] != 1.0 ||
			conflict["refresh"] != e.base {
			t.Fatalf("stale rename: %d %s", stale.status, stale.raw)
		}
		if name := e.scalar("SELECT name FROM workspaces WHERE id = $1", e.workspace); name != "Fresh" {
			t.Fatalf("name: %v", name)
		}

		member := e.person("stale-member@example.com")
		e.inviteAndAccept(e.owner, "stale-member@example.com", "member", member)
		membership := e.base + "/members/" + e.memberOf(member.userID)["id"].(string)
		if changed := e.owner.do("PATCH", membership, map[string]any{"role": "admin", "expected_version": 0}); changed.status != http.StatusNoContent {
			t.Fatalf("role: %d %s", changed.status, changed.raw)
		}
		staleRole := e.owner.do("PATCH", membership, map[string]any{"role": "member", "expected_version": 0})
		if staleRole.status != http.StatusConflict || staleRole.obj(t)["conflict"].(map[string]any)["current_version"] != 1.0 {
			t.Fatalf("stale role: %d %s", staleRole.status, staleRole.raw)
		}
		if deleted := e.owner.do("DELETE", e.base+"?expected_version=0", nil); deleted.status != http.StatusConflict {
			t.Fatalf("stale delete: %d %s", deleted.status, deleted.raw)
		}
	})
}

func TestConcurrentOwnershipTransfersLeaveOneOwner(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		workspaceID, err := id.Parse(e.workspace)
		if err != nil {
			t.Fatal(err)
		}
		first := e.addMember(e.person("owner-a@example.com").userID, "admin")
		second := e.addMember(e.person("owner-b@example.com").userID, "admin")
		results := make(chan error, 2)
		for _, membership := range []id.ID{first, second} {
			go func() {
				results <- e.store.TransferOwnership(context.Background(), workspaceID, membership, e.owner.userID, 0, 0,
					"transfer", nowMillis())
			}()
		}
		succeeded := 0
		for range 2 {
			if <-results == nil {
				succeeded++
			}
		}
		if succeeded != 1 {
			t.Fatalf("succeeded: %d", succeeded)
		}
		if owners := e.count("SELECT COUNT(*) FROM memberships WHERE workspace_id = $1 AND role = 'owner'", e.workspace); owners != 1 {
			t.Fatalf("owners: %d", owners)
		}
		if role := e.scalar("SELECT memberships.role FROM workspaces JOIN memberships ON memberships.id = "+
			"workspaces.owner_membership_id WHERE workspaces.id = $1", e.workspace); role != "owner" {
			t.Fatalf("owner pointer role: %v", role)
		}
	})
}

func TestAnAccountOwnsAtMostTheInstanceLimitOfWorkspaces(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		if limit := e.count("SELECT max_owned_workspaces FROM instance_settings WHERE id = 1"); limit != 10 {
			t.Fatalf("default limit: %d", limit)
		}
		// The admin settings route is another package's; the limit is saved in SQL.
		e.exec("UPDATE instance_settings SET max_owned_workspaces = 3 WHERE id = 1")
		tenant := e.person("tenant@example.com")

		// Concurrent requests cannot pass the limit together: the check runs in the serialized write.
		responses := make(chan response, 6)
		for index := range 6 {
			go func() {
				responses <- tenant.do("POST", "/api/v1/workspaces", map[string]any{"name": "Tenant " + string(rune('0'+index))})
			}()
		}
		var created []map[string]any
		for range 6 {
			r := <-responses
			switch r.status {
			case http.StatusCreated:
				created = append(created, r.obj(t))
			case http.StatusConflict:
				body := r.obj(t)
				if body["code"] != "workspace_limit_reached" || !strings.Contains(body["detail"].(string), "at most 3 workspaces") {
					t.Fatalf("limit: %s", r.raw)
				}
			default:
				t.Fatalf("unexpected %d %s", r.status, r.raw)
			}
		}
		if len(created) != 3 {
			t.Fatalf("created %d", len(created))
		}

		// A workspace in the trash does not count, but restoring it needs a free place again.
		trashed := "/api/v1/workspaces/" + created[0]["id"].(string)
		if deleted := tenant.do("DELETE", trashed+"?expected_version=0", nil); deleted.status != http.StatusNoContent {
			t.Fatalf("delete: %d %s", deleted.status, deleted.raw)
		}
		if replacement := tenant.do("POST", "/api/v1/workspaces", map[string]any{"name": "Replacement"}); replacement.status != http.StatusCreated {
			t.Fatalf("replacement: %d %s", replacement.status, replacement.raw)
		}
		restored := tenant.do("POST", trashed+"/restore", map[string]any{"expected_version": 1})
		if restored.status != http.StatusConflict || code(t, restored) != "workspace_limit_reached" {
			t.Fatalf("restore: %d %s", restored.status, restored.raw)
		}

		// Ownership cannot be handed to an account at the limit.
		membership := e.addMember(tenant.userID, "admin")
		workspaceID, _ := id.Parse(e.workspace)
		err := e.store.TransferOwnership(context.Background(), workspaceID, membership, e.owner.userID, 0, 0, "transfer", nowMillis())
		var limit *workspaces.OwnedWorkspaceLimitError
		if !errorsAs(err, &limit) || limit.Limit != 3 {
			t.Fatalf("transfer: %v", err)
		}

		// Instance admins are not limited.
		for range 4 {
			if r := e.owner.do("POST", "/api/v1/workspaces", map[string]any{"name": "Root"}); r.status != http.StatusCreated {
				t.Fatalf("root create: %d %s", r.status, r.raw)
			}
		}
		// 0 is unlimited.
		e.exec("UPDATE instance_settings SET max_owned_workspaces = 0 WHERE id = 1")
		if r := tenant.do("POST", "/api/v1/workspaces", map[string]any{"name": "Unlimited"}); r.status != http.StatusCreated {
			t.Fatalf("unlimited: %d %s", r.status, r.raw)
		}
	})
}

// The API token routes are another package's: the token row is made in SQL. Removing the member revokes it, and a
// new membership of the same person does not bring it back.
func TestRemovingAMemberRevokesTheirOwnAPITokens(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		projectID := e.scalar("SELECT id FROM projects WHERE workspace_id = $1 AND deleted_at IS NULL ORDER BY created_at LIMIT 1", e.workspace)
		admin := e.person("token-admin@example.com")
		membership := e.addMember(admin.userID, "admin")
		tokenID := id.New()
		hash := make([]byte, 32)
		copy(hash, tokenID.String())
		e.exec("INSERT INTO api_tokens (id, workspace_id, name, token_hash, token_prefix, scopes, created_by, "+
			"created_at, project_id) VALUES ($1, $2, 'Script', $3, 'orb_', 'tasks:read', $4, 1, $5)",
			tokenID, e.workspace, hash, admin.userID, projectID)
		if removed := e.owner.do("DELETE", e.base+"/members/"+membership.String()+"?expected_version=0", nil); removed.status != http.StatusNoContent {
			t.Fatalf("remove: %d %s", removed.status, removed.raw)
		}
		e.addMember(admin.userID, "admin")
		if live := e.count("SELECT COUNT(*) FROM api_tokens WHERE id = $1 AND revoked_at IS NULL", tokenID); live != 0 {
			t.Fatal("the removed member's token is still live")
		}
	})
}
