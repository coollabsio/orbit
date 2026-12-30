// Package hooks holds the calls that go up the package order: a low package (a repository, audit) asks for work
// that a higher package (collab, live, webhooks, billing) does. A direct call would make an import cycle, so the
// higher package sets the hook at startup (in its Register function, called by app), and the lower package calls
// it.
//
// Every hook has a do-nothing default, so a test or a tool without the higher package still runs. A hook is
// set once, before the server serves; never set one while requests run.
package hooks

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// RevalidateDocs makes open co-editing and live sockets re-check their access, in this server and the others of
// the cluster. workspaceID nil: every workspace. Call it after the commit of a
// change to who may see what. Set by the collab package (D4).
var RevalidateDocs = func(workspaceID *id.ID) {}

// TaskEvent is a successful audit row about a task.
type TaskEvent struct {
	WorkspaceID id.ID
	TaskID      id.ID
	Action      string
	ActorID     *id.ID
	// Metadata is the audit metadata as the caller gave it (a JSON value).
	Metadata any
	Now      timestamp.Millis
	// Importing: the write copies another tool's state, so no agent gets an assignment signal.
	Importing bool
}

// CaptureTaskEvent writes the webhook deliveries of a task event, in the audit row's transaction
// (called from audit.Record). Set by the webhooks package (D8).
var CaptureTaskEvent = func(ctx context.Context, tx *sql.Tx, event TaskEvent) error { return nil }

// AgentEvent is an ID-only signal. The receiver has to fetch content with
// its own scoped token, so a webhook never conveys access to private content.
type AgentEvent struct {
	WorkspaceID, ResourceID, TaskID, ConversationID id.ID
	ActorID                                         *id.ID
	Kind                                            string
	Mentioned                                       []id.ID
	Now                                             timestamp.Millis
}

var CaptureAgentEvent = func(context.Context, *sql.Tx, AgentEvent) error { return nil }
