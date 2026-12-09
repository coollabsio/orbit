package maildns

import (
	"context"
	"errors"
	"testing"

	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// The job checks a domain, verifies it on its TXT record and activates its first DKIM key once published.
func TestDnsCheckJobVerifiesAndActivatesDkim(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d7b_dns_", func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		owner := testdb.User(t, database, "owner@example.com")
		workspace := testdb.Workspace(t, database, owner, "Acme")
		domainID := id.New()
		now := timestamp.Now()
		exec := func(query string, args ...any) {
			t.Helper()
			if _, err := database.Pool().ExecContext(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec("INSERT INTO mail_domains (id, workspace_id, name, status, verify_token, created_at, updated_at) "+
			"VALUES ($1, $2, 'example.com', 'pending', 'tok', $3, $3)", domainID, workspace, now)
		exec("INSERT INTO mail_dkim_keys (id, domain_id, selector, public_key, private_sealed, status, "+
			"created_at, updated_at) VALUES ($1, $2, 'o2026', 'KEY', $3, 'pending', $4, $4)",
			id.New(), domainID, []byte{1}, now)

		dns := NewFakeDns()
		dns.SetNs("example.com", "ns1.example.net")
		dns.SetTxt("_orbit-verify.example.com", "orbit-verify=tok")
		dns.SetTxt("o2026._domainkey.example.com", "v=DKIM1; k=rsa; p=KEY")
		dns.SetMx("example.com", Mx{10, "MX.orbit.test."})
		store := mailstore.NewStore(database, nil, [32]byte{})
		checker := NewDnsChecker(store, dns, FixedHostname("mx.orbit.test"), config.MailModeDirect)

		if err := checker.Run(ctx, []byte(`{"domain_id":"`+domainID.String()+`"}`)); err != nil {
			t.Fatal(err)
		}
		var status, report, keyStatus string
		if err := database.Pool().QueryRowContext(ctx, "SELECT d.status, d.dns_report, k.status FROM mail_domains d "+
			"JOIN mail_dkim_keys k ON k.domain_id = d.id WHERE d.id = $1", domainID).
			Scan(&status, &report, &keyStatus); err != nil {
			t.Fatal(err)
		}
		wantReport := `{"verify":{"status":"ok"},"mx":{"status":"ok"},"dkim":{"status":"ok"},` +
			`"spf":{"status":"missing"},"dmarc":{"status":"missing"},"dmarc_policy":null,` +
			`"zone":"example.com","nameservers":["ns1.example.net"]}`
		if status != "verified" || keyStatus != "active" || report != wantReport {
			t.Fatalf("status %s, key %s, report %s", status, keyStatus, report)
		}

		// The sweep finds nothing due: the domain was just checked.
		if got, err := checker.CheckDue(ctx, now); err != nil || got != 0 {
			t.Fatalf("due %d %v", got, err)
		}
		if err := checker.Run(ctx, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
		for _, payload := range []string{`{"domain_id":7}`, `{"domain_id":"nope"}`} {
			var jobError *jobs.JobError
			if err := checker.Run(ctx, []byte(payload)); !errors.As(err, &jobError) || !jobError.Permanent ||
				jobError.Message != "invalid mail.dns_check payload" {
				t.Fatalf("%s: %v", payload, err)
			}
		}
	})
}
