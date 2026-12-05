package mailstore

// Store behavior of health.go: test addresses need a verified domain,
// expire, and show what arrived.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mail/smtp"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func TestHealthTestAddresses(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx := newSendFixture(t, database), context.Background()
		domains, err := f.store.TestDomains(ctx)
		if err != nil || len(domains) != 1 || domains[0].ID != f.domain || domains[0].WorkspaceID != f.workspace {
			t.Fatalf("test domains %+v %v", domains, err)
		}
		if direct, err := f.store.HasDirectRoute(ctx); err != nil || direct {
			t.Fatalf("direct %v %v", direct, err)
		}
		if _, err := f.store.CreateHealthTest(ctx, id.New()); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown domain: %v", err)
		}
		f.exec("UPDATE mail_domains SET status = 'pending' WHERE id = $1", f.domain)
		if _, err := f.store.CreateHealthTest(ctx, f.domain); !errors.Is(err, Conflict("domain_not_verified")) {
			t.Fatalf("pending domain: %v", err)
		}
		f.exec("UPDATE mail_domains SET status = 'verified' WHERE id = $1", f.domain)
		test, err := f.store.CreateHealthTest(ctx, f.domain)
		local, domain, _ := strings.Cut(test.Address, "@")
		if err != nil || test.Status != HealthTestStatusWaiting || domain != "one.test" || len(local) != 14 ||
			!strings.HasPrefix(local, "check-") || test.Result != nil {
			t.Fatalf("test %+v %v", test, err)
		}
		stored, err := json.Marshal(HealthTestResult{PeerIP: "192.0.2.1", Helo: "mx.example", Size: 42,
			TLS:  &smtp.TlsInfo{Version: "TLSv1.3", Cipher: "TLS_AES_128_GCM_SHA256"},
			Auth: mail.AuthOutcome{Spf: mail.VerdictPass, Dkim: mail.VerdictFail, Dmarc: mail.DmarcVerdictPass}})
		if err != nil {
			t.Fatal(err)
		}
		f.exec("UPDATE mail_health_tests SET received_at = 5, result = $1 WHERE id = $2", string(stored), test.ID)
		got, err := f.store.HealthTest(ctx, test.ID)
		if err != nil || got.Status != HealthTestStatusReceived || got.Result == nil || got.Result.PeerIP != "192.0.2.1" ||
			got.Result.TLS == nil || got.Result.TLS.Version != "TLSv1.3" {
			t.Fatalf("received %+v %v", got, err)
		}
		f.exec("UPDATE mail_health_tests SET received_at = NULL, result = $1, expires_at = 1 WHERE id = $2",
			`{"peer_ip":5}`, test.ID)
		if got, err := f.store.HealthTest(ctx, test.ID); err != nil || got.Status != HealthTestStatusExpired ||
			got.Result != nil {
			t.Fatalf("expired %+v %v", got, err)
		}
		// A new test deletes the ones that expired a day ago.
		if _, err := f.store.CreateHealthTest(ctx, f.domain); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.HealthTest(ctx, test.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("old test: %v", err)
		}
	})
}
