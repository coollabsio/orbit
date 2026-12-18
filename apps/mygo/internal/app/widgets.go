package app

import (
	"cmp"
	"strconv"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/mobile"
)

func cmpOr(v, fallback string) string { return cmp.Or(v, fallback) }

func itoa(n int) string { return strconv.Itoa(n) }

// labeled shows a field's label above it, and names the field for screen readers.
func labeled(label string, input func() ui.Element) ui.Element {
	var el ui.Element
	ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
		ui.Text(label).AccessHidden(true).Style(s.FontSize(13), s.FontWeight(600))
		el = input().Label(label).Style(s.Width(s.Fill))
	})
	return el
}

// boundary shows a spinner while content waits for data, and the error with Try again when a fetch failed.
func boundary(retry func(), content func()) {
	ui.Errored(func(err error, reset func()) {
		centered(func() {
			ui.Text("Could not load this").Style(s.FontSize(17), s.FontWeight(600))
			ui.Text(message(err)).Style(muted, s.TextAlign(s.Center), s.MaxWidth(360))
			ui.Button("Try again").OnClick(func() {
				if retry != nil {
					retry()
				}
				reset()
			})
		})
	}, func() {
		ui.Loading(func() { centered(func() { ui.Spinner() }) }, content)
	})
}

// empty is the text of a list with nothing in it.
func empty(text string) {
	ui.Column().Style(s.Width(s.Fill), s.Padding(32, 24), s.Align(s.Center)).Children(func() {
		ui.Text(text).Style(muted, s.TextAlign(s.Center))
	})
}

// sectionTitle is a small heading over a group of rows.
func sectionTitle(text string) {
	ui.Text(text).Style(s.FontSize(13), s.FontWeight(600), muted, s.Padding(16, 16, 6, 16))
}

// dot is a small round swatch of a status or project color.
func dot(color string) {
	c := s.Palette.TextMuted
	if color != "" {
		c = s.Hex(color)
	}
	ui.Box().Style(s.Width(10), s.Height(10), s.Radius(5), s.Background(c), s.NoShrink(true))
}

// errorLine shows an error under a form, while there is one.
func errorLine(msg *ui.Signal[string]) {
	ui.Show(func() bool { return msg.Get() != "" }, func() {
		ui.Text(msg).Role(ui.RoleAlert).Style(s.TextColor(s.Palette.Danger), s.Padding(0, 16))
	})
}

// screen is a routed screen: the top bar with Back when there is a screen to go back to, and the body.
func (w *ws) screen(title string, trailing func(), body func()) {
	ui.Column().Style(fill).Children(func() {
		mobile.TopBar(mobile.TopBarOptions{
			Title: title,
			Leading: func() {
				ui.Show(w.router.CanGoBack, func() { ui.BackButton(w.router) })
			},
			Trailing: trailing,
		})
		ui.Box().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill)).Children(body)
	})
}

// iconButton is a button of the top bar with an icon only.
func iconButton(icon *ui.SVG, label string, onClick func()) {
	ui.ButtonBase().Label(label).Tooltip(label).OnClick(onClick).
		Style(s.Padding(8), s.Radius(8), s.TextColor(s.Palette.Accent)).
		Children(func() { ui.Icon(icon).Style(s.Width(22), s.Height(22)) })
}
