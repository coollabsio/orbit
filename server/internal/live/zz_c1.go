package live

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Authorized reports whether the session is live, its user is not suspended, and the user is a
// member (guests too) of the workspace, which is not in the trash. The /live and /events sockets check it before
// the upgrade, every 15 seconds and on each revalidation.
func Authorized(ctx context.Context, database *db.Database, workspaceID, sessionID id.ID) (bool, error) {
	now := timestamp.Now()
	var found db.Flag
	err := database.Pool().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions s JOIN users u ON u.id=s.user_id "+
		"JOIN memberships m ON m.user_id=u.id JOIN workspaces w ON w.id=m.workspace_id WHERE s.id=$1 AND w.id=$2 "+
		"AND s.revoked_at IS NULL AND u.suspended_at IS NULL AND w.deleted_at IS NULL AND s.idle_expires_at>$3 "+
		"AND s.absolute_expires_at>$4)", sessionID, workspaceID, now, now).Scan(&found)
	return bool(found), err
}
