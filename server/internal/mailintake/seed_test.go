package mailintake

import (
	"context"
	"testing"

	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// The dev mail seed sets up orbit.test, its Mailpit route, three mailboxes and their sample mail, and a second
// run adds nothing.
func TestSeedMailIsCompleteAndSafeToRunAgain(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d7b_seed_", func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		developer := testdb.User(t, database, "test@example.com")
		member := testdb.User(t, database, "member@example.com")
		workspace := testdb.Workspace(t, database, developer, "Orbit")
		now := timestamp.Now()
		if _, err := database.Pool().ExecContext(ctx, "UPDATE users SET installation_admin = 1 WHERE id = $1",
			developer.String()); err != nil {
			t.Fatal(err)
		}
		if _, err := database.Pool().ExecContext(ctx, "INSERT INTO memberships (id, workspace_id, user_id, role, "+
			"created_at, updated_at) VALUES ($1, $2, $3, 'member', $4, $4)", id.New().String(), workspace.String(),
			member.String(), now.Int64()); err != nil {
			t.Fatal(err)
		}
		uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()),
			files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
		store := mailstore.NewStore(database, uploads, intakeAppKey)

		count := func(query string) int64 {
			t.Helper()
			var n int64
			if err := database.Pool().QueryRowContext(ctx, query).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		state := func() [6]int64 {
			return [6]int64{
				count("SELECT COUNT(*) FROM mail_domains WHERE name = 'orbit.test' AND status = 'verified' " +
					"AND send_route_id IS NOT NULL"),
				count("SELECT COUNT(*) FROM mail_send_routes WHERE workspace_id IS NULL " +
					"AND name = 'Mailpit (development)'"),
				count("SELECT COUNT(*) FROM mail_addresses"),
				count("SELECT COUNT(*) FROM mail_threads"),
				count("SELECT COUNT(*) FROM mail_messages"),
				count("SELECT mail_enabled FROM instance_settings WHERE id = 1"),
			}
		}
		for run := 1; run <= 2; run++ {
			if err := SeedMail(ctx, database, store, workspace, developer, member); err != nil {
				t.Fatalf("run %d: %v", run, err)
			}
			// One domain with its route, three addresses; dev has 5 messages in 4 threads (a reply), member and
			// support one each.
			if got, want := state(), [6]int64{1, 1, 3, 6, 7, 1}; got != want {
				t.Fatalf("run %d: domain, route, addresses, threads, messages, mail_enabled = %v, want %v", run,
					got, want)
			}
		}
		if n := count("SELECT COUNT(*) FROM mail_dkim_keys WHERE status = 'active'"); n != 1 {
			t.Fatalf("active DKIM keys = %d, want 1", n)
		}
		if n := count("SELECT COUNT(*) FROM audit_events WHERE action = 'instance.mail_updated'"); n != 2 {
			t.Fatalf("instance.mail_updated audit rows = %d, want 2 (one per run)", n)
		}
	})
}
