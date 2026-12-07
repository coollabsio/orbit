package mailinbound

// Tests the ProviderIntake behavior at the intake's own API (the webhook
// routes that call it are in mailroutes): routing and rejection lists, the Resend and PostShiba fetches, the size
// limit and the Mailgun token memory.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/imageproxy"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mail/inbound"
	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

const (
	deliveryMax  = 64 * 1024
	resendKey    = "re_test"
	postshibaKey = "ps_test"
)

// deliveryFixture is a workspace with the verified domains one.test and two.test (both on the SMTP route) and
// the shared mailbox Box (box@one.test primary, box@two.test alias).
type deliveryFixture struct {
	t         *testing.T
	ctx       context.Context
	database  *db.Database
	store     *mailstore.Store
	intake    *ProviderIntake
	owner     id.ID
	workspace id.ID
	one, two  id.ID
	primary   id.ID
}

func deliverySetup(t *testing.T, database *db.Database) *deliveryFixture {
	t.Helper()
	f := &deliveryFixture{t: t, ctx: context.Background(), database: database}
	mutations := files.NewAttachmentMutationCoordinator()
	blobs := files.NewTieredBlobStore(files.NewLocalBlobStore(t.TempDir()), files.NewObjectStorage(), mutations)
	uploads := files.NewUploadService(database, blobs, mutations, files.DefaultUploadLimits())
	f.store = mailstore.NewStore(database, uploads, [32]byte{7})
	auth, err := mail.AuthenticatorWithStaticDns(mail.NewStaticDns())
	if err != nil {
		t.Fatal(err)
	}
	f.intake = NewProviderIntake(f.store, deliveryMax, auth, maildns.FixedHostname("mx.orbit.test"))
	f.owner = testdb.User(t, database, "owner@example.com")
	f.workspace = testdb.Workspace(t, database, f.owner, "Orbit")
	var membership string
	if err := database.Pool().QueryRowContext(f.ctx, "SELECT id FROM memberships WHERE user_id = $1",
		f.owner).Scan(&membership); err != nil {
		t.Fatal(err)
	}
	now := timestamp.Now()
	f.one, f.two, f.primary = id.New(), id.New(), id.New()
	mailbox := id.New()
	for _, domain := range []struct {
		id   id.ID
		name string
	}{{f.one, "one.test"}, {f.two, "two.test"}} {
		f.exec("INSERT INTO mail_domains (id, workspace_id, name, status, verify_token, created_at, updated_at) "+
			"VALUES ($1, $2, $3, 'verified', 'token', $4, $5)", domain.id, f.workspace, domain.name, now, now)
	}
	f.exec("INSERT INTO mailboxes (id, workspace_id, kind, name, owner_membership_id, status, created_at, "+
		"updated_at) VALUES ($1, $2, 'shared', 'Box', NULL, 'active', $3, $4)", mailbox, f.workspace, now, now)
	f.exec("INSERT INTO mail_addresses (id, domain_id, mailbox_id, local_part, kind, created_at) "+
		"VALUES ($1, $2, $3, 'box', 'primary', $4)", f.primary, f.one, mailbox, now)
	f.exec("INSERT INTO mail_addresses (id, domain_id, mailbox_id, local_part, kind, created_at) "+
		"VALUES ($1, $2, $3, 'box', 'alias', $4)", id.New(), f.two, mailbox, now)
	f.exec("INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) VALUES ($1, $2, $3)",
		mailbox, membership, now)
	return f
}

func (f *deliveryFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.database.Pool().ExecContext(f.ctx, query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

// provider adds a provider of kind (of workspace, nil: the instance's) and routes domains to it.
func (f *deliveryFixture) provider(kind mailstore.ProviderKind, workspace *id.ID,
	domains ...id.ID) *mailstore.MailProvider {
	f.t.Helper()
	providerID, now := id.New(), timestamp.Now()
	f.exec("INSERT INTO mail_providers (id, workspace_id, kind, name, secrets, settings, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, '{}', $6, $7)", providerID, workspace, string(kind), string(kind),
		[]byte{0}, now, now)
	for _, domain := range domains {
		f.exec("UPDATE mail_domains SET provider_id = $1 WHERE id = $2", providerID, domain)
	}
	return &mailstore.MailProvider{ID: providerID, WorkspaceID: workspace, Kind: kind, Name: string(kind)}
}

type rejection struct{ workspace, recipient, reason string }

func (f *deliveryFixture) rejected() []rejection {
	f.t.Helper()
	rows, err := f.database.Pool().QueryContext(f.ctx, "SELECT COALESCE(workspace_id, ''), recipient, reason "+
		"FROM mail_rejected_deliveries ORDER BY recipient")
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []rejection
	for rows.Next() {
		var r rejection
		if err := rows.Scan(&r.workspace, &r.recipient, &r.reason); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

// receipts is the source and auth JSON of each stored receipt.
func (f *deliveryFixture) receipts() [][2]string {
	f.t.Helper()
	rows, err := f.database.Pool().QueryContext(f.ctx, "SELECT source, auth FROM mail_receipts ORDER BY id")
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var r [2]string
		if err := rows.Scan(&r[0], &r[1]); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func (f *deliveryFixture) lastError(provider *mailstore.MailProvider) *string {
	f.t.Helper()
	var lastError *string
	if err := f.database.Pool().QueryRowContext(f.ctx, "SELECT last_error FROM mail_providers WHERE id = $1",
		provider.ID).Scan(&lastError); err != nil {
		f.t.Fatal(err)
	}
	return lastError
}

func testMail(to, body string) string {
	return "Received-SPF: pass (provider) envelope-from=\"ann@sender.example\";\r\n" +
		"Received: from mx.sender.example by mx.provider.example;\r\n" +
		"From: Ann <ann@sender.example>\r\nTo: " + to + "\r\nSubject: Hello\r\n" +
		"Message-ID: <" + body + "@sender.example>\r\nDate: Thu, 29 Oct 2026 10:00:00 +0000\r\n\r\n" + body + "\r\n"
}

func sender() *string {
	from := "ann@sender.example"
	return &from
}

func TestOnlyRoutedRecipientsAreStoredAndTheOthersListedAsRejected(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d7b_proxy_", func(t *testing.T, database *db.Database) {
		f := deliverySetup(t, database)
		provider := f.provider(mailstore.ProviderKindCloudflare, nil, f.one) // two.test stays on SMTP
		result := f.intake.Deliver(f.ctx, provider, inbound.Delivery{
			Raw:        []byte(testMail("box@one.test", "routed")),
			MailFrom:   sender(),
			Recipients: []string{"box@one.test", "BOX@one.test", "nobody@one.test", "box@two.test"},
		}, timestamp.Now())
		if result != stored(1, 2) {
			t.Fatalf("%+v", result)
		}
		ws := f.workspace.String()
		want := []rejection{{ws, "box@two.test", "wrong_route"}, {ws, "nobody@one.test", "unknown_address"}}
		if got := f.rejected(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
			t.Fatalf("rejected %+v", got)
		}
		receipts := f.receipts()
		if len(receipts) != 1 || receipts[0][0] != "cloudflare" {
			t.Fatalf("receipts %+v", receipts)
		}
		if f.lastError(provider) != nil {
			t.Fatalf("last_error %q", *f.lastError(provider))
		}

		// no recipient can take it: the first reason and its address, and nothing stored
		result = f.intake.Deliver(f.ctx, provider, inbound.Delivery{
			Raw: []byte(testMail("typo@one.test", "nobody")), MailFrom: sender(),
			Recipients: []string{"typo@one.test"},
		}, timestamp.Now())
		if result != (DeliveryResult{Kind: DeliveryNothingDeliverable,
			Reason: mailstore.RejectReasonUnknownAddress, Recipient: "typo@one.test"}) {
			t.Fatalf("%+v", result)
		}
		if text := RejectText(result.Reason, result.Recipient); text != "<typo@one.test>: no such mailbox" {
			t.Fatal(text)
		}
		if len(f.receipts()) != 1 || len(f.rejected()) != 3 {
			t.Fatal("a message nobody can take was stored, or its rejection not listed")
		}
	})
}

// A workspace provider cannot fill another workspace's list.
func TestAWorkspaceProviderCannotFillAnotherWorkspacesList(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d7b_proxy_", func(t *testing.T, database *db.Database) {
		f := deliverySetup(t, database)
		other := testdb.Workspace(t, database, f.owner, "Other")
		provider := f.provider(mailstore.ProviderKindCloudflare, &other)
		result := f.intake.Deliver(f.ctx, provider, inbound.Delivery{
			Raw: []byte(testMail("box@one.test", "spam")), MailFrom: sender(),
			Recipients: []string{"box@one.test"},
		}, timestamp.Now())
		if result.Kind != DeliveryNothingDeliverable || result.Reason != mailstore.RejectReasonWrongRoute {
			t.Fatalf("%+v", result)
		}
		got := f.rejected()
		if len(got) != 1 || got[0].workspace != other.String() {
			t.Fatalf("the rejection is listed in %+v, not in the provider's workspace", got)
		}
	})
}

func TestAMessageOverTheLimitIsTooLargeAndNoted(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d7b_proxy_", func(t *testing.T, database *db.Database) {
		f := deliverySetup(t, database)
		provider := f.provider(mailstore.ProviderKindCloudflare, nil, f.one)
		raw := testMail("box@one.test", strings.Repeat("x", deliveryMax))
		result := f.intake.Deliver(f.ctx, provider, inbound.Delivery{Raw: []byte(raw), MailFrom: sender(),
			Recipients: []string{"box@one.test"}}, timestamp.Now())
		if result.Kind != DeliveryTooLarge {
			t.Fatalf("%+v", result)
		}
		if lastError := f.lastError(provider); lastError == nil || *lastError != "message over the size limit" {
			t.Fatalf("last_error %v", lastError)
		}
		if len(f.receipts()) != 0 {
			t.Fatal("stored")
		}
	})
}

// fakeProviders is one local server for every provider host (without SNS and S3).
func fakeProviders(t *testing.T) *imageproxy.SafeFetch {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /emails/receiving/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+resendKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		url := map[string]string{
			"private":  "https://127.0.0.1:9/raw",
			"ten":      "https://10.0.0.1/raw",
			"metadata": "https://download.test/to-metadata",
			"broken":   "https://download.test/broken",
		}[r.PathValue("id")]
		if url == "" {
			url = "https://download.test/raw/1"
		}
		w.Write([]byte(`{"object":"email","id":"` + r.PathValue("id") + `","raw":{"download_url":"` + url +
			`","expires_at":"2026-10-30T12:00:00Z"}}`))
	})
	mux.HandleFunc("GET /api/v1/inboxes/{inbox}/inbound_messages/{id}", func(w http.ResponseWriter,
		r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+postshibaKey || r.PathValue("inbox") != "PqRzMn" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.PathValue("id") {
		case "broken":
			w.WriteHeader(http.StatusInternalServerError)
		case "masked":
			w.Write([]byte(`{"id":"masked","raw":null}`))
		case "large":
			raw := strings.NewReplacer("\r", `\r`, "\n", `\n`, `"`, `\"`).Replace(testMail("box@one.test",
				strings.Repeat("x", deliveryMax)))
			w.Write([]byte(`{"id":"large","inbox_id":"PqRzMn","raw":"` + raw + `"}`))
		default:
			raw := strings.NewReplacer("\r", `\r`, "\n", `\n`, `"`, `\"`).Replace(testMail("box@one.test", "postshiba"))
			w.Write([]byte(`{"id":"x","inbox_id":"PqRzMn","raw":"` + raw + `"}`))
		}
	})
	mux.HandleFunc("GET /raw/1", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(testMail("box@one.test", "resend")))
	})
	mux.HandleFunc("GET /broken", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("GET /to-metadata", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://169.254.169.254/latest/")
		w.WriteHeader(http.StatusFound)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	address := strings.TrimPrefix(server.URL, "http://")
	return imageproxy.SafeFetchWithTestHosts(map[string]string{"api.resend.com": address,
		"app.postshiba.com": address, "download.test": address})
}

func TestResendFetchesAndStoresTheRawMessageFromPublicProviderHostsOnly(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d7b_proxy_", func(t *testing.T, database *db.Database) {
		f := deliverySetup(t, database)
		f.intake.WithFetch(fakeProviders(t))
		provider := f.provider(mailstore.ProviderKindResend, nil, f.one)
		event := func(emailID string) inbound.ResendEvent {
			return inbound.ResendEvent{EmailID: emailID, Recipients: []string{"box@one.test"}, MailFrom: sender()}
		}
		for emailID, want := range map[string]string{
			"broken":   "Resend download: the host answered 500",
			"private":  "Resend download: the URL names a target that is not public",
			"ten":      "Resend download: the URL names a target that is not public",
			"metadata": "Resend download: the host answered 302", // a provider fetch follows no redirect
		} {
			result := f.intake.ReceiveResend(f.ctx, provider, resendKey, event(emailID), timestamp.Now())
			if result != temporary(want) {
				t.Errorf("%s: %+v", emailID, result)
			}
			if lastError := f.lastError(provider); lastError == nil || *lastError != want {
				t.Errorf("%s: last_error %v", emailID, lastError)
			}
		}
		if len(f.receipts()) != 0 {
			t.Fatal("a failed fetch stored a message")
		}
		result := f.intake.ReceiveResend(f.ctx, provider, "wrong-key", event("56761188"), timestamp.Now())
		if result != temporary("Resend API: the host answered 401") {
			t.Fatalf("%+v", result)
		}
		result = f.intake.ReceiveResend(f.ctx, provider, resendKey, event("56761188"), timestamp.Now())
		if result != stored(1, 0) {
			t.Fatalf("%+v", result)
		}
		if receipts := f.receipts(); len(receipts) != 1 || receipts[0][0] != "resend" {
			t.Fatalf("%+v", receipts)
		}
		if f.lastError(provider) != nil {
			t.Fatal("a stored message leaves the last error")
		}
	})
}

func TestPostshibaStoresTheRawMessageOrAsksForItAgain(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d7b_proxy_", func(t *testing.T, database *db.Database) {
		f := deliverySetup(t, database)
		f.intake.WithFetch(fakeProviders(t))
		provider := f.provider(mailstore.ProviderKindPostshiba, nil, f.one)
		event := func(messageID string) inbound.PostshibaEvent {
			return inbound.PostshibaEvent{MessageID: messageID, InboxID: "PqRzMn",
				Recipients: []string{"box@one.test"}, MailFrom: sender(),
				Spf: &mail.ProviderSpf{Verdict: mail.VerdictPass, Domain: "sender.example"}}
		}
		for messageID, want := range map[string]string{
			"masked": "PostShiba API: no raw message (the API key must belong to a team admin)",
			"broken": "PostShiba API: the host answered 500",
		} {
			if result := f.intake.ReceivePostshiba(f.ctx, provider, postshibaKey, event(messageID),
				timestamp.Now()); result != temporary(want) {
				t.Errorf("%s: %+v", messageID, result)
			}
		}
		if len(f.receipts()) != 0 {
			t.Fatal("stored without the raw message")
		}
		if result := f.intake.ReceivePostshiba(f.ctx, provider, postshibaKey, event("GxTyVu"),
			timestamp.Now()); result != stored(1, 0) {
			t.Fatalf("%+v", result)
		}
		receipts := f.receipts()
		if len(receipts) != 1 || receipts[0][0] != "postshiba" || !strings.Contains(receipts[0][1], `"spf":"pass"`) {
			t.Fatalf("%+v", receipts)
		}
	})
}

// A PostShiba message over the limit is noted on the provider, as for every other provider.
func TestAPostshibaMessageOverTheLimitIsNoted(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d7b_proxy_", func(t *testing.T, database *db.Database) {
		f := deliverySetup(t, database)
		f.intake.WithFetch(fakeProviders(t))
		provider := f.provider(mailstore.ProviderKindPostshiba, nil, f.one)
		result := f.intake.ReceivePostshiba(f.ctx, provider, postshibaKey, inbound.PostshibaEvent{MessageID: "large",
			InboxID: "PqRzMn", Recipients: []string{"box@one.test"}, MailFrom: sender()}, timestamp.Now())
		if result.Kind != DeliveryTooLarge {
			t.Fatalf("%+v", result)
		}
		if lastError := f.lastError(provider); lastError == nil || *lastError != "message over the size limit" {
			t.Fatalf("last_error %v", lastError)
		}
	})
}

func TestAMailgunTokenIsRememberedForTheRetryWindow(t *testing.T) {
	intake := &ProviderIntake{tokens: map[string]int64{}}
	if intake.TokenSeen("a", 1000) {
		t.Fatal("seen before remembered")
	}
	intake.RememberToken("a", 1000)
	if !intake.TokenSeen("a", 1000+tokenMemorySecs) {
		t.Fatal("forgotten within the window")
	}
	if intake.TokenSeen("a", 1001+tokenMemorySecs) {
		t.Fatal("remembered past the window")
	}
}
