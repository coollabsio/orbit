package mailcert

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/coollabsio/orbit/server/internal/mail/smtp"
	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// cloudflareAddr is the address of the test Cloudflare API server.
const cloudflareAddr = "127.0.0.1:24187"

func TestRenewAfter(t *testing.T) {
	day := int64(24 * 60 * 60)
	// 90 days: 2/3 of the lifetime (day 60) is the 30-days-before-expiry point too.
	if got := RenewAfter(0, 90*day); got != 60*day {
		t.Fatalf("90 days: %d", got/day)
	}
	// 45 days: 30 days before expiry is day 15, below the floor of half the lifetime.
	if got := RenewAfter(0, 45*day); got != 45*day/2 {
		t.Fatalf("45 days: %d", got)
	}
	// 365 days: 2/3 comes first.
	if got := RenewAfter(0, 365*day); got != 365*day*2/3 {
		t.Fatalf("365 days: %d", got)
	}
	// 75 days: 30 days before expiry (day 45) comes before 2/3 (day 50).
	if got := RenewAfter(0, 75*day); got != 45*day {
		t.Fatalf("75 days: %d", got/day)
	}
}

// The account key is stored as instant-acme (ring) writes it: PKCS#8 v1 with the curve in the algorithm and an
// ECPrivateKey with the public key and no parameters. ring reads only this shape, so a Go account stays usable by
// Orbit 0.5.1.
func TestAccountKeyHasRingsPKCS8Layout(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	prefix := []byte{0x30, 0x81, 0x87, 0x02, 0x01, 0x00, 0x30, 0x13, 0x06, 0x07, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x02,
		0x01, 0x06, 0x08, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x03, 0x01, 0x07, 0x04, 0x6d, 0x30, 0x6b, 0x02, 0x01, 0x01,
		0x04, 0x20}
	middle := []byte{0xa1, 0x44, 0x03, 0x42, 0x00, 0x04}
	if len(der) != 138 || !bytes.HasPrefix(der, prefix) || !bytes.Equal(der[68:74], middle) {
		t.Fatalf("%x", der)
	}
}

// fakeCloudflare answers the three calls; created records go into dns.
type fakeCloudflare struct {
	mu      sync.Mutex
	dns     maildns.FakeDns
	deleted []string
	status  int
	body    string
}

const fakeRecordID = "0123456789abcdef0123456789abcdef"

func (f *fakeCloudflare) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.status != 0 {
		w.WriteHeader(f.status)
		io.WriteString(w, f.body)
		return
	}
	if r.Header.Get("Authorization") != "Bearer good-token" {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"success":false,"errors":[{"code":9109,"message":"Invalid access token"}]}`)
		return
	}
	switch r.Method {
	case http.MethodGet:
		io.WriteString(w, `{"success":true,"errors":[],"result":[]}`)
	case http.MethodPost:
		var record struct{ Name, Content string }
		json.NewDecoder(r.Body).Decode(&record)
		f.dns.SetTxt(record.Name, record.Content)
		io.WriteString(w, `{"success":true,"errors":[],"result":{"id":"`+fakeRecordID+`"}}`)
	case http.MethodDelete:
		f.deleted = append(f.deleted, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
		io.WriteString(w, `{"result":{"id":"`+fakeRecordID+`"}}`)
	}
}

func serveCloudflare(t *testing.T, handler http.Handler) string {
	t.Helper()
	listener, err := net.Listen("tcp", cloudflareAddr)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	return "http://" + cloudflareAddr
}

func TestCloudflareAnswers(t *testing.T) {
	ctx := context.Background()
	fake := &fakeCloudflare{dns: maildns.NewFakeDns()}
	cloudflare := newCloudflare(http.DefaultClient, "orbit/test", serveCloudflare(t, fake)+"/")
	zone := "fedcba9876543210fedcba9876543210"
	if err := cloudflare.Check(ctx, "good-token", zone, "_acme-challenge.mx.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := cloudflare.Check(ctx, "bad", zone, "x"); err == nil ||
		err.Error() != "Cloudflare refused the token. It needs Zone → DNS → Edit for this zone." {
		t.Fatal(err)
	}
	if id, err := cloudflare.CreateTxt(ctx, "good-token", zone, "_acme-challenge.mx.example.com", "v"); err != nil || id != fakeRecordID {
		t.Fatal(id, err)
	}
	for _, c := range []struct {
		status int
		body   string
		want   string
	}{
		{404, ``, ""}, // a deleted record counts as deleted
		{400, `{"errors":[{"code":7003,"message":"Could not route"}]}`, "Cloudflare does not know this zone ID."},
		{429, ``, "Cloudflare limits the requests. Try again in a few minutes."},
		{500, `{"errors":[{"code":1,"message":"boom"}]}`, "Cloudflare answered 500 Internal Server Error: boom"},
		{502, `nope`, "Cloudflare answered 502 Bad Gateway."},
		{200, `[]`, "Cloudflare sent an answer Orbit cannot read."},
	} {
		fake.mu.Lock()
		fake.status, fake.body = c.status, c.body
		fake.mu.Unlock()
		err := cloudflare.Delete(ctx, "good-token", zone, fakeRecordID)
		if (c.want == "" && err != nil) || (c.want != "" && (err == nil || err.Error() != c.want)) {
			t.Errorf("%d %s: %v", c.status, c.body, err)
		}
	}
	fake.mu.Lock()
	fake.status, fake.body = 200, `{"result":{"id":"NOT-AN-ID"}}`
	fake.mu.Unlock()
	if _, err := cloudflare.CreateTxt(ctx, "good-token", zone, "n", "v"); err == nil ||
		err.Error() != "Cloudflare answered a record ID that is not valid." {
		t.Fatal(err)
	}
}

// TestIssueWithPebble gets certificates from a local Pebble (ORBIT_TEST_ACME_DIRECTORY, its TLS root in
// ORBIT_TEST_ACME_ROOT_CA; started with PEBBLE_VA_ALWAYS_VALID=1): HTTP-01, DNS-01 verified by the admin and
// DNS-01 through Cloudflare, on one stored account.
func TestIssueWithPebble(t *testing.T) {
	directory, rootCA := os.Getenv("ORBIT_TEST_ACME_DIRECTORY"), os.Getenv("ORBIT_TEST_ACME_ROOT_CA")
	if directory == "" || rootCA == "" {
		t.Skip("ORBIT_TEST_ACME_DIRECTORY and ORBIT_TEST_ACME_ROOT_CA are not set")
	}
	fake := &fakeCloudflare{dns: maildns.NewFakeDns()}
	cloudflareBase := serveCloudflare(t, fake)
	testdb.EachBackendNamed(t, "go_d7b_dns_", func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		store := mailstore.NewStore(database, nil, [32]byte{7})
		hostname := maildns.NewMailHostname("", "https://orbit.example.com")
		hostname.SetSaved("mx.example.com")
		cfg := &config.MailConfig{ACMEDirectory: directory, ACMERootCA: rootCA}
		listener := smtp.EmptyTls()
		service := func() *MailCertificates {
			c, err := New(store, cfg, hostname, fake.dns, listener, "test")
			if err != nil {
				t.Fatal(err)
			}
			return c.WithCloudflareAPI(cloudflareBase)
		}
		// Each phase uses its own name: Pebble reuses a validated authorization of the account.
		name := "mx.example.com"
		issued := func(version int64, method mailstore.ChallengeMethod) mailstore.CertificateState {
			t.Helper()
			state, err := store.CertificateState(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if state.LastError != nil {
				t.Fatalf("last error: %s", *state.LastError)
			}
			if state.Issued == nil || state.Issued.Version != version || state.Issued.Method != method ||
				state.Pending != nil || !strings.HasPrefix(state.Issued.KeyPEM, "-----BEGIN PRIVATE KEY-----\n") {
				t.Fatalf("issued: %+v pending %+v", state.Issued, state.Pending)
			}
			info, err := smtp.PemCertInfo([]byte(state.Issued.CertPEM))
			if err != nil || !info.Covers(name) || state.Issued.Hostname != name {
				t.Fatalf("%+v %v", info, err)
			}
			if loaded, ok := listener.Info(); !ok || loaded.NotAfter != info.NotAfter {
				t.Fatalf("listener: %+v %v", loaded, ok)
			}
			return state
		}

		// HTTP-01 on a new account.
		if err := service().Start(ctx, mailstore.ChallengeMethodHttp, nil, "req-1"); err != nil {
			t.Fatal(err)
		}
		first := issued(1, mailstore.ChallengeMethodHttp)
		if first.Account == nil || first.Account.Directory != directory ||
			*first.Account.Credentials.Directory != directory {
			t.Fatalf("account: %+v", first.Account)
		}

		// DNS-01 by hand, on the stored account (another server: a new service).
		name = "mx2.example.com"
		hostname.SetSaved(name)
		second := service()
		if err := second.Start(ctx, mailstore.ChallengeMethodDns, nil, "req-2"); err != nil {
			t.Fatal(err)
		}
		state, _ := store.CertificateState(ctx)
		if state.Pending == nil || state.Pending.Name != "_acme-challenge.mx2.example.com" {
			t.Fatalf("pending: %+v", state.Pending)
		}
		if err := second.VerifyDns(ctx, nil, "req-3"); !errors.Is(err, ErrDnsRecordNotFound) {
			t.Fatalf("verify without the record: %v", err)
		}
		fake.dns.SetTxt(state.Pending.Name, " "+state.Pending.Value+" ")
		if err := second.VerifyDns(ctx, nil, "req-4"); err != nil {
			t.Fatal(err)
		}
		if again := issued(2, mailstore.ChallengeMethodDns); again.Account.Credentials.ID != first.Account.Credentials.ID {
			t.Fatal("a second account was made")
		}
		fake.dns.Remove(state.Pending.Name)

		// DNS-01 through Cloudflare: the record is created, then deleted.
		name = "mx3.example.com"
		hostname.SetSaved(name)
		third := service()
		if err := third.SetDnsProvider(ctx, "fedcba9876543210fedcba9876543210", " good-token ", nil, "req-5"); err != nil {
			t.Fatal(err)
		}
		if err := third.Start(ctx, mailstore.ChallengeMethodDns, nil, "req-6"); err != nil {
			t.Fatal(err)
		}
		final := issued(3, mailstore.ChallengeMethodDns)
		fake.mu.Lock()
		deleted := strings.Join(fake.deleted, ",")
		fake.deleted = nil
		fake.mu.Unlock()
		if final.DnsRecordID != nil || deleted != fakeRecordID {
			t.Fatalf("record %v, deleted %q", final.DnsRecordID, deleted)
		}
		if final.Dns == nil || final.Dns.Token != "good-token" {
			t.Fatalf("provider: %+v", final.Dns)
		}
		// Not due: the renewal job does nothing.
		if err := third.RenewIfDue(ctx); err != nil {
			t.Fatal(err)
		}
		issued(3, mailstore.ChallengeMethodDns)
	})
}
