package assistant

// touches.go: what an answer shows, for the chat visibility rule (spec §7.4). Each tool says where its result names
// the resources it shows (mcp.ToolDef.Touches); before the assistant posts in a channel, every reader of the
// channel must see all of them. A result that cannot be read this way counts as private, and mail always does.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/assistant/wire"
	"github.com/coollabsio/orbit/server/internal/mcp"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// touchesNothing is the Touches of a tool that shows nothing a member could not see (the assistant's own tools).
var touchesNothing = map[string][]string{}

// touchKinds are the kinds a Touches map may name.
var touchKinds = map[string]bool{"project": true, "task": true, "doc": true, "conversation": true}

// maxTouched is the most resources the check reads; an answer that shows more counts as private.
const maxTouched = 50

// touchSet is the resources an answer showed.
type touchSet struct {
	projects, tasks, docs, conversations []id.ID
}

func (s *touchSet) size() int {
	return len(s.projects) + len(s.tasks) + len(s.docs) + len(s.conversations)
}

func (s *touchSet) add(kind string, value id.ID) {
	list := map[string]*[]id.ID{"project": &s.projects, "task": &s.tasks, "doc": &s.docs,
		"conversation": &s.conversations}[kind]
	for _, existing := range *list {
		if existing == value {
			return
		}
	}
	*list = append(*list, value)
}

// touch is a parsed Touches pointer.
type touch struct {
	input    bool
	path     []string
	required bool
}

func parseTouch(pointer string) (touch, error) {
	var t touch
	rest := pointer
	if after, ok := strings.CutPrefix(rest, "input:"); ok {
		t.input, rest = true, after
	}
	if after, ok := strings.CutSuffix(rest, "!"); ok {
		t.required, rest = true, after
	}
	if !strings.HasPrefix(rest, "/") || rest == "/" {
		return touch{}, fmt.Errorf("touches pointer %q does not start with /", pointer)
	}
	t.path = strings.Split(rest[1:], "/")
	return t, nil
}

// values are the strings at path in value; "*" walks each item of an array.
func values(value any, path []string) []string {
	if len(path) == 0 {
		if text, ok := value.(string); ok {
			return []string{text}
		}
		return nil
	}
	switch v := value.(type) {
	case map[string]any:
		return values(v[path[0]], path[1:])
	case []any:
		if path[0] == "*" {
			var out []string
			for _, item := range v {
				out = append(out, values(item, path[1:])...)
			}
			return out
		}
		if i, err := strconv.Atoi(path[0]); err == nil && i >= 0 && i < len(v) {
			return values(v[i], path[1:])
		}
	}
	return nil
}

// errPrivate is a call whose result counts as private.
var errPrivate = errors.New("the result counts as private")

// touchedBy adds what one finished call showed to set.
func touchedBy(def mcp.ToolDef, part wire.ToolPart, set *touchSet) error {
	if def.Touches == nil || def.Group == "mail" {
		return errPrivate
	}
	var input, output any
	if json.Unmarshal(part.Input, &input) != nil || json.Unmarshal(part.Output, &output) != nil {
		return errPrivate
	}
	for kind, pointers := range def.Touches {
		if !touchKinds[kind] {
			return errPrivate
		}
		for _, pointer := range pointers {
			t, err := parseTouch(pointer)
			if err != nil {
				return errPrivate
			}
			from := output
			if t.input {
				from = input
			}
			found := values(from, t.path)
			if t.required && len(found) == 0 {
				return errPrivate
			}
			for _, text := range found {
				value, err := id.Parse(text)
				if err != nil {
					return errPrivate
				}
				set.add(kind, value)
			}
		}
	}
	return nil
}

// touched is what the tool calls of message showed; ok is false when one of them counts as private. A call that
// did not run (waiting, denied, failed) showed nothing.
func touched(message wire.Message, defs func(name string) (mcp.ToolDef, bool)) (touchSet, bool) {
	var set touchSet
	for _, part := range message.Parts {
		call, ok := part.(wire.ToolPart)
		if !ok || call.State != wire.ToolOutputAvailable {
			continue
		}
		def, known := defs(call.ToolName)
		if !known || touchedBy(def, call, &set) != nil {
			return touchSet{}, false
		}
	}
	return set, set.size() <= maxTouched
}

// readersSQL selects the user_id of each member who reads the chat conversation bound at $1 of workspace $2: every
// member of the workspace for a public channel, the members of any other conversation.
const readersSQL = "SELECT m.user_id FROM memberships m WHERE m.workspace_id = $2 AND EXISTS (SELECT 1 FROM " +
	"chat_conversations c WHERE c.id = $1 AND c.kind = 'public') UNION SELECT cm.user_id FROM chat_members cm " +
	"WHERE cm.conversation_id = $1"

// visibleToAll says whether every reader of the chat conversation where sees every resource of set.
func (s *Store) visibleToAll(ctx context.Context, ws, where id.ID, set touchSet) (bool, error) {
	q := s.db.Pool()
	// blind counts the readers that the condition (on r.user_id, with the resource at $3) leaves out.
	blind := func(condition string, resource id.ID) (bool, error) {
		var count int64
		err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM ("+readersSQL+") r WHERE NOT ("+condition+")",
			where, ws, resource).Scan(&count)
		return count > 0, err
	}
	nonGuest := "EXISTS (SELECT 1 FROM memberships g WHERE g.workspace_id = $2 AND g.user_id = r.user_id " +
		"AND g.role <> 'guest')"
	checks := []struct {
		ids       []id.ID
		condition string
	}{
		{set.projects, access.UserSeesProjectSQL("$3", "r.user_id")},
		{set.tasks, access.UserSeesTaskSQL("$3", "r.user_id")},
		// A teamspace page is for every member who is not a guest; a private page for its owner only.
		{set.docs, "EXISTS (SELECT 1 FROM pages p WHERE p.id = $3 AND p.workspace_id = $2 AND p.deleted_at IS NULL " +
			"AND (p.owner_id = r.user_id OR (p.teamspace_id IS NOT NULL AND " + nonGuest + ")))"},
		// A public channel is for every member who is not a guest; any other conversation for its members.
		{set.conversations, "EXISTS (SELECT 1 FROM chat_conversations c WHERE c.id = $3 AND c.workspace_id = $2 " +
			"AND ((c.kind = 'public' AND " + nonGuest + ") OR EXISTS (SELECT 1 FROM chat_members cm " +
			"WHERE cm.conversation_id = c.id AND cm.user_id = r.user_id)))"},
	}
	for _, check := range checks {
		for _, resource := range check.ids {
			hidden, err := blind(check.condition, resource)
			if err != nil || hidden {
				return false, err
			}
		}
	}
	return true, nil
}
