package search

// ⌘K's filter words: one vocabulary for every source (from:sam, in:#general, is:open, before:2026-12-01, …).
// Each source applies the filters it understands. A source that cannot apply one of the query's filters is
// left out, so a filter never widens a search. A filter word no source understands (is:banana, before:soon)
// stays a word of the text.

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
	"github.com/coollabsio/orbit/server/internal/searchindex"
)

// Keys are the filter keys ⌘K knows.
var Keys = []string{"from", "to", "in", "is", "has", "before", "after", "assignee", "status", "project", "due",
	"label", "subject"}

// Accepts says whether key:value is a filter ⌘K understands; otherwise the token stays text.
func Accepts(key, value string) bool {
	value = asciiLower(value)
	switch key {
	case "is":
		return slices.Contains([]string{"open", "done", "closed", "mine", "unread", "starred"}, value)
	case "has":
		return slices.Contains([]string{"file", "files", "attachment", "attachments"}, value)
	case "due":
		return slices.Contains([]string{"overdue", "today", "week", "this-week"}, value)
	case "before", "after":
		_, ok := day(value)
		return ok
	}
	return slices.Contains(Keys, key)
}

// asciiLower lowers ASCII letters only, as Rust's to_ascii_lowercase.
func asciiLower(value string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, value)
}

// day parses a YYYY-MM-DD day (midnight UTC).
func day(value string) (time.Time, bool) {
	parsed, err := time.Parse("2006-01-02", value)
	return parsed, err == nil
}

// resolveFilters resolves query's filters for userID in workspaceID at now (ms), with the caller's clock
// utcOffset minutes ahead of UTC. unresolved are the `in:` filters that name no channel, project or mail folder:
// they leave no source out, and the caller searches them as text.
func resolveFilters(ctx context.Context, database *db.Database, chatStore *chat.Store, workspaceID, userID id.ID,
	query searchtext.Query, now int64, utcOffset int) (filters *searchindex.Filters, unresolved []searchtext.Filter, err error) {
	offset := int64(utcOffset) * 60 * 1000
	today := floorDiv(now+offset, searchindex.DayMS)*searchindex.DayMS - offset
	filters = &searchindex.Filters{Today: today, Now: now}
	for _, filter := range query.Filters {
		value := strings.TrimSpace(filter.Value)
		lower := strings.ToLower(value)
		switch filter.Key {
		case "from":
			ids, err := members(ctx, database, workspaceID, userID, lower)
			if err != nil {
				return nil, nil, err
			}
			filters.Authors = searchindex.Intersect(filters.Authors, ids)
			filters.Mail.From = &value
			filters.LeaveOutBut(searchindex.TextSources...)
		case "to":
			filters.Mail.To = &value
			filters.LeaveOutBut(searchindex.SourceMail)
		case "subject":
			filters.Mail.Subject = &value
			filters.LeaveOutBut(searchindex.SourceMail)
		case "label":
			filters.Label = &lower
			filters.Mail.Label = &value
			filters.LeaveOutBut(searchindex.SourceTasks, searchindex.SourceMail)
		case "assignee":
			ids, err := members(ctx, database, workspaceID, userID, lower)
			if err != nil {
				return nil, nil, err
			}
			filters.Assignees = searchindex.Intersect(filters.Assignees, ids)
			filters.LeaveOutBut(searchindex.SourceTasks)
		case "status":
			if filters.Status != nil && *filters.Status != lower {
				// a task has one status: two different ones match nothing
				filters.LeaveOutBut()
			}
			filters.Status = &lower
			filters.LeaveOutBut(searchindex.SourceTasks)
		case "due":
			switch lower {
			case "overdue":
				filters.Due = searchindex.DueOverdue
			case "today":
				filters.Due = searchindex.DueToday
			default:
				filters.Due = searchindex.DueWeek
			}
			filters.LeaveOutBut(searchindex.SourceTasks)
		case "project":
			ids, err := projects(ctx, database, workspaceID, userID, lower)
			if err != nil {
				return nil, nil, err
			}
			filters.Projects = searchindex.Intersect(filters.Projects, ids)
			filters.LeaveOutBut(searchindex.SourceTasks, searchindex.SourceTaskComments)
		case "in":
			name := strings.TrimLeft(lower, "#")
			var keep []searchindex.Source
			channels := []id.ID{}
			if name != "" {
				var err error
				if channels, err = chatStore.ChannelIDsNamed(ctx, workspaceID, userID, name); err != nil {
					return nil, nil, err
				}
			}
			if len(channels) > 0 {
				filters.Conversations = searchindex.Intersect(filters.Conversations, channels)
				keep = append(keep, searchindex.SourceMessages)
			}
			if !strings.HasPrefix(lower, "#") {
				ids, err := projects(ctx, database, workspaceID, userID, lower)
				if err != nil {
					return nil, nil, err
				}
				if len(ids) > 0 {
					filters.Projects = searchindex.Intersect(filters.Projects, ids)
					keep = append(keep, searchindex.SourceTasks, searchindex.SourceTaskComments)
				}
				if folder, ok := mailstore.ParseMailFolder(lower); ok {
					name := folder.AsStr()
					filters.Mail.Folder = &name
					keep = append(keep, searchindex.SourceMail)
				}
			}
			if len(keep) == 0 {
				unresolved = append(unresolved, filter)
				continue
			}
			filters.LeaveOutBut(keep...)
		case "is":
			switch lower {
			case "open", "done", "closed":
				switch lower {
				case "open":
					filters.State = searchindex.TaskOpen
				case "done":
					filters.State = searchindex.TaskDone
				default:
					filters.State = searchindex.TaskClosed
				}
				filters.LeaveOutBut(searchindex.SourceTasks)
			case "mine":
				filters.Assignees = searchindex.Intersect(filters.Assignees, []id.ID{userID})
				filters.LeaveOutBut(searchindex.SourceTasks)
			case "unread":
				filters.Mail.Unread = true
				filters.LeaveOutBut(searchindex.SourceMail)
			default:
				filters.Mail.Starred = true
				filters.LeaveOutBut(searchindex.SourceMail)
			}
		case "has":
			filters.HasFile = true
			filters.Mail.HasAttachment = true
			filters.LeaveOutBut(searchindex.SourceMessages, searchindex.SourceMail)
		case "before", "after":
			parsed, ok := day(lower)
			if !ok {
				continue
			}
			start := parsed.UnixMilli() - offset
			if filter.Key == "before" {
				if filters.Before != nil {
					start = min(start, *filters.Before)
				}
				filters.Before = &start
				filters.Mail.Before = filters.Before
			} else {
				if filters.After != nil {
					start = max(start, *filters.After)
				}
				filters.After = &start
				filters.Mail.After = filters.After
			}
			filters.LeaveOutBut(searchindex.TextSources...)
		}
	}
	return filters, unresolved, nil
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// scanIDs reads one id column; unparsable ids are skipped. The result is never nil.
func scanIDs(ctx context.Context, q db.Querier, sqlText string, args ...any) ([]id.ID, error) {
	rows, err := q.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []id.ID{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if parsed, err := id.Parse(raw); err == nil {
			ids = append(ids, parsed)
		}
	}
	return ids, rows.Err()
}

// members are the members value names: me, an email, or words of a name (at most 20). The member with that
// email comes first, so name matches never push it past the limit.
func members(ctx context.Context, database *db.Database, workspaceID, userID id.ID, value string) ([]id.ID, error) {
	if value == "me" {
		return []id.ID{userID}, nil
	}
	return scanIDs(ctx, database.Pool(), "SELECT users.id AS id FROM memberships "+
		"JOIN users ON users.id = memberships.user_id WHERE memberships.workspace_id = $1 "+
		`AND (lower(users.display_name) LIKE $2 ESCAPE '\' OR lower(users.email) = $3) `+
		"ORDER BY CASE WHEN lower(users.email) = $3 THEN 0 ELSE 1 END, users.display_name, users.id LIMIT 20",
		workspaceID, "%"+searchindex.EscapeLike(value)+"%", value)
}

// projects are the live projects the caller sees whose id, key or name is value (any case). ⌘K's project chip
// sends the id, so it names one project even when another project's name is the same as its key.
func projects(ctx context.Context, database *db.Database, workspaceID, userID id.ID, value string) ([]id.ID, error) {
	actor, err := access.Actor(ctx, database.Pool(), workspaceID, userID)
	if err != nil {
		return nil, err
	}
	if actor == nil {
		return []id.ID{}, nil
	}
	return scanIDs(ctx, database.Pool(), "SELECT projects.id AS id FROM projects WHERE projects.workspace_id = $1 "+
		"AND projects.deleted_at IS NULL AND (projects.id = $2 OR lower(projects.project_key) = $2 OR lower(projects.name) = $2) AND "+
		access.ScopeOf(actor).Project("projects.id"), workspaceID, value)
}
