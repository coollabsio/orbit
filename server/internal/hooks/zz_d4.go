package hooks

import (
	"context"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Hooks of the co-editing hub and the pages domain (D4). Each one names the package that sets it.

// VerifySocketTicket checks a socket ticket (POST /api/v1/auth/socket-ticket) for the co-editing socket of one
// document (kind "page" or "task", docID) and returns the session it stands for.
// Default: every ticket is refused. Set by the identity package (D1).
var VerifySocketTicket = func(ticket string, kind string, docID id.ID, now timestamp.Millis) (sessionID id.ID, ok bool) {
	return id.ID{}, false
}

// CollabReadOnly reports whether the billing guard marked this co-editing socket request read-only (an Orbit
// Cloud workspace without a subscription). Set by the billing
// guard (D1).
var CollabReadOnly = func(r *http.Request) bool { return false }

// WorkspaceReadOnly reports whether the workspace became read-only (WriteAccess is AccessReadOnly); an
// editing socket of such a workspace closes with 4402 at its next check. Set by billing (D1).
var WorkspaceReadOnly = func(ctx context.Context, workspaceID id.ID) (bool, error) { return false, nil }
