package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/assistant/catalog"
	"github.com/coollabsio/orbit/server/internal/mcp"
)

// The tools only the assistant has that shape the conversation itself (spec §6). They are core: every turn sends
// them. ask_user is answered in the member's client, never run here.
const (
	ToolAskUser   = "ask_user"
	ToolShowUI    = "show_ui"
	ToolFindTools = "find_tools"
	uiGroup       = "ui"
)

// Groups are the find_tools groups of the MCP tools (tools.json).
var Groups = []string{"tasks", "planning", "docs", "databases", "mail", "chat", "views", "notifications", "files",
	"trash", "admin"}

// ErrClientTool: a tool the member's client answers, such as ask_user, reached the server's executor.
var ErrClientTool = errors.New("this tool is answered by the member")

func registerUITools(b *mcp.Toolbox) {
	b.Register(mcp.ToolDef{Name: ToolAskUser, Group: uiGroup, Core: true, Touches: touchesNothing, InputSchema: catalog.AskUserSchema(),
		Description: "Ask the member for input with a form of Orbit's own fields and pickers, then wait for the " +
			"answer. Use it when you need values you cannot find with tools, or a choice only the member can make."},
		func(context.Context, *apitokens.Principal, json.RawMessage) (any, error) { return nil, ErrClientTool })

	b.Register(mcp.ToolDef{Name: ToolShowUI, Group: uiGroup, Core: true, Touches: touchesNothing, Annotations: mcp.Annotations{ReadOnly: true},
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["spec"],` +
			`"properties":{"spec":{"type":"object","description":"A json-render spec of the show_ui catalog."}}}`),
		Description: "Show the member a view built from Orbit's components: tables, stats, lists and live " +
			"references to tasks, docs, people and mail. Only data from tool output."},
		func(_ context.Context, _ *apitokens.Principal, args json.RawMessage) (any, error) {
			var input struct {
				Spec json.RawMessage `json:"spec"`
			}
			if err := json.Unmarshal(args, &input); err != nil || len(input.Spec) == 0 {
				return nil, errors.New("show_ui needs a spec")
			}
			if err := catalog.Validate(input.Spec); err != nil {
				return nil, fmt.Errorf("invalid spec: %w", err)
			}
			return map[string]bool{"ok": true}, nil
		})

	b.Register(mcp.ToolDef{Name: ToolFindTools, Group: uiGroup, Core: true, Touches: touchesNothing, Annotations: mcp.Annotations{ReadOnly: true},
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{` +
			`"group":{"type":"string","enum":["` + strings.Join(Groups, `","`) + `"]},` +
			`"query":{"type":"string","description":"Words in the name or description of the tool."}}}`),
		Description: "Find more Orbit tools by group (" + strings.Join(Groups, ", ") + ") or by words. The " +
			"groups of the tools found are loaded for the next turns."},
		func(_ context.Context, p *apitokens.Principal, args json.RawMessage) (any, error) {
			return findTools(b, p, args)
		})
}

type foundTool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type foundTools struct {
	Tools  []foundTool `json:"tools"`
	Loaded []string    `json:"loaded"`
}

const maxFound = 40

func findTools(b *mcp.Toolbox, p *apitokens.Principal, args json.RawMessage) (any, error) {
	var input struct {
		Group string `json:"group"`
		Query string `json:"query"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return nil, errors.New("invalid arguments")
	}
	query := strings.ToLower(strings.TrimSpace(input.Query))
	if input.Group == "" && query == "" {
		return nil, errors.New("give a group or a query")
	}
	if input.Group != "" && !slices.Contains(Groups, input.Group) {
		return nil, fmt.Errorf("unknown group %q; groups: %s", input.Group, strings.Join(Groups, ", "))
	}
	out := foundTools{Tools: []foundTool{}, Loaded: []string{}}
	for _, def := range b.List(p) {
		if def.Group == uiGroup || (input.Group != "" && def.Group != input.Group) {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(def.Name+" "+def.Description), query) {
			continue
		}
		if len(out.Tools) == maxFound {
			break
		}
		out.Tools = append(out.Tools, foundTool{Name: def.Name, Description: firstSentence(def.Description)})
		if !slices.Contains(out.Loaded, def.Group) {
			out.Loaded = append(out.Loaded, def.Group)
		}
	}
	return out, nil
}

var sentenceEnd = regexp.MustCompile(`[.!?](\s|$)`)

// firstSentence is a one-line description: up to the first sentence end, at most 200 bytes.
func firstSentence(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if at := sentenceEnd.FindStringIndex(text); at != nil {
		text = text[:at[0]+1]
	}
	if len(text) > 200 {
		cut := strings.LastIndex(text[:197], " ")
		if cut < 0 {
			cut = 197
		}
		text = text[:cut] + "…"
	}
	return text
}

var datePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

var priorities = []string{"none", "urgent", "high", "medium", "low"}

type askField struct {
	Name     string `json:"name"`
	Label    string `json:"label"`
	Kind     string `json:"kind"`
	Required bool   `json:"required"`
	Options  []struct {
		Value string `json:"value"`
	} `json:"options"`
}

// ValidateAskUserInput checks the input of an ask_user call before it reaches the member.
func ValidateAskUserInput(input json.RawMessage) error { return catalog.ValidateAskUser(input) }

// ValidateAnswer checks a member's answer against the ask_user fields; validateAnswer of packages/assistant, with
// the same messages.
func ValidateAnswer(input, answer json.RawMessage) error {
	var form struct {
		Fields []askField `json:"fields"`
	}
	if err := json.Unmarshal(input, &form); err != nil {
		return errors.New("The form is invalid")
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(answer, &values); err != nil || values == nil {
		return errors.New("The answer is not an object")
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		if !slices.ContainsFunc(form.Fields, func(f askField) bool { return f.Name == key }) {
			return fmt.Errorf("%s is not a field", key)
		}
	}
	for _, field := range form.Fields {
		raw, ok := values[field.Name]
		var value any
		if ok {
			if err := json.Unmarshal(raw, &value); err != nil {
				return fmt.Errorf("%s has an invalid value", field.Label)
			}
		}
		if empty(value) {
			if field.Required {
				return fmt.Errorf("%s is required", field.Label)
			}
			continue
		}
		if !validValue(field, value) {
			return fmt.Errorf("%s has an invalid value", field.Label)
		}
	}
	return nil
}

func empty(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(v) == ""
	case []any:
		return len(v) == 0
	}
	return false
}

func validValue(field askField, value any) bool {
	option := func(s string) bool {
		return slices.ContainsFunc(field.Options, func(o struct {
			Value string `json:"value"`
		}) bool {
			return o.Value == s
		})
	}
	switch field.Kind {
	case "confirm":
		_, ok := value.(bool)
		return ok
	case "multiselect", "label":
		items, ok := value.([]any)
		if !ok {
			return false
		}
		for _, item := range items {
			s, ok := item.(string)
			if !ok || s == "" || (field.Kind == "multiselect" && !option(s)) {
				return false
			}
		}
		return true
	}
	s, ok := value.(string)
	if !ok {
		return false
	}
	switch field.Kind {
	case "select":
		return option(s)
	case "priority":
		return slices.Contains(priorities, s)
	case "date":
		return datePattern.MatchString(s)
	}
	return true
}
