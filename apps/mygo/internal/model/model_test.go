package model

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/apps/mygo/internal/api"
)

func ptr[T any](v T) *T { return &v }

func TestTaskKeyAndFilter(t *testing.T) {
	projects := map[string]api.Project{"p": {ID: "p", Key: "GEN"}}
	tasks := []api.Task{{ProjectID: "p", Number: 12, Title: "Ship the app"}, {ProjectID: "gone", Number: 3, Title: "Other"}}
	if got := TaskKey(projects, tasks[0]); got != "GEN-12" {
		t.Errorf("TaskKey = %q", got)
	}
	if got := TaskKey(projects, tasks[1]); got != "#3" {
		t.Errorf("TaskKey without project = %q", got)
	}
	if got := FilterTasks(tasks, projects, "gen-1"); len(got) != 1 || got[0].Number != 12 {
		t.Errorf("filter by key = %v", got)
	}
	if got := FilterTasks(tasks, projects, " SHIP "); len(got) != 1 {
		t.Errorf("filter by title = %v", got)
	}
	if got := FilterTasks(tasks, projects, ""); len(got) != 2 {
		t.Errorf("empty filter = %v", got)
	}
}

func TestGroupTasks(t *testing.T) {
	statuses := []api.Status{
		{ID: "done", Name: "Done", Category: "completed", Position: 3},
		{ID: "todo", Name: "Todo", Category: "unstarted", Position: 1},
		{ID: "back", Name: "Backlog", Category: "unstarted", Position: 0},
		{ID: "doing", Name: "In Progress", Category: "started", Position: 2},
	}
	tasks := []api.Task{
		{ID: "a", StatusID: "todo", Priority: "low", Number: 1},
		{ID: "b", StatusID: "todo", Priority: "urgent", Number: 2},
		{ID: "c", StatusID: "todo", Priority: "low", Number: 5},
		{ID: "d", StatusID: "doing", Number: 3},
		{ID: "e", StatusID: "missing", Number: 4},
	}
	groups := GroupTasks(tasks, statuses, false)
	var names []string
	for _, g := range groups {
		names = append(names, g.Status.Name)
	}
	if strings.Join(names, ",") != "In Progress,Todo,No status" {
		t.Fatalf("groups = %v", names)
	}
	var ids []string
	for _, tk := range groups[1].Tasks {
		ids = append(ids, tk.ID)
	}
	if strings.Join(ids, ",") != "b,c,a" {
		t.Errorf("Todo order = %v, want urgent first, then newest", ids)
	}
	if all := GroupTasks(nil, statuses, true); len(all) != 4 || all[0].Status.ID != "doing" || all[1].Status.ID != "back" {
		t.Errorf("keepEmpty = %+v", all)
	}
}

func TestAgoAndDue(t *testing.T) {
	now := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)
	for iso, want := range map[string]string{
		"2026-12-18T14:59:30Z": "just now",
		"2026-12-18T14:55:00Z": "5m ago",
		"2026-12-18T12:00:00Z": "3h ago",
		"2026-12-17T09:00:00Z": "Yesterday",
		"2026-09-04T09:00:00Z": "Sep 4",
		"2025-09-04T09:00:00Z": "Sep 4, 2025",
		"nonsense":             "",
	} {
		if got := Ago(iso, now); got != want {
			t.Errorf("Ago(%s) = %q, want %q", iso, got, want)
		}
	}
	for iso, want := range map[string]string{
		"2026-12-18T23:00:00Z": "Today",
		"2026-12-19T10:00:00Z": "Tomorrow",
		"2026-12-10T10:00:00Z": "Overdue · Dec 10",
		"2027-01-05T10:00:00Z": "Jan 5",
	} {
		if got := Due(ptr(iso), now); got != want {
			t.Errorf("Due(%s) = %q, want %q", iso, got, want)
		}
	}
	if Due(nil, now) != "" {
		t.Error("no due date must show nothing")
	}
}

func TestGreetingInitialsPriority(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 1, 1, h, 0, 0, 0, time.UTC) }
	if g := Greeting("Ada Lovelace", at(9)); g != "Good morning, Ada" {
		t.Error(g)
	}
	if g := Greeting("", at(14)); g != "Good afternoon" {
		t.Error(g)
	}
	if g := Greeting("Ada", at(21)); g != "Good evening, Ada" {
		t.Error(g)
	}
	if Initials("orbit member") != "OM" || Initials("") != "?" || Initials("Ada") != "A" {
		t.Error("Initials")
	}
	if PriorityLabel("none") != "No priority" || PriorityLabel("urgent") != "Urgent" {
		t.Error("PriorityLabel")
	}
}

func TestDocSpaces(t *testing.T) {
	ts := []api.Teamspace{{ID: "t2", Name: "Eng", Position: 1}, {ID: "t1", Name: "General", Position: 0}}
	pages := []api.PageSummary{
		{ID: "a", Title: "Handbook", TeamspaceID: ptr("t1"), Position: 1},
		{ID: "b", Title: "Intro", TeamspaceID: ptr("t1"), Position: 0},
		{ID: "a1", Title: "Child", ParentID: ptr("a"), TeamspaceID: ptr("t1")},
		{ID: "a1x", Title: "Grandchild", ParentID: ptr("a1"), TeamspaceID: ptr("t1")},
		{ID: "p", Title: "", Icon: ptr("📝"), Private: true},
		{ID: "orphan", Title: "Lost parent", ParentID: ptr("deleted"), TeamspaceID: ptr("t2")},
	}
	spaces := DocSpaces(pages, ts)
	if len(spaces) != 3 || spaces[0].Name != "General" || spaces[1].Name != "Eng" || spaces[2].Name != "Private" {
		t.Fatalf("spaces = %+v", spaces)
	}
	var got []string
	for _, r := range spaces[0].Rows {
		got = append(got, strings.Repeat(">", r.Depth)+r.Page.ID)
	}
	if strings.Join(got, " ") != "b a >a1 >>a1x" {
		t.Errorf("General rows = %v", got)
	}
	if len(spaces[1].Rows) != 1 || spaces[1].Rows[0].Page.ID != "orphan" {
		t.Errorf("a page with a missing parent must show at the top: %+v", spaces[1].Rows)
	}
	if PageTitle(spaces[2].Rows[0].Page) != "📝 Untitled" {
		t.Errorf("PageTitle = %q", PageTitle(spaces[2].Rows[0].Page))
	}
}

func TestBlocksMarkdown(t *testing.T) {
	src := `[
 {"type":"heading","props":{"level":2},"content":[{"type":"text","text":"Plan","styles":{}}],"children":[]},
 {"type":"paragraph","content":[{"type":"text","text":"Ship ","styles":{}},{"type":"text","text":"now","styles":{"bold":true}},{"type":"text","text":" with ","styles":{}},{"type":"link","href":"https://orbit.dev","content":[{"type":"text","text":"Orbit","styles":{}}]},{"type":"mention","props":{"name":"Ada"}}],"children":[]},
 {"type":"bulletListItem","content":[{"type":"text","text":"one","styles":{}}],"children":[{"type":"bulletListItem","content":[{"type":"text","text":"nested","styles":{}}],"children":[]}]},
 {"type":"numberedListItem","content":[{"type":"text","text":"first","styles":{}}],"children":[]},
 {"type":"numberedListItem","content":[{"type":"text","text":"second","styles":{}}],"children":[]},
 {"type":"checkListItem","props":{"checked":true},"content":[{"type":"text","text":"done","styles":{}}],"children":[]},
 {"type":"codeBlock","props":{"language":"go"},"content":[{"type":"text","text":"x := 1","styles":{}}],"children":[]},
 {"type":"table","content":{"type":"tableContent","rows":[{"cells":[[{"type":"text","text":"A","styles":{}}],[{"type":"text","text":"B","styles":{}}]]},{"cells":[[{"type":"text","text":"1","styles":{}}],[{"type":"text","text":"2","styles":{}}]]}]},"children":[]},
 {"type":"database","props":{},"children":[]}
]`
	var content []json.RawMessage
	if err := json.Unmarshal([]byte(src), &content); err != nil {
		t.Fatal(err)
	}
	got := BlocksMarkdown(content)
	for _, want := range []string{
		"## Plan",
		"Ship **now** with [Orbit](https://orbit.dev)@Ada",
		"- one\n  - nested",
		"1. first\n2. second",
		"- [x] done",
		"```go\nx := 1\n```",
		"| A | B |\n| --- | --- |\n| 1 | 2 |",
		"*(database: open this page on the web to see it)*",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("markdown lacks %q:\n%s", want, got)
		}
	}
	if BlocksMarkdown(nil) != "" {
		t.Error("an empty page must give empty Markdown")
	}
}

func TestChat(t *testing.T) {
	people := PeopleByUser([]api.Member{{UserID: "me", DisplayName: "Me"}, {UserID: "ada", DisplayName: "Ada"}})
	ch := api.Conversation{ID: "c1", Kind: "public", Name: "general"}
	dm := api.Conversation{ID: "d1", Kind: "dm", MemberIDs: []string{"me", "ada"}, LastMessageAt: ptr("2026-12-18T10:00:00Z")}
	self := api.Conversation{ID: "d2", Kind: "dm", SelfDM: true, MemberIDs: []string{"me"}, LastMessageAt: ptr("2026-12-18T11:00:00Z")}
	if ConversationName(ch, people, "me") != "#general" || ConversationName(dm, people, "me") != "Ada" || ConversationName(self, people, "me") != "Me (you)" {
		t.Error("ConversationName")
	}
	cat := api.Conversation{ID: "c2", Kind: "public", Name: "eng", CategoryID: ptr("k1")}
	fav := api.Conversation{ID: "c3", Kind: "public", Name: "design"}
	arch := api.Conversation{ID: "c4", Kind: "public", Name: "old", Archived: true}
	sections := ChatSections([]api.Conversation{dm, ch, cat, fav, self, arch}, []api.ChatCategory{{ID: "k1", Name: "Teams"}},
		map[string]api.ConversationState{"c3": {Favorite: true}})
	var got []string
	for _, s := range sections {
		var ids []string
		for _, c := range s.Conversations {
			ids = append(ids, c.ID)
		}
		got = append(got, s.Name+":"+strings.Join(ids, ","))
	}
	if strings.Join(got, " ") != "Favorites:c3 Channels:c1 Teams:c2 Direct messages:d2,d1" {
		t.Errorf("sections = %v", got)
	}
}

func TestNotifications(t *testing.T) {
	n := api.Notification{Kind: "chat_mentioned", ChatConversationID: ptr("c1")}
	if title, _ := NotificationCopy(n, "Ada"); title != "Ada mentioned you in chat" {
		t.Error(title)
	}
	if NotificationTarget(n) != "/chat/c1" || !IsMention(n) {
		t.Error("chat mention target")
	}
	a := api.Notification{Kind: "task_assigned", TaskID: ptr("t1")}
	if title, _ := NotificationCopy(a, ""); title != "You were assigned a task" || NotificationTarget(a) != "/tasks/t1" || IsMention(a) {
		t.Error("assignment")
	}
	if NotificationTarget(api.Notification{Kind: "x"}) != "" {
		t.Error("a notification without a target must open nothing")
	}
}

func TestClosed(t *testing.T) {
	for cat, want := range map[string]bool{"started": false, "unstarted": false, "completed": true, "cancelled": true, "duplicate": true} {
		if Closed(cat) != want {
			t.Errorf("Closed(%q) = %v", cat, !want)
		}
	}
}

func TestMentionText(t *testing.T) {
	people := PeopleByUser([]api.Member{{UserID: "01a28a40-1a84-7a60", DisplayName: "Ada Lovelace"}})
	got := MentionText("<@01a28a40-1a84-7a60> and <@01a28a40-ffff-0000> look", people)
	if want := "**@Ada Lovelace** and @someone look"; got != want {
		t.Errorf("MentionText = %q, want %q", got, want)
	}
}
