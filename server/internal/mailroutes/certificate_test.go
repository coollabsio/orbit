package mailroutes

// Route tests of the certificate routes: the public challenge answer, the view, the refusals that
// come before any CA call, and the 404 without a certificate service. The ACME client is mailcert's.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/coollabsio/orbit/server/internal/mail/smtp"
	"github.com/coollabsio/orbit/server/internal/mailcert"
	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// certSetup adds a certificate service; files: the certificate comes from ORBIT_MAIL_TLS_CERT/KEY.
func certSetup(t *testing.T, database *db.Database, files bool) *srFixture {
	t.Helper()
	f := srSetup(t, database, srHostname, false)
	// Unreachable: no test here may reach the CA.
	cfg := &config.MailConfig{Enabled: true, ACMEDirectory: "https://127.0.0.1:9/dir"}
	var listener *smtp.TlsAcceptorHandle
	if files {
		cert, key := "/c.pem", "/k.pem"
		cfg.TLSCert, cfg.TLSKey = &cert, &key
	} else {
		listener = smtp.EmptyTls()
	}
	certificates, err := mailcert.New(f.store, cfg, f.state.Settings.Hostname, maildns.NewFakeDns(), listener, "test")
	if err != nil {
		t.Fatal(err)
	}
	f.state.Certificates = certificates
	return f
}

func (f *srFixture) challenge(token string) (int, string, string) {
	f.t.Helper()
	request := httptest.NewRequest("GET", "/.well-known/acme-challenge/"+token, nil)
	request.Host = srHostname
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, request)
	body, _ := io.ReadAll(recorder.Body)
	return recorder.Code, recorder.Header().Get("Content-Type"), string(body)
}

func httpOrder(token string) *mailstore.PendingOrder {
	return &mailstore.PendingOrder{Method: mailstore.ChallengeMethodHttp, URL: "https://ca.test/order/1",
		Hostname: srHostname, Token: token, KeyAuthorization: token + ".thumbprint", StartedAt: timestamp.Now()}
}

func TestChallengeRouteAnswersOnlyThePendingHttpToken(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := certSetup(t, database, false)
		if status, _, _ := f.challenge("token-a"); status != http.StatusNotFound {
			t.Fatalf("no order: %d", status)
		}
		if err := f.store.SetPendingOrder(f.ctx, httpOrder("token-a")); err != nil {
			t.Fatal(err)
		}
		if status, contentType, body := f.challenge("token-a"); status != 200 ||
			contentType != "text/plain; charset=utf-8" || body != "token-a.thumbprint" {
			t.Fatalf("token-a: %d %q %q", status, contentType, body)
		}
		if status, _, _ := f.challenge("token-b"); status != http.StatusNotFound {
			t.Fatalf("token-b: %d", status)
		}
		// a newer order replaces the token; a DNS order has none
		if err := f.store.SetPendingOrder(f.ctx, httpOrder("token-b")); err != nil {
			t.Fatal(err)
		}
		if status, _, _ := f.challenge("token-a"); status != http.StatusNotFound {
			t.Fatalf("old token: %d", status)
		}
		if status, _, _ := f.challenge("token-b"); status != 200 {
			t.Fatalf("new token: %d", status)
		}
		if err := f.store.SetPendingOrder(f.ctx, &mailstore.PendingOrder{Method: mailstore.ChallengeMethodDns,
			URL: "https://ca.test/order/2", Hostname: srHostname, Name: "_acme-challenge." + srHostname,
			Value: "token-b", StartedAt: timestamp.Now()}); err != nil {
			t.Fatal(err)
		}
		if status, _, _ := f.challenge("token-b"); status != http.StatusNotFound {
			t.Fatalf("dns order: %d", status)
		}
	})
}

func TestCertificateFilesWinOverAdminMail(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := certSetup(t, database, true)
		if err := f.store.SetPendingOrder(f.ctx, httpOrder("token-a")); err != nil {
			t.Fatal(err)
		}
		if status, _, _ := f.challenge("token-a"); status != http.StatusNotFound {
			t.Fatalf("challenge: %d", status)
		}
		status, view := f.adminCall("GET", "/certificate", nil)
		if status != 200 || view["source"] != "environment" || view["hostname"] != srHostname {
			t.Fatalf("view: %d %v", status, view)
		}
		if status, problem := f.adminCall("POST", "/certificate", map[string]any{"method": "http"}); status != 409 ||
			code(problem) != "certificate_from_environment" {
			t.Fatalf("start: %d %v", status, problem)
		}
		if status, problem := f.adminCall("POST", "/certificate/verify", nil); status != 409 ||
			code(problem) != "certificate_from_environment" {
			t.Fatalf("verify: %d %v", status, problem)
		}
	})
}

func TestVerifyRefusesAMissingTxtRecordBeforeAskingTheCA(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := certSetup(t, database, false)
		if status, problem := f.adminCall("POST", "/certificate/verify", nil); status != 409 ||
			code(problem) != "no_dns_order" {
			t.Fatalf("no order: %d %v", status, problem)
		}
		name := "_acme-challenge." + srHostname
		if err := f.store.SetPendingOrder(f.ctx, &mailstore.PendingOrder{Method: mailstore.ChallengeMethodDns,
			URL: "https://ca.test/order/1", Hostname: srHostname, Name: name, Value: "expected-value",
			StartedAt: timestamp.Now()}); err != nil {
			t.Fatal(err)
		}
		// the fake DNS has no record for the name
		if status, problem := f.adminCall("POST", "/certificate/verify", nil); status != 409 ||
			code(problem) != "dns_record_not_found" {
			t.Fatalf("missing record: %d %v", status, problem)
		}
		status, view := f.adminCall("GET", "/certificate", nil)
		pending, _ := view["pending"].(map[string]any)
		if status != 200 || view["source"] != "none" || view["last_error"] != nil || pending == nil ||
			pending["method"] != "dns" || pending["dns_name"] != name || pending["dns_value"] != "expected-value" {
			t.Fatalf("view: %d %v", status, view)
		}
		if status, view := f.adminCall("DELETE", "/certificate/order", nil); status != 200 || view["pending"] != nil {
			t.Fatalf("cancel: %d %v", status, view)
		}
		// the certificate routes are the root user's
		if status, problem := f.raw(f.admin, "GET", "/api/v1/admin/mail/certificate", nil); status != 403 ||
			code(problem) != "installation_admin_required" {
			t.Fatalf("workspace admin: %d %v", status, problem)
		}
	})
}

func TestCertificateRoutesWithoutTheService(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := srSetup(t, database, srHostname, false)
		for _, call := range []struct {
			method, path string
			body         any
		}{{"GET", "/certificate", nil}, {"POST", "/certificate", map[string]any{"method": "http"}},
			{"POST", "/certificate/verify", nil}, {"DELETE", "/certificate/order", nil},
			{"PUT", "/hostname", map[string]any{"hostname": "mx.other.test"}},
			{"DELETE", "/certificate/dns-provider", nil}} {
			if status, problem := f.adminCall(call.method, call.path, call.body); status != 404 ||
				code(problem) != "mail_not_found" {
				t.Fatalf("%s %s: %d %v", call.method, call.path, status, problem)
			}
		}
		if status, _, _ := f.challenge("token-a"); status != http.StatusNotFound {
			t.Fatalf("challenge: %d", status)
		}
		// the body is read first: an unknown method is a 400
		if status, _ := f.adminCall("POST", "/certificate", map[string]any{"method": "tls-alpn"}); status != 400 {
			t.Fatalf("unknown method: %d", status)
		}
	})
}
