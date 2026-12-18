package app

import (
	"context"
	"slices"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/egoist/mygo/ui/mobile"

	"github.com/coollabsio/orbit/apps/mygo/internal/api"
	"github.com/coollabsio/orbit/apps/mygo/internal/model"
)

// taskRow is a task in a list: its status color, key and title, then priority and due date.
func (w *ws) taskRow(d wsData, t api.Task) {
	sub := []string{model.TaskKey(d.Project, t)}
	if st, ok := d.Status[t.StatusID]; ok {
		sub = append(sub, st.Name)
	}
	if t.Priority != "" && t.Priority != "none" {
		sub = append(sub, model.PriorityLabel(t.Priority))
	}
	if due := model.Due(t.DueAt, w.o.Now()); due != "" {
		sub = append(sub, due)
	}
	mobile.ListRow(mobile.RowOptions{
		Title:      t.Title,
		Subtitle:   strings.Join(sub, " · "),
		Leading:    func() { dot(d.Status[t.StatusID].Color) },
		Disclosure: true,
	}).OnClick(func() { w.router.Push("/tasks/" + t.ID) })
}

// tasks is a project's task list, grouped by status, with a search.
func (w *ws) tasks() {
	query := ui.NewSignal("")
	refreshing := ui.NewSignal(false)
	selected := w.lastProject
	w.screen("Tasks", func() {
		iconButton(iconPlus, "New task", func() { w.router.Push("/tasks/new?project=" + selected) })
	}, func() {
		boundary(func() { ui.Refresh(w.data) }, func() {
			d := w.data.Get()
			if len(d.Projects) == 0 {
				empty("This workspace has no projects yet. Create one on the web.")
				return
			}
			project := ui.NewSignal(chooseProject(d, selected))
			ui.Watch(project.Get, func(id, _ string) { selected, w.lastProject = id, id })
			type key struct {
				project string
				version int
			}
			list := ui.NewAsync(func() key { return key{project.Get(), w.version.Get()} }, func(ctx context.Context, k key) ([]api.Task, error) {
				tasks, _, err := w.client().Tasks(ctx, w.id, api.TaskQuery{ProjectID: k.project})
				return tasks, err
			})
			ids := make([]string, len(d.Projects))
			for i, p := range d.Projects {
				ids[i] = p.ID
			}
			ui.Column().Style(fill).Children(func() {
				ui.Column().Style(s.Width(s.Fill), s.Gap(8), s.Padding(8, 16)).Children(func() {
					ui.SelectNamed(project, ids, func(id string) string { return d.Project[id].Name }).Label("Project").Style(s.Width(s.Fill))
					ui.TextInput(query).Placeholder("Search tasks").Search().Keyboard(ui.KeyboardSearch).Label("Search tasks").Style(s.Width(s.Fill))
				})
				ui.ScrollView().PullToRefresh(refreshing, func() { ui.Refresh(list); refreshing.Set(false) }).
					Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill)).Children(func() {
					boundary(func() { ui.Refresh(list) }, func() {
						ui.Dynamic(func() {
							tasks := model.FilterTasks(list.Get(), d.Project, query.Get())
							groups := model.GroupTasks(tasks, d.Statuses[project.Get()], false)
							if len(groups) == 0 {
								if query.Get() != "" {
									empty("No task matches the search.")
								} else {
									empty("No tasks in this project yet.")
								}
								return
							}
							for _, g := range groups {
								mobile.Section(g.Status.Name, func() {
									for _, t := range g.Tasks {
										w.taskRow(d, t)
									}
								})
							}
						})
					})
				})
			})
		})
	})
}

type taskDetail struct {
	Task     api.Task
	Comments []api.Comment
}

// task is a task's page: title, status and priority (changed here), assignees, description and comments.
func (w *ws) task(id string) {
	detail := ui.NewAsync(w.version.Get, func(ctx context.Context, _ int) (taskDetail, error) {
		t, err := w.client().Task(ctx, w.id, id)
		if err != nil {
			return taskDetail{}, err
		}
		comments, err := w.client().Comments(ctx, w.id, id)
		return taskDetail{t, comments}, err
	})
	errMsg := ui.NewSignal("")
	confirmTrash := ui.NewSignal(false)
	w.screen("Task", nil, func() {
		boundary(func() { ui.Refresh(detail) }, func() {
			ui.Dynamic(func() {
				d, meta := detail.Get(), w.data.Get()
				t := d.Task
				update := func(change api.TaskChange) {
					change.ExpectedVersion = t.Version
					w.run(func(ctx context.Context) func() {
						_, err := w.client().UpdateTask(ctx, w.id, t.ID, change)
						return func() {
							errMsg.Set(message(err))
							w.changed()
						}
					})
				}
				status := ui.NewSignal(t.StatusID)
				priority := ui.NewSignal(cmpOr(t.Priority, "none"))
				ui.Watch(status.Get, func(v, _ string) {
					if v != t.StatusID {
						update(api.TaskChange{StatusID: &v})
					}
				})
				ui.Watch(priority.Get, func(v, _ string) {
					if v != cmpOr(t.Priority, "none") {
						update(api.TaskChange{Priority: &v})
					}
				})
				statusIDs := []string{}
				for _, st := range model.GroupTasks(nil, meta.Statuses[t.ProjectID], true) {
					statusIDs = append(statusIDs, st.Status.ID)
				}
				ui.ScrollView().Style(fill).Children(func() {
					ui.Column().Style(s.Width(s.Fill), s.Gap(12), s.Padding(16)).Children(func() {
						ui.Text(model.TaskKey(meta.Project, t)+" · "+meta.Project[t.ProjectID].Name).Style(muted, s.FontSize(13))
						ui.Text(t.Title).Selectable().Style(s.FontSize(22), s.FontWeight(700))
						errorLine(errMsg)
						ui.Row().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
							ui.SelectNamed(status, statusIDs, func(id string) string { return meta.Status[id].Name }).Label("Status").Style(s.Grow(1))
							ui.SelectNamed(priority, api.Priorities, model.PriorityLabel).Label("Priority").Style(s.Grow(1))
						})
						var who []string
						for _, uid := range t.AssigneeIDs {
							who = append(who, cmpOr(meta.name(uid), "Someone"))
						}
						facts := []string{"Assignees: " + cmpOr(strings.Join(who, ", "), "nobody")}
						if due := model.Due(t.DueAt, w.o.Now()); due != "" {
							facts = append(facts, "Due: "+due)
						}
						if t.SubIssues > 0 {
							facts = append(facts, "Sub-issues: "+itoa(t.SubClosed)+" of "+itoa(t.SubIssues)+" done")
						}
						if t.Blocked {
							facts = append(facts, "Blocked by another task")
						}
						for _, f := range facts {
							ui.Text(f).Style(muted)
						}
						if strings.TrimSpace(t.Description) != "" {
							markdown.View(t.Description, &markdown.Options{PreserveLineBreaks: true})
						} else {
							ui.Text("No description.").Style(muted)
						}
						ui.Divider()
						ui.Text("Comments").Style(s.FontSize(17), s.FontWeight(600))
						if len(d.Comments) == 0 {
							ui.Text("No comments yet.").Style(muted)
						}
						for _, cm := range d.Comments {
							ui.Column().Style(s.Width(s.Fill), s.Gap(4), s.Padding(10, 12), s.Radius(10), s.Background(s.Palette.Surface)).Children(func() {
								ui.Text(cmpOr(meta.name(cm.AuthorID), "Someone")+" · "+model.Ago(cm.CreatedAt, w.o.Now())).Style(muted, s.FontSize(13))
								markdown.View(cm.Body, &markdown.Options{PreserveLineBreaks: true})
							})
						}
						w.commentBox(t.ID, func() { ui.Refresh(detail) })
						ui.Button("Move to trash").OnClick(func() { confirmTrash.Set(true) }).Style(s.TextColor(s.Palette.Danger))
					})
				})
				mobile.ActionSheet(confirmTrash, mobile.ActionSheetOptions{Title: "Move this task to the trash?", Message: "You can restore it from the trash on the web.", Cancel: "Cancel"},
					mobile.Action{Label: "Move to trash", Destructive: true, OnTap: func() {
						w.run(func(ctx context.Context) func() {
							err := w.client().TrashTask(ctx, w.id, t)
							return func() {
								if err != nil {
									errMsg.Set(message(err))
									return
								}
								w.changed()
								w.router.Back()
								w.c.Toast("Task moved to the trash")
							}
						})
					}})
			})
		})
	})
}

func (w *ws) commentBox(taskID string, sent func()) {
	body := ui.NewSignal("")
	busy := ui.NewSignal(false)
	errMsg := ui.NewSignal("")
	send := func() {
		text := strings.TrimSpace(body.Peek())
		if text == "" || busy.Peek() {
			return
		}
		busy.Set(true)
		w.run(func(ctx context.Context) func() {
			_, err := w.client().AddComment(ctx, w.id, taskID, text)
			return func() {
				busy.Set(false)
				if err != nil {
					errMsg.Set(message(err))
					return
				}
				errMsg.Set("")
				body.Set("")
				sent()
			}
		})
	}
	ui.TextArea(body).Lines(2, 8).Placeholder("Leave a comment").Label("Comment").Style(s.Width(s.Fill))
	errorLine(errMsg)
	ui.PrimaryButton("Comment").Disabled(func() bool { return busy.Get() || strings.TrimSpace(body.Get()) == "" }).OnClick(send)
}

// newTask creates a task in a project, in the project's first status of the backlog or todo.
func (w *ws) newTask(projectID string) {
	title := ui.NewSignal("")
	desc := ui.NewSignal("")
	priority := ui.NewSignal("none")
	busy := ui.NewSignal(false)
	errMsg := ui.NewSignal("")
	w.screen("New task", nil, func() {
		boundary(func() { ui.Refresh(w.data) }, func() {
			d := w.data.Get()
			if len(d.Projects) == 0 {
				empty("This workspace has no projects yet. Create one on the web.")
				return
			}
			project := ui.NewSignal(chooseProject(d, projectID))
			ids := make([]string, len(d.Projects))
			for i, p := range d.Projects {
				ids[i] = p.ID
			}
			create := func() {
				t := strings.TrimSpace(title.Peek())
				if t == "" || busy.Peek() {
					return
				}
				status := firstOpenStatus(d.Statuses[project.Peek()])
				if status == "" {
					errMsg.Set("This project has no status to put the task in.")
					return
				}
				busy.Set(true)
				nt := api.NewTask{Title: t, Description: strings.TrimSpace(desc.Peek()), ProjectID: project.Peek(), StatusID: status, Priority: priority.Peek()}
				w.run(func(ctx context.Context) func() {
					created, err := w.client().CreateTask(ctx, w.id, nt)
					return func() {
						busy.Set(false)
						if err != nil {
							errMsg.Set(message(err))
							return
						}
						w.changed()
						w.router.Replace("/tasks/" + created.ID)
					}
				})
			}
			ui.ScrollView().Style(fill).Children(func() {
				ui.Column().Style(s.Width(s.Fill), s.Gap(12), s.Padding(16)).Children(func() {
					labeled("Title", func() ui.Element {
						return ui.TextInput(title).Placeholder("What needs to be done?").OnSubmit(create).Element
					}).AutoFocus()
					labeled("Project", func() ui.Element {
						return ui.SelectNamed(project, ids, func(id string) string { return d.Project[id].Name })
					})
					labeled("Priority", func() ui.Element {
						return ui.SelectNamed(priority, api.Priorities, model.PriorityLabel)
					})
					labeled("Description", func() ui.Element {
						return ui.TextArea(desc).Lines(4, 12).Placeholder("Markdown is supported").Element
					})
					errorLine(errMsg)
					ui.PrimaryButton(func() string {
						if busy.Get() {
							return "Creating…"
						}
						return "Create task"
					}).Disabled(func() bool { return busy.Get() || strings.TrimSpace(title.Get()) == "" }).OnClick(create)
				})
			})
		})
	})
}

// chooseProject is the project id if the workspace has it, else its first project.
func chooseProject(d wsData, id string) string {
	if slices.ContainsFunc(d.Projects, func(p api.Project) bool { return p.ID == id }) {
		return id
	}
	return d.Projects[0].ID
}

// firstOpenStatus is where a new task goes: the first unstarted status, else the first backlog one, else any.
func firstOpenStatus(statuses []api.Status) string {
	groups := model.GroupTasks(nil, statuses, true)
	for _, cat := range []string{"unstarted", "backlog"} {
		for _, g := range groups {
			if g.Status.Category == cat {
				return g.Status.ID
			}
		}
	}
	if len(groups) > 0 {
		return groups[0].Status.ID
	}
	return ""
}
