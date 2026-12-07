// Package importpeople is the people an Asana, Linear or Trello import could not assign: the source assignee had no Orbit member with the same email (Trello: the same full
// name), so the task was left unassigned and names them in its description. Each such person is kept with their
// tasks; an admin maps them to any member in Settings → Import, which assigns all their tasks in one step. A member
// who joins with the person's email is mapped on join, and later imports assign mapped people.
//
// The importers (D9b) call Record, MappedMembers, MappedMember and MatchAssignee; the member join (workspaces)
// calls MapJoinedMember; the server start calls Backfill; the job worker runs AssignJobKind with AssignJobHandler.
package importpeople

import (
	"context"
	"slices"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Source is the tool an import came from (schema ImportSource).
type Source string

const (
	Asana  Source = "asana"
	Linear Source = "linear"
	Trello Source = "trello"
)

func parseSource(value string) (Source, bool) {
	switch source := Source(value); source {
	case Asana, Linear, Trello:
		return source, true
	}
	return "", false
}

// placeholders are the names the importers write when the source gave none; never a person.
var placeholders = []string{"unknown", "trello member"}

func cleanName(name string) string {
	return strings.TrimSpace(strings.NewReplacer("\r", " ", "\n", " ").Replace(name))
}

func nameKey(name string) string { return strings.ToLower(cleanName(name)) }

// MatchKind is how an importer assigns one source assignee.
type MatchKind int

const (
	Unmatched MatchKind = iota
	// ByEmail: a member has the source email.
	ByEmail
	// ByMapping: an admin mapped the person to this member.
	ByMapping
)

type Match struct {
	Kind   MatchKind
	UserID id.ID
}

// User is the member the task goes to; nil when unmatched.
func (m Match) User() *id.ID {
	if m.Kind == Unmatched {
		return nil
	}
	return &m.UserID
}

// MatchAssignee: members maps lowercase email to member, mapped the name key of a
// mapped person to their member (MappedMembers).
func MatchAssignee(members, mapped map[string]id.ID, email *string, name string) Match {
	if email != nil {
		if userID, ok := members[strings.ToLower(strings.TrimSpace(*email))]; ok {
			return Match{Kind: ByEmail, UserID: userID}
		}
	}
	if userID := MappedMember(mapped, name); userID != nil {
		return Match{Kind: ByMapping, UserID: *userID}
	}
	return Match{Kind: Unmatched}
}

// MappedMember is the member a person named name is mapped to, in mapped from MappedMembers.
func MappedMember(mapped map[string]id.ID, name string) *id.ID {
	userID, ok := mapped[nameKey(name)]
	if !ok {
		return nil
	}
	return &userID
}

// Record keeps name as a person of the import's workspace with taskID among their tasks (the email is added when
// it was unknown). Idempotent; placeholder names are skipped.
func Record(ctx context.Context, database *db.Database, workspaceID id.ID, source Source, name string,
	email *string, taskID id.ID) error {
	name = cleanName(name)
	key := strings.ToLower(name)
	if key == "" || slices.Contains(placeholders, key) {
		return nil
	}
	var storedEmail *string
	if email != nil {
		if value := strings.ToLower(strings.TrimSpace(*email)); value != "" {
			storedEmail = &value
		}
	}
	now := timestamp.Now()
	var personID string
	if err := database.Pool().QueryRowContext(ctx, "INSERT INTO import_people (id, workspace_id, source, name, "+
		"name_key, email, user_id, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, NULL, $7, $7) "+
		"ON CONFLICT (workspace_id, source, name_key) DO UPDATE SET "+
		"email = COALESCE(import_people.email, excluded.email), "+
		"updated_at = CASE WHEN import_people.email IS NULL AND excluded.email IS NOT NULL "+
		"THEN excluded.updated_at ELSE import_people.updated_at END "+
		"RETURNING id", id.New(), workspaceID, string(source), name, key, storedEmail, now).Scan(&personID); err != nil {
		return err
	}
	_, err := database.Pool().ExecContext(ctx,
		"INSERT INTO import_person_tasks (person_id, task_id) VALUES ($1, $2) ON CONFLICT DO NOTHING", personID, taskID)
	return err
}

// MappedMembers is name key → member of the source's mapped people whose member is still active.
func MappedMembers(ctx context.Context, database *db.Database, workspaceID id.ID, source Source) (map[string]id.ID, error) {
	rows, err := database.Pool().QueryContext(ctx, "SELECT import_people.name_key, import_people.user_id "+
		"FROM import_people "+
		"JOIN memberships ON memberships.workspace_id = import_people.workspace_id "+
		"AND memberships.user_id = import_people.user_id "+
		"JOIN users ON users.id = import_people.user_id "+
		"WHERE import_people.workspace_id = $1 AND import_people.source = $2 "+
		"AND users.suspended_at IS NULL", workspaceID, string(source))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	mapped := map[string]id.ID{}
	for rows.Next() {
		var key, userID string
		if err := rows.Scan(&key, &userID); err != nil {
			return nil, err
		}
		if parsed, err := id.Parse(userID); err == nil {
			mapped[key] = parsed
		}
	}
	return mapped, rows.Err()
}

// SourcePeople is the unassigned people an importer named in a task description: Linear's "- Assignee:" and
// Trello's "- Members:" lines under their bold source heading, Asana's "Asana assignee:" line.
func SourcePeople(source Source, markdown string) []string {
	lines := rustLines(markdown)
	for i, line := range lines {
		lines[i] = strings.TrimSpace(line)
	}
	var names []string
	switch source {
	case Asana:
		for i := len(lines) - 1; i >= 0; i-- {
			if name, ok := strings.CutPrefix(lines[i], "Asana assignee:"); ok {
				names = []string{unescape(strings.TrimSpace(name))}
				break
			}
		}
	case Linear:
		if name, ok := detail(lines, "**Linear**", "Assignee"); ok {
			names = []string{unescape(name)}
		}
	case Trello:
		if list, ok := detail(lines, "**Trello**", "Members"); ok {
			for _, name := range strings.Split(list, ", ") {
				names = append(names, unescape(strings.TrimSpace(name)))
			}
		}
	}
	people := []string{}
	for _, name := range names {
		key := nameKey(name)
		if key == "" || slices.Contains(placeholders, key) ||
			slices.ContainsFunc(people, func(seen string) bool { return nameKey(seen) == key }) {
			continue
		}
		people = append(people, name)
	}
	return people
}

// detail is the value of the "- {field}: …" item in the list under the last heading line, still escaped.
func detail(lines []string, heading, field string) (string, bool) {
	last := -1
	for i, line := range lines {
		if line == heading {
			last = i
		}
	}
	if last < 0 {
		return "", false
	}
	for _, line := range lines[last+1:] {
		if line == "" {
			continue
		}
		item, ok := strings.CutPrefix(line, "- ")
		if !ok {
			if item, ok = strings.CutPrefix(line, "* "); !ok {
				return "", false
			}
		}
		if rest, ok := strings.CutPrefix(item, field); ok {
			if value, ok := strings.CutPrefix(rest, ":"); ok {
				return strings.TrimSpace(value), true
			}
		}
	}
	return "", false
}

// unescape removes markdown backslash escapes (a backslash before ASCII punctuation).
func unescape(value string) string {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && i+1 < len(value) && isASCIIPunctuation(value[i+1]) {
			out.WriteByte(value[i+1])
			i++
			continue
		}
		out.WriteByte(value[i])
	}
	return out.String()
}

func isASCIIPunctuation(c byte) bool {
	return c >= '!' && c <= '/' || c >= ':' && c <= '@' || c >= '[' && c <= '`' || c >= '{' && c <= '~'
}

// rustLines splits a text into lines: split at \n, a trailing \r dropped, no empty last line.
func rustLines(text string) []string {
	if text == "" {
		return nil
	}
	parts := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, part := range parts {
		parts[i] = strings.TrimSuffix(part, "\r")
	}
	return parts
}
