package app

import (
	"context"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/mobile"

	"github.com/coollabsio/orbit/apps/mygo/internal/api"
	"github.com/coollabsio/orbit/apps/mygo/internal/model"
)

// wsData is what every screen of a workspace shows names and colors with.
type wsData struct {
	Members  []api.Member
	People   map[string]api.Member // by user id
	Projects []api.Project
	Project  map[string]api.Project
	Statuses map[string][]api.Status // by project id
	Status   map[string]api.Status
}

func (d wsData) name(userID string) string {
	if m, ok := d.People[userID]; ok {
		if m.DisplayName != "" {
			return m.DisplayName
		}
		return m.Email
	}
	return ""
}

// ws is the signed-in shell of one workspace: its router and data. Switching workspace makes a new one.
type ws struct {
	*App
	id      string
	data    *ui.Async[wsData]
	version *ui.Signal[int]
	// lastProject is the project the task list showed last.
	lastProject string
}

// changed makes the lists of the workspace load again, after a write.
func (w *ws) changed() { w.version.Update(func(v int) int { return v + 1 }) }

func (w *ws) me() api.User { return w.state.Peek().User }

var tabRoots = []string{"/home", "/tasks", "/docs", "/chat", "/activity", "/settings"}

var tabs = []mobile.BarButton{
	{Label: "Home", Icon: barIcon(iconHome)},
	{Label: "Tasks", Icon: barIcon(iconTasks)},
	{Label: "Docs", Icon: barIcon(iconDocs)},
	{Label: "Chat", Icon: barIcon(iconChat)},
	{Label: "Activity", Icon: barIcon(iconActivity)},
	{Label: "Settings", Icon: barIcon(iconSettings)},
}

func tabOf(path string) int {
	for i, root := range tabRoots {
		if path == root || strings.HasPrefix(path, root+"/") {
			return i
		}
	}
	return 0
}

func (a *App) shell(workspaceID string) {
	w := &ws{App: a, id: workspaceID, version: ui.NewSignal(0)}
	w.data = ui.NewAsync(func() string { return workspaceID }, w.loadData)
	start := tabRoots[ui.Untrack(a.tab.Get)]
	if a.pending != "" {
		start, a.pending = a.pending, ""
	}
	w.router = ui.NewRouter(start)
	a.router = w.router
	ui.OnCleanup(func() {
		if a.router == w.router {
			a.router = nil
		}
	})
	ui.Watch(a.tab.Get, func(tab, _ int) {
		if tabOf(ui.Untrack(w.router.Path)) != tab {
			w.router.Reset(tabRoots[tab])
		}
	})
	ui.Watch(func() int { return tabOf(w.router.Path()) }, func(tab, _ int) {
		if a.tab.Peek() != tab {
			a.tab.Set(tab)
		}
	})
	ui.Column().Style(fill).Children(func() {
		w.router.View(func(r *ui.Route) {
			switch {
			case r.Match("/home"):
				r.Title("Home")
				w.home()
			case r.Match("/tasks"):
				r.Title("Tasks")
				w.tasks()
			case r.Match("/tasks/new"):
				r.Title("New task")
				w.newTask(r.Query("project"))
			case r.Match("/tasks/{id}"):
				r.Title("Task")
				w.task(r.Param("id"))
			case r.Match("/docs"):
				r.Title("Docs")
				w.docs()
			case r.Match("/docs/{id}"):
				r.Title("Page")
				w.page(r.Param("id"))
			case r.Match("/chat"):
				r.Title("Chat")
				w.chats()
			case r.Match("/chat/{id}"):
				r.Title("Conversation")
				w.conversation(r.Param("id"))
			case r.Match("/activity"):
				r.Title("Activity")
				w.activity()
			case r.Match("/settings"):
				r.Title("Settings")
				w.settings()
			case r.Match("/settings/profile"):
				r.Title("Profile")
				w.profile()
			case r.Match("/settings/sessions"):
				r.Title("Sessions")
				w.sessions()
			case r.Match("/settings/notifications"):
				r.Title("Notifications")
				w.notifications()
			case r.Match("/settings/workspaces"):
				r.Title("Workspaces")
				w.workspaces()
			default:
				w.screen("Not found", nil, func() { empty("This screen is not in the app.") })
			}
		}).Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill))
		mobile.BottomBar(a.tab, tabs...)
	})
}

func (w *ws) loadData(ctx context.Context, id string) (wsData, error) {
	c := w.client()
	members, err := c.Members(ctx, id)
	if err != nil {
		return wsData{}, err
	}
	projects, err := c.Projects(ctx, id)
	if err != nil {
		return wsData{}, err
	}
	d := wsData{
		Members:  members,
		People:   model.PeopleByUser(members),
		Projects: projects,
		Project:  model.ByID(projects, func(p api.Project) string { return p.ID }),
		Statuses: map[string][]api.Status{},
		Status:   map[string]api.Status{},
	}
	for _, p := range projects {
		st, err := c.Statuses(ctx, id, p.ID)
		if err != nil {
			return wsData{}, err
		}
		d.Statuses[p.ID] = st
		for _, x := range st {
			d.Status[x.ID] = x
		}
	}
	return d, nil
}

// firstWorkspace shows when the account has no workspace yet.
func (a *App) firstWorkspace() {
	name := ui.NewSignal("")
	busy := ui.NewSignal(false)
	errMsg := ui.NewSignal("")
	create := func() {
		n := strings.TrimSpace(name.Peek())
		if n == "" || busy.Peek() {
			return
		}
		busy.Set(true)
		a.run(func(ctx context.Context) func() {
			wsp, err := a.client().CreateWorkspace(ctx, n)
			return func() {
				busy.Set(false)
				if err != nil {
					errMsg.Set(message(err))
					return
				}
				a.state.Set(a.mgr.AddWorkspace(a.state.Peek(), wsp))
			}
		})
	}
	centered(func() {
		ui.Column().Style(form).Children(func() {
			ui.Text("Create a workspace").Style(title)
			ui.Text("A workspace holds your team's tasks, docs and chat.").Style(muted)
			labeled("Name", func() ui.Element {
				return ui.TextInput(name).Placeholder("Acme").OnSubmit(create).Element
			})
			errorLine(errMsg)
			ui.PrimaryButton("Create workspace").Disabled(func() bool { return busy.Get() || strings.TrimSpace(name.Get()) == "" }).
				OnClick(create).Style(field)
			ui.Button("Sign out").OnClick(a.signOut).Style(field)
		})
	})
}
