package app

import (
	"context"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/mobile"

	"github.com/coollabsio/orbit/apps/mygo/internal/api"
	"github.com/coollabsio/orbit/apps/mygo/internal/model"
)

// notificationRow is a notification as the inbox shows it; a tap marks it read and opens what it is about.
func (w *ws) notificationRow(d wsData, n api.Notification, read func()) {
	title, body := model.NotificationCopy(n, d.name(n.ActorUserID))
	target := model.NotificationTarget(n)
	mobile.ListRow(mobile.RowOptions{
		Title:    title,
		Subtitle: body + " · " + model.Ago(n.CreatedAt, w.o.Now()),
		Leading: func() {
			if n.ReadAt == nil {
				ui.Box().Style(s.Width(8), s.Height(8), s.Radius(4), s.Background(s.Palette.Accent), s.NoShrink(true)).Label("Unread")
			} else {
				ui.Box().Style(s.Width(8), s.Height(8), s.NoShrink(true))
			}
		},
		Disclosure: target != "",
	}).OnClick(func() {
		if n.ReadAt == nil {
			w.run(func(ctx context.Context) func() {
				err := w.client().MarkNotificationRead(ctx, w.id, n.ID)
				return func() {
					if err == nil && read != nil {
						read()
					}
				}
			})
		}
		if target != "" {
			w.router.Push(target)
		}
	})
}

// activity is the inbox: all, unread or mentions, with Mark all read.
func (w *ws) activity() {
	filter := ui.NewSignal(0)
	refreshing := ui.NewSignal(false)
	type key struct{ unread, version int }
	list := ui.NewAsync(func() key {
		u := 0
		if filter.Get() == 1 {
			u = 1
		}
		return key{u, w.version.Get()}
	}, func(ctx context.Context, k key) ([]api.Notification, error) {
		return w.client().Notifications(ctx, w.id, k.unread == 1)
	})
	markAll := func() {
		w.run(func(ctx context.Context) func() {
			err := w.client().MarkAllNotificationsRead(ctx, w.id)
			return func() {
				if err != nil {
					w.c.Toast(message(err))
					return
				}
				w.changed()
			}
		})
	}
	w.screen("Activity", func() { ui.Button("Mark all read").OnClick(markAll) }, func() {
		ui.Column().Style(fill).Children(func() {
			ui.Box().Style(s.Width(s.Fill), s.Padding(8, 16)).Children(func() {
				ui.Segmented(filter, "All", "Unread", "Mentions").Label("Show").Style(s.Width(s.Fill))
			})
			ui.ScrollView().PullToRefresh(refreshing, func() { ui.Refresh(list); refreshing.Set(false) }).
				Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill)).Children(func() {
				boundary(func() { ui.Refresh(list) }, func() {
					ui.Dynamic(func() {
						items, meta := list.Get(), w.data.Get()
						var shown []api.Notification
						for _, n := range items {
							if filter.Get() != 2 || model.IsMention(n) {
								shown = append(shown, n)
							}
						}
						if len(shown) == 0 {
							empty([]string{"No activity yet.", "You are all caught up.", "No mentions."}[filter.Get()])
							return
						}
						mobile.Section("", func() {
							for _, n := range shown {
								w.notificationRow(meta, n, func() { ui.Refresh(list) })
							}
						})
					})
				})
			})
		})
	})
}
