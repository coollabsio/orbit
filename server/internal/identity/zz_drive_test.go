package identity

import (
	"context"
	"database/sql"
	"net/http"
	"testing"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// Account deletion runs Drive's cleanup in its transaction, while the account's memberships still exist.
func TestDeleteAccountRunsDriveCleanupBeforeTheMembershipsGo(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d1_id_", func(t *testing.T, database *db.Database) {
		owner := passwordUser(t, database, "ada@example.com")
		workspace := testdb.Workspace(t, database, owner, "Acme")
		member := passwordUser(t, database, "grace@example.com")
		testdb.Member(t, database, workspace, member, "member")
		calls, memberships := 0, int64(-1)
		saved := hooks.DriveAccountCleanup
		t.Cleanup(func() { hooks.DriveAccountCleanup = saved })
		hooks.DriveAccountCleanup = func(ctx context.Context, tx *sql.Tx, userID id.ID, now timestamp.Millis) error {
			calls++
			if userID != member || now == 0 {
				t.Errorf("cleanup of %s at %d", userID, now)
			}
			return tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM memberships WHERE user_id = $1", userID).Scan(&memberships)
		}
		b := &browser{t: t, router: server(database), bearer: testdb.Session(t, database, member)}
		if status, body, _ := b.call("DELETE", "/api/v1/auth/me", `{"email":"grace@example.com","password":"password"}`); status != http.StatusNoContent {
			t.Fatalf("delete: %d %v", status, body)
		}
		if calls != 1 || memberships != 1 {
			t.Fatalf("calls=%d memberships seen=%d", calls, memberships)
		}
	})
}
