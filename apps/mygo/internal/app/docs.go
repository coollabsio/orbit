package app

import (
	"context"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/egoist/mygo/ui/mobile"

	"github.com/coollabsio/orbit/apps/mygo/internal/api"
	"github.com/coollabsio/orbit/apps/mygo/internal/model"
)

type docsData struct {
	Pages      []api.PageSummary
	Teamspaces []api.Teamspace
}

// docs is the docs sidebar of the web: each teamspace's page tree, then Private.
func (w *ws) docs() {
	data := ui.NewAsync(w.version.Get, func(ctx context.Context, _ int) (docsData, error) {
		ts, err := w.client().Teamspaces(ctx, w.id)
		if err != nil {
			return docsData{}, err
		}
		pages, err := w.client().Pages(ctx, w.id)
		return docsData{pages, ts}, err
	})
	refreshing := ui.NewSignal(false)
	busy := ui.NewSignal(false)
	newPage := func() {
		if busy.Peek() {
			return
		}
		busy.Set(true)
		private := true
		w.run(func(ctx context.Context) func() {
			p, err := w.client().CreatePage(ctx, w.id, api.NewPage{Title: "", Private: &private})
			return func() {
				busy.Set(false)
				if err != nil {
					w.c.Toast(message(err))
					return
				}
				w.changed()
				w.router.Push("/docs/" + p.ID + "?rename=1")
			}
		})
	}
	w.screen("Docs", func() { iconButton(iconPlus, "New page", newPage) }, func() {
		boundary(func() { ui.Refresh(data) }, func() {
			ui.ScrollView().PullToRefresh(refreshing, func() { ui.Refresh(data); refreshing.Set(false) }).Style(fill).Children(func() {
				ui.Dynamic(func() {
					d := data.Get()
					for _, space := range model.DocSpaces(d.Pages, d.Teamspaces) {
						mobile.Section(space.Name, func() {
							if len(space.Rows) == 0 {
								empty("No pages.")
							}
							for _, row := range space.Rows {
								sub := "Edited " + model.Ago(row.Page.UpdatedAt, w.o.Now())
								if row.Page.Kind != "" && row.Page.Kind != "page" {
									sub = strings.ToUpper(row.Page.Kind[:1]) + row.Page.Kind[1:] + " · " + sub
								}
								ui.Box().Style(s.Width(s.Fill), s.Padding(0, 0, 0, float32(row.Depth)*20)).Children(func() {
									mobile.ListRow(mobile.RowOptions{Title: model.PageTitle(row.Page), Subtitle: sub, Disclosure: true}).
										OnClick(func() { w.router.Push("/docs/" + row.Page.ID) })
								})
							}
						})
					}
				})
			})
		})
	})
}

// page shows a page's content. The body is edited on the web: its editor is a shared Yjs document over the
// collaboration socket, which this app does not speak yet. The title is renamed here.
func (w *ws) page(id string) {
	data := ui.NewAsync(w.version.Get, func(ctx context.Context, _ int) (api.Page, error) {
		return w.client().Page(ctx, w.id, id)
	})
	renaming := ui.NewSignal(ui.Untrack(func() string { return w.router.Query("rename") }) == "1")
	errMsg := ui.NewSignal("")
	w.screen("Page", func() {
		ui.Button("Rename").OnClick(func() { renaming.Set(true) })
	}, func() {
		boundary(func() { ui.Refresh(data) }, func() {
			ui.Dynamic(func() {
				p := data.Get()
				name := ui.NewSignal(p.Title)
				save := func() {
					title := strings.TrimSpace(name.Peek())
					w.run(func(ctx context.Context) func() {
						_, err := w.client().RenamePage(ctx, w.id, p.PageSummary, title)
						return func() {
							if err != nil {
								errMsg.Set(message(err))
								return
							}
							errMsg.Set("")
							renaming.Set(false)
							w.changed()
						}
					})
				}
				ui.ScrollView().Style(fill).Children(func() {
					ui.Column().Style(s.Width(s.Fill), s.MaxWidth(760), s.Gap(12), s.Padding(16)).Children(func() {
						ui.Show(renaming, func() {
							labeled("Title", func() ui.Element {
								return ui.TextInput(name).Placeholder("Untitled").OnSubmit(save).Element
							}).AutoFocus()
							ui.Row().Style(s.Gap(8)).Children(func() {
								ui.PrimaryButton("Save").OnClick(save)
								ui.Button("Cancel").OnClick(func() { name.Set(p.Title); renaming.Set(false) })
							})
						}, func() {
							ui.Text(model.PageTitle(p.PageSummary)).Selectable().Style(s.FontSize(26), s.FontWeight(700))
						})
						errorLine(errMsg)
						ui.Text("Edited "+model.Ago(p.UpdatedAt, w.o.Now())+". Edit the page body on the web.").Style(muted, s.FontSize(13))
						if p.LockedAt != nil {
							ui.Text("This page is locked.").Style(muted, s.FontSize(13))
						}
						if md := model.BlocksMarkdown(p.Content); strings.TrimSpace(md) != "" {
							markdown.View(md, &markdown.Options{})
						} else {
							ui.Text("This page is empty.").Style(muted)
						}
					})
				})
			})
		})
	})
}
