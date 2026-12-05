// Package collab is real-time co-editing of docs pages and task descriptions:
//
//   - hub.go: one in-memory Yjs document ("room") per open page or task, y-sync fan-out, awareness,
//     write-behind persistence (update log + compaction), the JSON projection into the page or task, and
//     server-side replacements (restore, import, API content writes).
//   - socket.go: the WebSocket of a page or task (`GET …/pages/{id}/collab`, `GET …/tasks/{id}/collab`).
//   - kinds.go: what the hub needs to know about pages and tasks.
//
// The conversion between BlockNote JSON and Yjs is the pure package collab/doc.
package collab

import (
	"errors"
	"fmt"
	"strings"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// WebSocket close codes of the collaboration socket. 4400-4499 are terminal for y-websocket:
// the client does not reconnect by itself.
const (
	// CloseBadMessage: a frame is not y-sync (malformed update or message).
	CloseBadMessage = 4400
	// CloseSession: the session ended (logout, revocation, expiry, suspension): sign in again.
	CloseSession = 4401
	// CloseReadOnly: the workspace became read-only (Orbit Cloud, no subscription).
	CloseReadOnly = 4402
	// CloseForbidden: no access any more.
	CloseForbidden = 4403
	// CloseGone: the page was trashed or deleted.
	CloseGone = 4404
	// CloseReset: the stored document was reset or the client's epoch is stale.
	CloseReset = 4409
	// CloseLockChanged: the page was locked or unlocked.
	CloseLockChanged = 4423
	// CloseTooLarge: a frame or the document would exceed the size limits.
	CloseTooLarge = 4413
	// CloseProtocol: unsupported protocol version (`v` query parameter).
	CloseProtocol = 4426
	// CloseRateLimited: too many messages per second.
	CloseRateLimited = 4429
	// CloseRestart: the server is shutting down (transient; reconnect).
	CloseRestart = 1012
	// CloseOverloaded: too many connections, memory budget exceeded, or a lagging connection (transient).
	CloseOverloaded = 1013
)

// ProtocolVersion is the only protocol version (`?v=1`): y-sync v1 frames as y-websocket 3 sends them.
const ProtocolVersion = "1"

// DocKind is what a collaborative document belongs to: "page" or "task".
type DocKind = doc.DocKind

const (
	KindPage = doc.DocKindPage
	KindTask = doc.DocKindTask
)

// kindSQL is SQL written against the page tables (page_collab_docs, page_collab_updates, page_id), for
// kind's tables. Both table pairs have the same columns.
func kindSQL(kind DocKind, pageSQL string) string {
	if kind == KindPage {
		return pageSQL
	}
	return strings.NewReplacer(
		"page_collab_docs", "task_collab_docs",
		"page_collab_updates", "task_collab_updates",
		"page_id", "task_id",
	).Replace(pageSQL)
}

// DocKey is one collaborative document: its kind and the id of its page or task. Its JSON is the cluster
// message's `{"kind":"page","id":"…"}`.
type DocKey struct {
	Kind DocKind `json:"kind"`
	ID   id.ID   `json:"id"`
}

// PageKey is the document of a page.
func PageKey(pageID id.ID) DocKey { return DocKey{Kind: KindPage, ID: pageID} }

// TaskKey is the description document of a task.
func TaskKey(taskID id.ID) DocKey { return DocKey{Kind: KindTask, ID: taskID} }

func (k DocKey) String() string { return fmt.Sprintf("%s:%s", k.Kind, k.ID) }

func (k DocKey) policy(workspaceID id.ID) doc.LinkPolicy {
	return doc.LinkPolicy{Kind: k.Kind, WorkspaceID: workspaceID.String(), DocID: k.ID.String()}
}

// Errors of the hub. A database error is returned as it is.
var (
	ErrNotFound   = errors.New("document was not found")
	ErrOverloaded = errors.New("co-editing is overloaded")
	// ErrReset: another server reset the document (new epoch): the room must start over.
	ErrReset = errors.New("collaborative document was reset")
)

// CorruptError says the stored or prepared document is invalid.
type CorruptError struct{ Detail string }

func (e *CorruptError) Error() string { return "collaborative document is invalid: " + e.Detail }

func corrupt(err error) error { return &CorruptError{Detail: err.Error()} }

// IsUnavailable reports whether err is a storage error, not one of the hub's own.
func IsUnavailable(err error) bool {
	var c *CorruptError
	return err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrOverloaded) &&
		!errors.Is(err, ErrReset) && !errors.As(err, &c)
}
