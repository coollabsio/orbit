package app

import (
	"cmp"
	"context"
	"slices"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/mobile"

	"github.com/coollabsio/orbit/apps/mygo/internal/api"
	"github.com/coollabsio/orbit/apps/mygo/internal/model"
)

type homeData struct {
	Tasks  []api.Task
	More   bool
	Unread []api.Notification
	Pages  []api.PageSummary
}

// home is the web's home page: a greeting, the open tasks assigned to me, unread activity and recent pages.
func (w *ws) home() {
	data := ui.NewAsync(w.version.Get, func(ctx context.Context, _ int) (homeData, error) {
		c := w.client()
		var d homeData
		var err error
		if d.Tasks, d.More, err = c.Tasks(ctx, w.id, api.TaskQuery{View: "mine", Limit: 50}); err != nil {
			return d, err
		}
		if d.Unread, err = c.Notifications(ctx, w.id, true); err != nil {
			return d, err
		}
		pages, err := c.Pages(ctx, w.id)
		if err != nil {
			return d, err
		}
		slices.SortFunc(pages, func(a, b api.PageSummary) int { return cmp.Compare(b.UpdatedAt, a.UpdatedAt) })
		d.Pages = pages[:min(len(pages), 5)]
		return d, nil
	})
	refreshing := ui.NewSignal(false)
	w.screen("Home", nil, func() {
		boundary(func() { ui.Refresh(data) }, func() {
			ui.ScrollView().PullToRefresh(refreshing, func() { w.changed(); refreshing.Set(false) }).Style(fill).Children(func() {
				ui.Column().Style(s.Width(s.Fill), s.Padding(0, 0, 24, 0)).Children(func() {
					ui.Text(func() string { return model.Greeting(w.state.Get().User.DisplayName, w.o.Now()) }).
						Style(s.FontSize(26), s.FontWeight(700), s.Padding(16, 16, 4, 16))
					ui.Text(func() string { wsp, _ := w.state.Get().Workspace(); return wsp.Name }).Style(muted, s.Padding(0, 16))
					ui.Dynamic(func() {
						d, meta := data.Get(), w.data.Get()
						open := slices.DeleteFunc(slices.Clone(d.Tasks), func(t api.Task) bool {
							cat := meta.Status[t.StatusID].Category
							return cat == "completed" || cat == "canceled"
						})
						mobile.Section("My tasks", func() {
							if len(open) == 0 {
								empty("No open tasks are assigned to you.")
							}
							for _, t := range open[:min(len(open), 8)] {
								w.taskRow(meta, t)
							}
							if len(open) > 8 || d.More {
								mobile.ListRow(mobile.RowOptions{Title: "All tasks", Disclosure: true}).OnClick(func() { w.tab.Set(1) })
							}
						})
						mobile.Section("Unread activity", func() {
							if len(d.Unread) == 0 {
								empty("You are all caught up.")
							}
							for _, n := range d.Unread[:min(len(d.Unread), 5)] {
								w.notificationRow(meta, n, nil)
							}
							if len(d.Unread) > 5 {
								mobile.ListRow(mobile.RowOptions{Title: "All activity", Disclosure: true}).OnClick(func() { w.tab.Set(4) })
							}
						})
						mobile.Section("Recent pages", func() {
							if len(d.Pages) == 0 {
								empty("No pages yet.")
							}
							for _, p := range d.Pages {
								mobile.ListRow(mobile.RowOptions{
									Title: model.PageTitle(p), Subtitle: "Edited " + model.Ago(p.UpdatedAt, w.o.Now()), Disclosure: true,
								}).OnClick(func() { w.router.Push("/docs/" + p.ID) })
							}
						})
					})
				})
			})
		})
	})
}
