package hooks

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// DriveLeaverCleanup is Drive's part of a user leaving a workspace or becoming a guest there: they lose their drive
// memberships and the shares granted to them, and their unfinished uploads expire. It runs in the caller's write
// transaction (workspaces: member removal and the change to guest). Set by the drive package.
var DriveLeaverCleanup = func(ctx context.Context, tx *sql.Tx, workspaceID, userID id.ID, now timestamp.Millis) error {
	return nil
}

// DriveAccountCleanup is DriveLeaverCleanup for every workspace an account leaves when it is deleted. It reads the
// account's memberships, so it runs in the deletion's transaction before they are deleted. Set by the drive package.
var DriveAccountCleanup = func(ctx context.Context, tx *sql.Tx, userID id.ID, now timestamp.Millis) error {
	return nil
}
