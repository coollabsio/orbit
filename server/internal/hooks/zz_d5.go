package hooks

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// TrialLimit names a trial limit by its noun.
type TrialLimit string

const (
	TrialLimitTasks   TrialLimit = "tasks"
	TrialLimitPages   TrialLimit = "pages"
	TrialLimitMembers TrialLimit = "members"
)

// TrialLimitReached is the error of EnsureTrialCapacity when a trial workspace would hold more than its trial
// allows. Routes answer it with 402 trial_limit_reached and Detail.
type TrialLimitReached struct {
	Limit   TrialLimit
	Allowed int64
}

func (e *TrialLimitReached) Error() string { return "trial limit reached" }

// Detail is the detail of the 402 trial_limit_reached problem.
func (e *TrialLimitReached) Detail() string {
	return fmt.Sprintf("The trial allows %d %s. Choose a plan to add more.", e.Allowed, e.Limit)
}

// EnsureTrialCapacity refuses, inside the transaction that adds `added` records of limit, when a trial
// workspace would then hold more than the trial allows: it returns *TrialLimitReached.
// Free without billing. Set by the billing package (D1).
var EnsureTrialCapacity = func(ctx context.Context, tx *sql.Tx, workspaceID id.ID, limit TrialLimit, added int64) error {
	return nil
}

// FileCopies maps (original page, original file) to (copy page, copy file).
type FileCopies = map[[2]id.ID][2]id.ID

// CopyPageBody is set by pages (it needs Remap and content_text): it writes the body content
// of sourceID into its copy pages[sourceID] as a duplicate does (files copied, file URLs, linked view blocks and
// references to pages of pages point at the copies) and returns the copied files. nil: databases writes the
// content as it is.
var CopyPageBody func(ctx context.Context, tx *sql.Tx, workspaceID, sourceID id.ID, content []any,
	pages map[id.ID]id.ID, actorID id.ID, now timestamp.Millis) (FileCopies, error)

// CopyTemplateIntoRow is set by pages (it needs live_subtree and copy_pages): it writes the
// body and the live sub-pages of template templateID (body content) into the new row rowID, whose space is
// teamspaceID or, when nil, ownerID's private space; it returns the template's copied files. nil: databases
// copies the body as CopyPageBody does and no sub-pages.
var CopyTemplateIntoRow func(ctx context.Context, tx *sql.Tx, workspaceID, templateID id.ID, content []any,
	rowID id.ID, teamspaceID, ownerID *id.ID, actorID id.ID, requestID string, now timestamp.Millis) (FileCopies, error)

// CSVDatabasePage is the page part of POST …/databases/import as sent.
type CSVDatabasePage struct {
	ParentID    *string
	TeamspaceID *string
	Private     *bool
	Title       string
	Position    *int64
}

// PrepareCSVDatabasePage checks the page fields of POST …/databases/import
// (parent and teamspace ids, title, position): the page to create, or the HTTP problem of the first bad field.
// Set by pages.
var PrepareCSVDatabasePage func(page CSVDatabasePage) (any, error)

// CreateCSVDatabasePage creates the prepared page as a database with schema (a *databases.DatabaseSchema, its
// properties, view and rows) in one transaction and returns the page
// record, or the HTTP problem. Set by pages.
var CreateCSVDatabasePage func(ctx context.Context, database *db.Database, workspaceID, actorID id.ID, prepared any,
	schema any,
	requestID string, now timestamp.Millis) (any, error)

// PageNotFound is the 404 page_not_found problem. Set by pages.
var PageNotFound func() error
