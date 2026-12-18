// Package model holds the rules the screens show data by: task keys and groups, dates, the docs tree, page
// content as Markdown, chat names and the activity wording. No UI, so it is tested alone. The wording follows the
// web and the Expo app (apps/mobile/src/data).
package model

import (
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/coollabsio/orbit/apps/mygo/internal/api"
)

// TaskKey is the task's id as users write it: `GEN-12`.
func TaskKey(projects map[string]api.Project, t api.Task) string {
	if p, ok := projects[t.ProjectID]; ok && p.Key != "" {
		return fmt.Sprintf("%s-%d", p.Key, t.Number)
	}
	return fmt.Sprintf("#%d", t.Number)
}

// ByID indexes records by their id.
func ByID[T any](items []T, id func(T) string) map[string]T {
	m := make(map[string]T, len(items))
	for _, it := range items {
		m[id(it)] = it
	}
	return m
}

// TaskGroup is a status with its tasks.
type TaskGroup struct {
	Status api.Status
	Tasks  []api.Task
}

func categoryRank(c string) int {
	if i := slices.Index(api.StatusCategories, c); i >= 0 {
		return i
	}
	return len(api.StatusCategories)
}

func priorityRank(p string) int {
	if i := slices.Index(api.Priorities, p); i >= 0 {
		return i
	}
	return len(api.Priorities)
}

// GroupTasks puts tasks under their statuses: started first, then unstarted, backlog, completed, cancelled and duplicate,
// each by the status's position; in a group by priority, then number, newest first. Statuses without tasks are left
// out, unless keepEmpty. Tasks whose status is unknown go last, under "No status".
func GroupTasks(tasks []api.Task, statuses []api.Status, keepEmpty bool) []TaskGroup {
	sorted := slices.Clone(statuses)
	slices.SortStableFunc(sorted, func(a, b api.Status) int {
		return cmp.Or(cmp.Compare(categoryRank(a.Category), categoryRank(b.Category)), cmp.Compare(a.Position, b.Position))
	})
	index := map[string]int{}
	groups := make([]TaskGroup, len(sorted))
	for i, s := range sorted {
		groups[i] = TaskGroup{Status: s}
		index[s.ID] = i
	}
	var orphans []api.Task
	for _, t := range tasks {
		if i, ok := index[t.StatusID]; ok {
			groups[i].Tasks = append(groups[i].Tasks, t)
		} else {
			orphans = append(orphans, t)
		}
	}
	if len(orphans) > 0 {
		groups = append(groups, TaskGroup{Status: api.Status{ID: "", Name: "No status", Color: "#8b8f98"}, Tasks: orphans})
	}
	out := groups[:0]
	for _, g := range groups {
		slices.SortStableFunc(g.Tasks, func(a, b api.Task) int {
			return cmp.Or(cmp.Compare(priorityRank(a.Priority), priorityRank(b.Priority)), cmp.Compare(b.Number, a.Number))
		})
		if keepEmpty || len(g.Tasks) > 0 {
			out = append(out, g)
		}
	}
	return out
}

// FilterTasks keeps the tasks whose key or title has the query (any case).
func FilterTasks(tasks []api.Task, projects map[string]api.Project, query string) []api.Task {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return tasks
	}
	var out []api.Task
	for _, t := range tasks {
		if strings.Contains(strings.ToLower(t.Title), q) || strings.Contains(strings.ToLower(TaskKey(projects, t)), q) {
			out = append(out, t)
		}
	}
	return out
}

// Closed is whether a status category closes its tasks (completed, cancelled or duplicate).
func Closed(category string) bool {
	return category == "completed" || category == "cancelled" || category == "duplicate"
}

// PriorityLabel is a priority as the web writes it.
func PriorityLabel(p string) string {
	switch p {
	case "", "none":
		return "No priority"
	}
	return strings.ToUpper(p[:1]) + p[1:]
}

// Parse reads an API timestamp; the zero time when it is not one.
func Parse(iso string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, iso)
	if err != nil {
		return time.Time{}
	}
	return t
}

// Ago is a time as the web's `relativeAgo` writes it: `just now`, `5m ago`, `3h ago`, `Yesterday`, then the
// short date (`Sep 4`, or `Sep 4, 2025` in another year).
func Ago(iso string, now time.Time) string {
	t := Parse(iso)
	if t.IsZero() {
		return ""
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d/time.Hour))
	}
	lt, ln := t.In(now.Location()), now
	y1, m1, d1 := lt.Date()
	y2, m2, d2 := ln.AddDate(0, 0, -1).Date()
	if y1 == y2 && m1 == m2 && d1 == d2 {
		return "Yesterday"
	}
	if lt.Year() == ln.Year() {
		return lt.Format("Jan 2")
	}
	return lt.Format("Jan 2, 2006")
}

// Due is a due date: `Today`, `Tomorrow`, `Overdue · Sep 4`, or `Sep 4`.
func Due(iso *string, now time.Time) string {
	if iso == nil {
		return ""
	}
	t := Parse(*iso)
	if t.IsZero() {
		return ""
	}
	t = t.In(now.Location())
	day := func(x time.Time) time.Time {
		y, m, d := x.Date()
		return time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	}
	switch diff := int(day(t).Sub(day(now)).Hours() / 24); {
	case diff == 0:
		return "Today"
	case diff == 1:
		return "Tomorrow"
	case diff < 0:
		return "Overdue · " + t.Format("Jan 2")
	}
	return t.Format("Jan 2")
}

// Greeting is the Home title for the hour.
func Greeting(name string, now time.Time) string {
	first, _, _ := strings.Cut(strings.TrimSpace(name), " ")
	part := "evening"
	switch h := now.Hour(); {
	case h < 5:
		part = "evening"
	case h < 12:
		part = "morning"
	case h < 18:
		part = "afternoon"
	}
	if first == "" {
		return "Good " + part
	}
	return "Good " + part + ", " + first
}

// Initials are what an avatar without a picture shows.
func Initials(name string) string {
	fields := strings.Fields(name)
	var b strings.Builder
	for _, f := range fields {
		r := []rune(f)
		b.WriteString(strings.ToUpper(string(r[0])))
		if b.Len() >= 2 {
			break
		}
	}
	if b.Len() == 0 {
		return "?"
	}
	return b.String()
}

// DocRow is a page in the docs tree, at a depth below its space.
type DocRow struct {
	Page  api.PageSummary
	Depth int
}

// DocSpace is a teamspace, or Private, with its pages depth first in the server's order.
type DocSpace struct {
	Key  string
	Name string
	Rows []DocRow
}

// DocSpaces is the web's docs sidebar: teamspaces by position, then Private. A page whose parent is not in the list
// shows at the top of its space.
func DocSpaces(pages []api.PageSummary, teamspaces []api.Teamspace) []DocSpace {
	ids := map[string]bool{}
	for _, p := range pages {
		ids[p.ID] = true
	}
	children := map[string][]api.PageSummary{}
	roots := map[string][]api.PageSummary{}
	for _, p := range pages {
		if p.ParentID != nil && ids[*p.ParentID] {
			children[*p.ParentID] = append(children[*p.ParentID], p)
			continue
		}
		roots[spaceOf(p)] = append(roots[spaceOf(p)], p)
	}
	byPos := func(a, b api.PageSummary) int { return cmp.Compare(a.Position, b.Position) }
	var rows func(list []api.PageSummary, depth int, seen map[string]bool) []DocRow
	rows = func(list []api.PageSummary, depth int, seen map[string]bool) []DocRow {
		list = slices.Clone(list)
		slices.SortStableFunc(list, byPos)
		var out []DocRow
		for _, p := range list {
			if seen[p.ID] {
				continue
			}
			seen[p.ID] = true
			out = append(out, DocRow{Page: p, Depth: depth})
			out = append(out, rows(children[p.ID], depth+1, seen)...)
		}
		return out
	}
	ts := slices.Clone(teamspaces)
	slices.SortStableFunc(ts, func(a, b api.Teamspace) int { return cmp.Compare(a.Position, b.Position) })
	seen := map[string]bool{}
	var out []DocSpace
	for _, t := range ts {
		key := "teamspace:" + t.ID
		out = append(out, DocSpace{Key: key, Name: t.Name, Rows: rows(roots[key], 0, seen)})
	}
	out = append(out, DocSpace{Key: "private", Name: "Private", Rows: rows(roots["private"], 0, seen)})
	return out
}

func spaceOf(p api.PageSummary) string {
	if p.Private || p.TeamspaceID == nil {
		return "private"
	}
	return "teamspace:" + *p.TeamspaceID
}

// PageTitle is a page's title as the sidebar shows it.
func PageTitle(p api.PageSummary) string {
	title := strings.TrimSpace(p.Title)
	if title == "" {
		title = "Untitled"
	}
	if p.Icon != nil && *p.Icon != "" {
		return *p.Icon + " " + title
	}
	return title
}

// block is a BlockNote block, as pages store them.
type block struct {
	Type     string          `json:"type"`
	Props    map[string]any  `json:"props"`
	Content  json.RawMessage `json:"content"`
	Children []block         `json:"children"`
}

type inline struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Href    string          `json:"href"`
	Styles  map[string]any  `json:"styles"`
	Content json.RawMessage `json:"content"`
	Props   map[string]any  `json:"props"`
}

// BlocksMarkdown writes a page's BlockNote blocks as Markdown, to show read-only: headings, paragraphs, lists,
// check lists, quotes, code, images and tables; mentions as `@name`. What it cannot show (databases, embeds) is a
// line that says so.
func BlocksMarkdown(content []json.RawMessage) string {
	var b strings.Builder
	n := 0
	for _, raw := range content {
		var bl block
		if json.Unmarshal(raw, &bl) != nil {
			continue
		}
		writeBlock(&b, bl, 0, &n)
	}
	return strings.TrimSpace(b.String())
}

func writeBlock(b *strings.Builder, bl block, depth int, number *int) {
	indent := strings.Repeat("  ", depth)
	text := inlineText(bl.Content)
	if bl.Type != "numberedListItem" {
		*number = 0
	}
	switch bl.Type {
	case "heading":
		level := 1
		if l, ok := bl.Props["level"].(float64); ok && l >= 1 && l <= 6 {
			level = int(l)
		}
		fmt.Fprintf(b, "%s %s\n\n", strings.Repeat("#", level), text)
	case "bulletListItem", "toggleListItem":
		fmt.Fprintf(b, "%s- %s\n", indent, text)
	case "numberedListItem":
		*number++
		fmt.Fprintf(b, "%s%d. %s\n", indent, *number, text)
	case "checkListItem":
		mark := " "
		if c, _ := bl.Props["checked"].(bool); c {
			mark = "x"
		}
		fmt.Fprintf(b, "%s- [%s] %s\n", indent, mark, text)
	case "quote":
		fmt.Fprintf(b, "> %s\n\n", text)
	case "codeBlock":
		lang, _ := bl.Props["language"].(string)
		fmt.Fprintf(b, "```%s\n%s\n```\n\n", lang, inlinePlain(bl.Content))
	case "image":
		url, _ := bl.Props["url"].(string)
		name, _ := bl.Props["name"].(string)
		if url != "" {
			fmt.Fprintf(b, "![%s](%s)\n\n", name, url)
		}
	case "table":
		writeTable(b, bl.Content)
	case "divider":
		b.WriteString("---\n\n")
	case "paragraph", "":
		if text == "" {
			if depth == 0 {
				b.WriteString("\n")
			}
		} else if depth > 0 {
			fmt.Fprintf(b, "%s%s\n", indent, text)
		} else {
			fmt.Fprintf(b, "%s\n\n", text)
		}
	default:
		fmt.Fprintf(b, "*(%s: open this page on the web to see it)*\n\n", bl.Type)
	}
	child := 0
	for _, c := range bl.Children {
		writeBlock(b, c, depth+1, &child)
	}
	if strings.HasSuffix(bl.Type, "ListItem") && depth == 0 && len(bl.Children) > 0 {
		b.WriteString("\n")
	}
}

func inlines(raw json.RawMessage) []inline {
	var out []inline
	if len(raw) == 0 || json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

func inlinePlain(raw json.RawMessage) string {
	var b strings.Builder
	for _, in := range inlines(raw) {
		b.WriteString(in.Text)
	}
	return b.String()
}

func inlineText(raw json.RawMessage) string {
	var b strings.Builder
	for _, in := range inlines(raw) {
		switch in.Type {
		case "link":
			fmt.Fprintf(&b, "[%s](%s)", inlineText(in.Content), in.Href)
		case "mention":
			name, _ := in.Props["name"].(string)
			if name == "" {
				name, _ = in.Props["label"].(string)
			}
			b.WriteString("@" + name)
		default:
			t := in.Text
			if t == "" {
				continue
			}
			if v, _ := in.Styles["code"].(bool); v {
				t = "`" + t + "`"
			}
			if v, _ := in.Styles["bold"].(bool); v {
				t = "**" + t + "**"
			}
			if v, _ := in.Styles["italic"].(bool); v {
				t = "*" + t + "*"
			}
			if v, _ := in.Styles["strike"].(bool); v {
				t = "~~" + t + "~~"
			}
			b.WriteString(t)
		}
	}
	return b.String()
}

func writeTable(b *strings.Builder, raw json.RawMessage) {
	var t struct {
		Rows []struct {
			Cells []json.RawMessage `json:"cells"`
		} `json:"rows"`
	}
	if json.Unmarshal(raw, &t) != nil || len(t.Rows) == 0 {
		return
	}
	cell := func(c json.RawMessage) string {
		var in []inline
		if json.Unmarshal(c, &in) == nil {
			return inlineText(c)
		}
		var obj struct {
			Content json.RawMessage `json:"content"`
		}
		_ = json.Unmarshal(c, &obj)
		return inlineText(obj.Content)
	}
	for i, r := range t.Rows {
		cells := make([]string, len(r.Cells))
		for j, c := range r.Cells {
			cells[j] = strings.ReplaceAll(cell(c), "|", `\|`)
		}
		fmt.Fprintf(b, "| %s |\n", strings.Join(cells, " | "))
		if i == 0 {
			fmt.Fprintf(b, "|%s\n", strings.Repeat(" --- |", len(cells)))
		}
	}
	b.WriteString("\n")
}

// ConversationName is `#general` for a channel, and the other members' names for a DM (yours for a note to self).
func ConversationName(c api.Conversation, people map[string]api.Member, me string) string {
	if c.Kind != "dm" && c.Kind != "group_dm" {
		return "#" + c.Name
	}
	if c.SelfDM {
		return nameOf(people, me) + " (you)"
	}
	var names []string
	for _, id := range c.MemberIDs {
		if id != me {
			names = append(names, nameOf(people, id))
		}
	}
	if len(names) == 0 {
		return nameOf(people, me)
	}
	return strings.Join(names, ", ")
}

func nameOf(people map[string]api.Member, userID string) string {
	if m, ok := people[userID]; ok && m.DisplayName != "" {
		return m.DisplayName
	}
	return "Someone"
}

// PeopleByUser indexes members by their user id, which records name as author, assignee and actor.
func PeopleByUser(members []api.Member) map[string]api.Member {
	return ByID(members, func(m api.Member) string { return m.UserID })
}

var mentionToken = regexp.MustCompile(`<@([0-9a-fA-F-]{8,})>`)

// MentionText shows the mentions of a chat message (`<@user id>`) as `@Name`, as the web does.
func MentionText(body string, people map[string]api.Member) string {
	return mentionToken.ReplaceAllStringFunc(body, func(tok string) string {
		id := mentionToken.FindStringSubmatch(tok)[1]
		if m, ok := people[id]; ok && m.DisplayName != "" {
			return "**@" + m.DisplayName + "**"
		}
		return "@someone"
	})
}

// ChatSection is a heading of the chat list with its conversations.
type ChatSection struct {
	Name          string
	Conversations []api.Conversation
}

// ChatSections orders the chat list as the web's sidebar: favorites, channels without a category, each category
// by position, then direct messages by their last message. Archived conversations are left out.
func ChatSections(convs []api.Conversation, categories []api.ChatCategory, states map[string]api.ConversationState) []ChatSection {
	var favorites, channels, dms []api.Conversation
	byCat := map[string][]api.Conversation{}
	for _, c := range convs {
		if c.Archived {
			continue
		}
		switch {
		case states[c.ID].Favorite:
			favorites = append(favorites, c)
		case c.Kind == "dm" || c.Kind == "group_dm":
			dms = append(dms, c)
		case c.CategoryID != nil:
			byCat[*c.CategoryID] = append(byCat[*c.CategoryID], c)
		default:
			channels = append(channels, c)
		}
	}
	byPos := func(a, b api.Conversation) int {
		return cmp.Or(cmp.Compare(a.Position, b.Position), cmp.Compare(a.Name, b.Name))
	}
	slices.SortStableFunc(channels, byPos)
	slices.SortStableFunc(dms, func(a, b api.Conversation) int { return cmp.Compare(deref(b.LastMessageAt), deref(a.LastMessageAt)) })
	var out []ChatSection
	add := func(name string, list []api.Conversation) {
		if len(list) > 0 {
			out = append(out, ChatSection{Name: name, Conversations: list})
		}
	}
	add("Favorites", favorites)
	add("Channels", channels)
	cats := slices.Clone(categories)
	slices.SortStableFunc(cats, func(a, b api.ChatCategory) int { return cmp.Compare(a.Position, b.Position) })
	for _, cat := range cats {
		list := byCat[cat.ID]
		slices.SortStableFunc(list, byPos)
		add(cat.Name, list)
	}
	add("Direct messages", dms)
	return out
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// IsMention is whether a notification shows under Activity → Mentions.
func IsMention(n api.Notification) bool {
	switch n.Kind {
	case "comment_mentioned", "description_mentioned", "page_comment_mentioned", "page_mentioned", "chat_mentioned":
		return true
	}
	return false
}

// NotificationCopy is the web inbox's wording of a notification (`notificationCopy`).
func NotificationCopy(n api.Notification, actorName string) (title, body string) {
	actor := actorName
	if actor == "" {
		actor = "Someone"
	}
	switch {
	case strings.HasPrefix(n.Kind, "github_"):
		return "GitHub activity on your pull request", "Open it on the web."
	}
	switch n.Kind {
	case "import_finished":
		return "Import finished", "Open the import on the web to see what was imported."
	case "chat_mentioned":
		return actor + " mentioned you in chat", "Open the conversation to see the message."
	case "chat_reported":
		return actor + " reported a chat message", "Open the reports to see the message."
	case "page_mentioned":
		return actor + " mentioned you in a page", "Open the page to see where."
	case "page_comment_mentioned":
		return "You were mentioned in a comment", "Someone mentioned you in a comment on a page."
	case "comment_mentioned":
		return "You were mentioned", "Someone mentioned you in a task comment."
	case "description_mentioned":
		return "You were mentioned", "Someone mentioned you in a task description."
	}
	return "You were assigned a task", "A task was assigned to you."
}

// NotificationTarget is the app path a notification opens, or "".
func NotificationTarget(n api.Notification) string {
	switch {
	case n.Kind == "chat_mentioned" && n.ChatConversationID != nil:
		return "/chat/" + *n.ChatConversationID
	case n.PageID != nil:
		return "/docs/" + *n.PageID
	case n.TaskID != nil:
		return "/tasks/" + *n.TaskID
	}
	return ""
}
