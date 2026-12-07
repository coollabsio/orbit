// Package importnotice is the email and inbox notification a user gets when a long import
// ends, for every importer.
package importnotice

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// After: an import that ran at least this long tells its user when it ends; a shorter one ends while the user
// still watches its page.
const After = 5 * time.Minute

// Source is ImportSource.
type Source string

const (
	Asana    Source = "asana"
	Linear   Source = "linear"
	Trello   Source = "trello"
	Notion   Source = "notion"
	Obsidian Source = "obsidian"
)

type sourceInfo struct{ table, name, unit, page string }

var sources = map[Source]sourceInfo{
	Asana:    {"asana_imports", "Asana", "tasks", "tasks-import"},
	Linear:   {"linear_imports", "Linear", "issues", "tasks-import/linear"},
	Trello:   {"trello_imports", "Trello", "cards", "tasks-import/trello"},
	Notion:   {"notion_imports", "Notion", "pages", "docs/import"},
	Obsidian: {"obsidian_imports", "Obsidian", "pages", "docs/import/obsidian"},
}

// Notices is ImportNotices: it tells a user that a long import ended. Each importer's job handler calls AfterRun
// after every run.
type Notices struct {
	db     *db.Database
	mailer *mailer.Mailer
}

func New(database *db.Database, m *mailer.Mailer) *Notices { return &Notices{db: database, mailer: m} }

// AfterRun runs after a run of an import job. A failed notice is logged: it never changes the job's result.
func (n *Notices) AfterRun(ctx context.Context, source Source, importID id.ID) {
	// The job's ctx may end at shutdown; the notice is short, so it runs to its end.
	if _, err := n.Notify(context.WithoutCancel(ctx), source, importID, timestamp.Now()); err != nil {
		slog.Warn("import notice failed", "source", string(source), "import_id", importID.String(), "error", err)
	}
}

// Notify: when the import ended (completed or failed) at least After its start, adds one inbox notification for
// its user and emails them when a mail server is set. Returns whether it notified; a second call for the same
// import does nothing.
func (n *Notices) Notify(ctx context.Context, source Source, importID id.ID, now timestamp.Millis) (bool, error) {
	info := sources[source]
	var (
		workspaceID, userID, status, email, workspaceName string
		startedAt                                         *int64
		done, failed                                      int64
	)
	err := n.db.Pool().QueryRowContext(ctx, "SELECT i.workspace_id, i.user_id, i.status, i.started_at, i.done, i.failed, "+
		"u.email, w.name AS workspace_name FROM "+info.table+" AS i "+
		"JOIN users AS u ON u.id = i.user_id JOIN workspaces AS w ON w.id = i.workspace_id "+
		"WHERE i.id = $1", importID).
		Scan(&workspaceID, &userID, &status, &startedAt, &done, &failed, &email, &workspaceName)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var completed bool
	switch status {
	case "completed":
		completed = true
	case "failed":
	default:
		return false, nil
	}
	if startedAt == nil || now.Int64()-*startedAt < After.Milliseconds() {
		return false, nil
	}
	// the user may have left the workspace meanwhile: then no notice
	result, err := n.db.Pool().ExecContext(ctx, "INSERT INTO notifications (id, workspace_id, recipient_user_id, "+
		"actor_user_id, kind, import_source, import_id, import_status, dedupe_key, created_at) "+
		"SELECT $1, $2, $3, $3, 'import_finished', $4, $5, $6, $7, $8 "+
		"WHERE EXISTS (SELECT 1 FROM memberships WHERE workspace_id = $2 AND user_id = $3) "+
		"ON CONFLICT DO NOTHING",
		id.New(), workspaceID, userID, string(source), importID.String(), status,
		"import_finished:"+string(source)+":"+importID.String(), now)
	if err != nil {
		return false, err
	}
	if inserted, err := result.RowsAffected(); err != nil || inserted != 1 {
		return false, err
	}
	enabled, err := n.mailer.Enabled(ctx)
	if err != nil {
		return false, err
	}
	if enabled {
		// done counts finished items only: a run that failed early may already have made some
		var summary string
		if !completed && done == 0 {
			summary = "Open the import to see what it made before it stopped"
		} else {
			summary = Thousands(done) + " " + info.unit + " imported"
		}
		if failed > 0 {
			summary += ", " + Thousands(failed) + " failed"
		}
		n.mailer.SendLater(mailer.ImportFinished(email, info.name, completed, workspaceName, summary,
			n.mailer.Link("/"+info.page+"/"+importID.String()+"?workspace="+workspaceID)))
	}
	return true, nil
}

// Thousands: 5600 → "5,600".
func Thousands(value int64) string {
	negative := value < 0
	abs := uint64(value)
	if negative {
		abs = uint64(-value)
	}
	digits := strconv.FormatUint(abs, 10)
	out := make([]byte, 0, len(digits)+len(digits)/3)
	for index := range len(digits) {
		if index > 0 && (len(digits)-index)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, digits[index])
	}
	if negative {
		return "-" + string(out)
	}
	return string(out)
}
