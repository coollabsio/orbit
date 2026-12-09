package billing

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

const (
	secret = "whsec_test"
	now    = int64(1_800_000_000)
)

var event = []byte(`{"id":"evt_1","type":"customer.subscription.updated"}`)

func TestSignatures(t *testing.T) {
	valid := Sign(secret, event, now)
	v1 := valid[strings.Index(valid, ",v1=")+4:]
	rolled := Sign("whsec_rolled", event, now)
	cases := []struct {
		name, header string
		body         []byte
		want         error
	}{
		{"fresh", Sign(secret, event, now-10), event, nil},
		{"five minutes old", Sign(secret, event, now-300), event, nil},
		{"older than five minutes", Sign(secret, event, now-301), event, errSignatureStale},
		{"another secret", Sign("whsec_other", event, now), event, errSignatureMismatch},
		{"another body", valid, []byte("{}"), errSignatureMismatch},
		{"any of several v1", "t=1800000000,v1=" + rolled[strings.Index(rolled, ",v1=")+4:] + ",v0=abcd,v1=" + v1, event, nil},
		{"empty", "", event, errSignatureMalformed},
		{"no timestamp", "v1=" + v1, event, errSignatureMalformed},
		{"no v1", "t=1800000000", event, errSignatureMalformed},
		{"only v0", "t=1800000000,v0=" + v1, event, errSignatureMalformed},
		{"bad timestamp", "t=soon,v1=" + v1, event, errSignatureMalformed},
		{"plus in a hex pair is not hex", "t=1800000000,v1=+" + v1[1:], event, errSignatureMalformed},
	}
	for _, c := range cases {
		if got := VerifySignature(secret, c.header, c.body, now); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestClassify(t *testing.T) {
	const workspace = "01890000-0000-7000-8000-000000000001"
	ws := id.MustParse(workspace)
	cases := []struct {
		method, rest string
		want         check
	}{
		{"POST", "/tasks/abc/comments", check{kind: write, workspaceID: ws}},
		{"PATCH", "", check{kind: write, workspaceID: ws}},
		{"DELETE", "/tasks/abc", check{kind: write, workspaceID: ws}},
		{"PUT", "/pages/abc/favorite", check{kind: write, workspaceID: ws}},
		{"POST", "/tasks/query/extra", check{kind: write, workspaceID: ws}},
		{"POST", "/tasks", check{kind: write, workspaceID: ws}},
		{"POST", "/pages/p1/duplicate", check{kind: write, workspaceID: ws}},
		{"POST", "/pages/trash/empty", check{kind: write, workspaceID: ws}},
		{"POST", "/invitations", check{kind: create, workspaceID: ws, limit: hooks.TrialLimitMembers}},
		{"POST", "/invitations/", check{kind: create, workspaceID: ws, limit: hooks.TrialLimitMembers}},
		{"GET", "/tasks", check{}},
		{"HEAD", "", check{}},
		{"GET", "/pages/abc/collab", check{kind: collab, workspaceID: ws}},
		{"GET", "/tasks/abc/collab", check{kind: collab, workspaceID: ws}},
		{"DELETE", "/invitations/i1", check{}},
		{"POST", "/billing/checkout", check{}},
		{"POST", "/billing/portal", check{}},
		{"DELETE", "", check{}},
		{"DELETE", "/members/m1", check{}},
		{"POST", "/tasks/query", check{}},
		{"POST", "/notifications/n1/read", check{}},
		{"POST", "/chat/conversations/c1/read", check{}},
		{"PUT", "/view-preferences/tasks", check{}},
		{"POST", "/drive/items/i1/view", check{}},
		{"DELETE", "/api-tokens/t1", check{}},
	}
	for _, c := range cases {
		if got := classify(c.method, "/api/v1/workspaces/"+workspace+c.rest); got != c.want {
			t.Errorf("%s %s: got %+v, want %+v", c.method, c.rest, got, c.want)
		}
	}
	// The router decodes the workspace segment, so the guard does too.
	if got := classify("POST", "/api/v1/workspaces/%30"+workspace[1:]+"/tasks"); got.kind != write {
		t.Errorf("an encoded workspace id passed: %+v", got)
	}
	for _, path := range []string{"/api/v1/workspaces", "/api/v1/workspaces/not-an-id/tasks", "/api/v1/auth/login",
		"/api/v1/billing/stripe/webhook"} {
		if got := classify("POST", path); got != (check{}) {
			t.Errorf("POST %s: got %+v", path, got)
		}
	}
}

var trial = config.TrialConfig{Days: 7, Tasks: 50, Pages: 20, Members: 2}

type fixture struct {
	database                    *db.Database
	billing                     *Billing
	auth                        *session.Authenticator
	owner, member, guest, other id.ID
	trialWS, readOnlyWS, paidWS id.ID
}

func setup(t *testing.T, database *db.Database, stripeURL string) fixture {
	t.Helper()
	f := fixture{database: database, auth: session.NewAuthenticator(database, session.CookieMode{})}
	f.billing = New(config.BillingConfig{SecretKey: "sk_test", WebhookSecret: secret,
		Plans: []config.Plan{{Key: "team", PriceID: "price_team"}}, APIBase: stripeURL, Trial: trial},
		database, jobs.NewJobStore(database), "http://orbit.test/")
	f.owner = testdb.User(t, database, "owner@example.com")
	f.member = testdb.User(t, database, "member@example.com")
	f.guest = testdb.User(t, database, "guest@example.com")
	f.other = testdb.User(t, database, "other@example.com")
	f.trialWS = testdb.Workspace(t, database, f.owner, "Trial")
	f.readOnlyWS = testdb.Workspace(t, database, f.owner, "Read-only")
	f.paidWS = testdb.Workspace(t, database, f.owner, "Paid")
	ctx := context.Background()
	exec := func(query string, args ...any) {
		if _, err := database.Pool().ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE workspaces SET trial_started_at = $1 WHERE id = $2", timestamp.Now(), f.trialWS)
	exec("UPDATE workspaces SET trial_started_at = $1 WHERE id = $2", timestamp.Now(), f.paidWS)
	exec("UPDATE workspaces SET trial_started_at = 0 WHERE id = $1", f.readOnlyWS)
	exec("INSERT INTO workspace_subscriptions (workspace_id, stripe_customer_id, stripe_subscription_id, status, "+
		"updated_at) VALUES ($1, 'cus_paid', 'sub_paid', 'active', 1)", f.paidWS)
	for _, ws := range []id.ID{f.trialWS, f.readOnlyWS} {
		testdb.Member(t, database, ws, f.member, "member")
		testdb.Member(t, database, ws, f.guest, "guest")
	}
	return f
}

func TestTrialCapacity(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d1b_bill_", func(t *testing.T, database *db.Database) {
		f := setup(t, database, "http://127.0.0.1:1")
		ctx := context.Background()
		ensure := func(ws id.ID, added int64) error {
			tx, err := database.ImmediateTransaction(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			return ensureTrialCapacity(ctx, tx, trial, ws, hooks.TrialLimitMembers, added)
		}
		// Owner and member hold the 2 seats; the guest does not count.
		var reached *hooks.TrialLimitReached
		if err := ensure(f.trialWS, 1); !errors.As(err, &reached) || reached.Allowed != 2 ||
			reached.Detail() != "The trial allows 2 members. Choose a plan to add more." {
			t.Fatalf("a trial workspace at its limit took one more: %v", err)
		}
		if err := ensure(f.trialWS, 0); err != nil {
			t.Fatalf("adding none was refused: %v", err)
		}
		// A read-only workspace is refused by the guard, and a paid one has no limits.
		for _, ws := range []id.ID{f.readOnlyWS, f.paidWS} {
			if err := ensure(ws, 5); err != nil {
				t.Fatalf("a workspace that is not on a trial was limited: %v", err)
			}
		}
		if _, err := database.Pool().ExecContext(ctx, "DELETE FROM memberships WHERE workspace_id = $1 AND user_id = $2",
			f.trialWS, f.member); err != nil {
			t.Fatal(err)
		}
		if err := ensure(f.trialWS, 1); err != nil {
			t.Fatalf("a free seat was refused: %v", err)
		}
	})
}

func TestGuard(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d1b_bill_", func(t *testing.T, database *db.Database) {
		f := setup(t, database, "http://127.0.0.1:1")
		memberToken := testdb.Session(t, database, f.member)
		guestToken := testdb.Session(t, database, f.guest)
		otherToken := testdb.Session(t, database, f.other)
		var sawReadOnly bool
		handler := f.billing.Guard(f.auth)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawReadOnly = CollabReadOnly(r)
			w.WriteHeader(299)
		}))
		send := func(method string, ws id.ID, rest, token, body string) (int, string) {
			r := httptest.NewRequest(method, "/api/v1/workspaces/"+ws.String()+rest, strings.NewReader(body))
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			var problem struct{ Code string }
			_ = json.Unmarshal(w.Body.Bytes(), &problem)
			return w.Code, problem.Code
		}
		cases := []struct {
			name, method string
			ws           id.ID
			rest, token  string
			body         string
			status       int
			code         string
		}{
			{"member write to read-only", "POST", f.readOnlyWS, "/tasks", memberToken, "{}", 402, "workspace_read_only"},
			{"guest write to read-only", "POST", f.readOnlyWS, "/chat/messages", guestToken, "{}", 402, "workspace_read_only"},
			{"stranger write to read-only", "POST", f.readOnlyWS, "/tasks", otherToken, "{}", 299, ""},
			{"anonymous write to read-only", "POST", f.readOnlyWS, "/tasks", "", "{}", 299, ""},
			{"read of read-only", "GET", f.readOnlyWS, "/tasks", memberToken, "", 299, ""},
			{"checkout of read-only", "POST", f.readOnlyWS, "/billing/checkout", memberToken, "{}", 299, ""},
			{"invitation to read-only", "POST", f.readOnlyWS, "/invitations", memberToken, `{"role":"guest"}`, 402, "workspace_read_only"},
			{"member write to trial", "POST", f.trialWS, "/tasks", memberToken, "{}", 299, ""},
			{"member invitation at trial limit", "POST", f.trialWS, "/invitations", memberToken, `{"role":"member"}`, 402, "trial_limit_reached"},
			{"guest invitation at trial limit", "POST", f.trialWS, "/invitations", memberToken, `{"role":"guest"}`, 299, ""},
			{"stranger invitation at trial limit", "POST", f.trialWS, "/invitations", otherToken, `{}`, 299, ""},
			{"member write to paid", "POST", f.paidWS, "/tasks", memberToken, "{}", 299, ""},
		}
		for _, c := range cases {
			if status, code := send(c.method, c.ws, c.rest, c.token, c.body); status != c.status || code != c.code {
				t.Errorf("%s: got %d %q, want %d %q", c.name, status, code, c.status, c.code)
			}
		}
		for _, c := range []struct {
			ws       id.ID
			readOnly bool
		}{{f.readOnlyWS, true}, {f.trialWS, false}} {
			sawReadOnly = !c.readOnly
			if status, _ := send("GET", c.ws, "/pages/p1/collab", "", ""); status != 299 || sawReadOnly != c.readOnly {
				t.Errorf("collab socket of %s: status %d, read-only %v", c.ws, status, sawReadOnly)
			}
		}
	})
}

// fakeStripe answers GET /v1/subscriptions/{id} with the subscriptions in the map.
func fakeStripe(t *testing.T, subscriptions map[string]string) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := subscriptions[strings.TrimPrefix(r.URL.Path, "/v1/subscriptions/")]
		if r.Method != http.MethodGet || !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"No such subscription"}}`))
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestWebhookQueuesOneSyncThatStoresTheSubscription(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d1b_bill_", func(t *testing.T, database *db.Database) {
		subscriptions := map[string]string{}
		f := setup(t, database, fakeStripe(t, subscriptions))
		ctx := context.Background()
		router := httpx.NewRouter()
		Register(router, f.auth, f.billing)
		deliver := func(body, signature string) int {
			r := httptest.NewRequest("POST", webhookPath, strings.NewReader(body))
			r.Header.Set("Stripe-Signature", signature)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			return w.Code
		}
		ws := f.trialWS.String()
		body := `{"id":"evt_1","type":"customer.subscription.updated","data":{"object":{"id":"sub_new",` +
			`"metadata":{"workspace_id":"` + ws + `"}}}}`
		nowSeconds := time.Now().Unix()
		if status := deliver(body, Sign("whsec_other", []byte(body), nowSeconds)); status != 400 {
			t.Fatalf("a forged event got %d", status)
		}
		if status := deliver(body, Sign(secret, []byte(body), nowSeconds-301)); status != 400 {
			t.Fatalf("a stale event got %d", status)
		}
		for range 2 { // Stripe redelivers: one job only.
			if status := deliver(body, Sign(secret, []byte(body), nowSeconds)); status != 200 {
				t.Fatalf("a signed event got %d", status)
			}
		}
		rows, err := database.Pool().QueryContext(ctx, "SELECT payload_json, workspace_id FROM jobs WHERE kind = $1", SyncJob)
		if err != nil {
			t.Fatal(err)
		}
		var payloads []string
		for rows.Next() {
			var payload, workspace string
			if err := rows.Scan(&payload, &workspace); err != nil {
				t.Fatal(err)
			}
			payloads = append(payloads, payload+" "+workspace)
		}
		rows.Close()
		want := `{"subscription_id":"sub_new","workspace_id":"` + ws + `"} ` + ws
		if len(payloads) != 1 || payloads[0] != want {
			t.Fatalf("queued %q, want one %q", payloads, want)
		}

		subscriptions["sub_new"] = `{"id":"sub_new","customer":"cus_1","status":"active","cancel_at":null,` +
			`"metadata":{"workspace_id":"` + ws + `"},"items":{"data":[{"price":{"id":"price_team"},"current_period_end":1900000000}]}}`
		subscriptions["sub_old"] = `{"id":"sub_old","customer":"cus_1","status":"canceled",` +
			`"metadata":{"workspace_id":"` + ws + `"},"items":{"data":[]}}`
		payload := json.RawMessage(`{"subscription_id":"sub_new","workspace_id":null}`)
		if err := f.billing.sync(ctx, payload); err != nil {
			t.Fatal(err)
		}
		// A late event about an older, cancelled subscription must not lock the workspace.
		if err := f.billing.sync(ctx, json.RawMessage(`{"subscription_id":"sub_old"}`)); err != nil {
			t.Fatal(err)
		}
		s, err := subscription(ctx, database.Pool(), f.trialWS)
		if err != nil {
			t.Fatal(err)
		}
		if s.Status == nil || *s.Status != Active || s.Plan == nil || *s.Plan != "team" ||
			s.CurrentPeriodEnd == nil || *s.CurrentPeriodEnd != 1_900_000_000_000 || s.Access(timestamp.Now(), trial) != Full {
			t.Fatalf("stored %+v", s)
		}
		var audits int
		if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_events WHERE workspace_id = $1 "+
			"AND action = 'billing.subscription_status_changed'", f.trialWS).Scan(&audits); err != nil || audits != 1 {
			t.Fatalf("status change audits: %d %v", audits, err)
		}
		if err := f.billing.sync(ctx, json.RawMessage(`{"subscription_id":"sub_gone"}`)); err == nil {
			t.Fatal("a sync of a subscription Stripe does not know succeeded")
		}
	})
}
