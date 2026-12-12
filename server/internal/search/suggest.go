package search

// Plain-language filter suggestions (English): ⌘K recognises phrases such as "from Sam", "in #general",
// "last week", "overdue", "unread" or "my tasks" in the query and offers the filter word for each. A
// suggestion is never applied by itself ("last week" may be text the user wants); the client replaces the
// phrase with the token when the user takes it. A suggestion names only members, channels and projects the
// caller may see.

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
	"github.com/coollabsio/orbit/server/internal/searchindex"
)

const (
	// perPhrase is the suggestions of one phrase ("from sa…" may name several members).
	perPhrase = 3
	// maxSuggestions is the suggestions of one query.
	maxSuggestions = 6
)

// Suggestion is a filter the query's words may mean.
type Suggestion struct {
	// Label is what the chip says: `From Sam Lee`, `Last 7 days`.
	Label string `json:"label"`
	// Token is the filter words that replace the phrase when the user takes the suggestion
	// (`from:sam@example.com`, `after:2026-11-30`).
	Token string `json:"token"`
	// Replace is the phrase of the query it replaces (UTF-16).
	Replace searchindex.TextRange `json:"replace"`
}

// asker is who asks, for what suggestions may name.
type asker struct {
	db          *db.Database
	chat        *chat.Store
	workspaceID id.ID
	userID      id.ID
	guest       bool
	mail        bool
	// people: may name members (from …).
	people bool
	// channels: may name channels (in #…).
	channels bool
	// tasks: may name projects and task filters (in …, overdue, my tasks).
	tasks bool
	// projects are an API token's approved projects; nil: every project the member sees.
	projects []id.ID
	// today is the start of the caller's today and offset their clock's offset from UTC (ms).
	today  int64
	offset int64
}

// suggest is the suggestions for input, in the order of their phrases.
func suggest(ctx context.Context, a asker, input string) []Suggestion {
	words := searchtext.Tokens(input)
	units := utf16.Encode([]rune(input))
	// only spaces between the words of a phrase (from:sam is a filter already)
	joined := func(first, second searchtext.Token) bool {
		if first.End >= second.Start || int(second.Start) > len(units) {
			return false
		}
		for _, r := range utf16.Decode(units[first.End:second.Start]) {
			if !unicode.IsSpace(r) && r != '#' {
				return false
			}
		}
		return true
	}
	// a word inside a key:value token (subject:"last week") is part of a filter
	spans := searchtext.FilterSpans(input)
	filtered := func(token searchtext.Token) bool {
		for _, span := range spans {
			if token.Start >= span[0] && token.End <= span[1] {
				return true
			}
		}
		return false
	}
	date := func(at int64) string {
		return time.UnixMilli(at + a.offset).UTC().Format("2006-01-02")
	}
	found := []Suggestion{}
	for index := 0; index < len(words) && len(found) < maxSuggestions; {
		word := words[index]
		var next, third *searchtext.Token
		if index+1 < len(words) && joined(word, words[index+1]) && !filtered(words[index+1]) {
			next = &words[index+1]
			if index+2 < len(words) && joined(*next, words[index+2]) && !filtered(words[index+2]) {
				third = &words[index+2]
			}
		}
		span := func(last searchtext.Token) searchindex.TextRange {
			return searchindex.TextRange{Start: word.Start, End: last.End}
		}
		if filtered(word) {
			index++
			continue
		}
		nextWord := ""
		if next != nil {
			nextWord = next.Folded
		}
		taken := 1
		switch {
		case word.Folded == "today":
			found = append(found, Suggestion{Label: "Today", Token: "after:" + date(a.today), Replace: span(word)})
		case word.Folded == "yesterday":
			found = append(found, Suggestion{Label: "Yesterday",
				Token: "after:" + date(a.today-searchindex.DayMS) + " before:" + date(a.today), Replace: span(word)})
		case word.Folded == "last" && (nextWord == "week" || nextWord == "month"):
			days := int64(30)
			if nextWord == "week" {
				days = 7
			}
			found = append(found, Suggestion{Label: fmt.Sprintf("Last %d days", days),
				Token: "after:" + date(a.today-days*searchindex.DayMS), Replace: span(*next)})
			taken = 2
		case word.Folded == "overdue" && !a.guest && a.tasks:
			found = append(found, Suggestion{Label: "Overdue tasks", Token: "due:overdue", Replace: span(word)})
		case word.Folded == "unread" && !a.guest && a.mail:
			found = append(found, Suggestion{Label: "Unread mail", Token: "is:unread", Replace: span(word)})
		case word.Folded == "my" && (nextWord == "tasks" || nextWord == "task") && !a.guest && a.tasks:
			found = append(found, Suggestion{Label: "My tasks", Token: "is:mine", Replace: span(*next)})
			taken = 2
		case word.Folded == "assigned" && nextWord == "to" && !a.guest && a.tasks && third != nil &&
			third.Folded == "me":
			found = append(found, Suggestion{Label: "Assigned to me", Token: "is:mine", Replace: span(*third)})
			taken = 3
		case word.Folded == "from" && next != nil:
			if nextWord == "me" {
				found = append(found, Suggestion{Label: "From me", Token: "from:me", Replace: span(*next)})
				taken = 2
			} else if !a.guest && a.people {
				for _, member := range suggestMembers(ctx, a, nextWord) {
					found = append(found, Suggestion{Label: "From " + member[0], Token: "from:" + member[1],
						Replace: span(*next)})
					taken = 2
				}
			}
		case word.Folded == "in" && next != nil:
			if a.channels {
				channels, err := a.chat.ChannelsNamed(ctx, a.workspaceID, a.userID, nextWord, perPhrase)
				if err == nil {
					for _, channel := range channels {
						if value, ok := quoted("#" + channel); ok {
							found = append(found, Suggestion{Label: "In #" + channel, Token: "in:" + value,
								Replace: span(*next)})
							taken = 2
						}
					}
				}
			}
			if !a.guest && a.tasks {
				for _, project := range suggestProjects(ctx, a, nextWord) {
					if value, ok := quoted(project[0]); ok {
						found = append(found, Suggestion{Label: "In " + project[1], Token: "in:" + value,
							Replace: span(*next)})
						taken = 2
					}
				}
			}
		}
		index += taken
	}
	if len(found) > maxSuggestions {
		found = found[:maxSuggestions]
	}
	return found
}

// quoted is a filter value, quoted when it has a space. ok is false for a value with a `"`: the parser has no
// escape for it, so the filter would take the words after it.
func quoted(value string) (string, bool) {
	if strings.Contains(value, `"`) {
		return "", false
	}
	if strings.ContainsFunc(value, unicode.IsSpace) {
		return `"` + value + `"`, true
	}
	return value, true
}

// suggestMembers are the members with a name word starting with prefix (folded): [name, email].
func suggestMembers(ctx context.Context, a asker, prefix string) [][2]string {
	escaped := searchindex.EscapeLike(prefix)
	rows, err := a.db.Pool().QueryContext(ctx, "SELECT users.display_name AS name, users.email AS email "+
		"FROM memberships JOIN users ON users.id = memberships.user_id WHERE memberships.workspace_id = $1 "+
		`AND (lower(users.display_name) LIKE $2 ESCAPE '\' OR lower(users.display_name) LIKE $3 ESCAPE '\') `+
		"ORDER BY users.display_name, users.id LIMIT $4",
		a.workspaceID, escaped+"%", "% "+escaped+"%", int64(perPhrase))
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var pair [2]string
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			return nil
		}
		out = append(out, pair)
	}
	if rows.Err() != nil {
		return nil
	}
	return out
}

// suggestProjects are the live projects the caller sees whose key or name starts with prefix: [key, name].
func suggestProjects(ctx context.Context, a asker, prefix string) [][2]string {
	actor, err := access.Actor(ctx, a.db.Pool(), a.workspaceID, a.userID)
	if err != nil || actor == nil {
		return nil
	}
	pattern := searchindex.EscapeLike(prefix) + "%"
	query := db.NewSqlBuilder("SELECT projects.project_key AS project_key, projects.name AS name FROM projects " +
		"WHERE projects.workspace_id = ").PushBind(a.workspaceID).
		Push(" AND projects.deleted_at IS NULL AND (lower(projects.project_key) LIKE ").PushBind(pattern).
		Push(` ESCAPE '\' OR lower(projects.name) LIKE `).PushBind(pattern).
		Push(` ESCAPE '\') AND ` + access.ScopeOf(actor).Project("projects.id"))
	// an API token's approved projects, before the limit (none approved: none)
	if a.projects != nil {
		if len(a.projects) == 0 {
			return nil
		}
		query.Push(" AND projects.id IN (")
		list := query.Separated(", ")
		for _, projectID := range a.projects {
			list.PushBind(projectID)
		}
		query.Push(")")
	}
	query.Push(" ORDER BY projects.name LIMIT ").PushBind(int64(perPhrase))
	rows, err := a.db.Pool().QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var pair [2]string
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			return nil
		}
		out = append(out, pair)
	}
	if rows.Err() != nil {
		return nil
	}
	return out
}
