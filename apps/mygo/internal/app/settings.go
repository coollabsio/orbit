package app

import (
	"context"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/mobile"

	"github.com/coollabsio/orbit/apps/mygo/internal/api"
	"github.com/coollabsio/orbit/apps/mygo/internal/model"
	"github.com/coollabsio/orbit/apps/mygo/internal/push"
)

func (w *ws) settings() {
	w.screen("Settings", nil, func() {
		ui.ScrollView().Style(fill).Children(func() {
			ui.Column().Style(s.Width(s.Fill), s.Padding(0, 0, 24, 0)).Children(func() {
				ui.Dynamic(func() {
					st := w.state.Get()
					wsp, _ := st.Workspace()
					mobile.Section("Account", func() {
						mobile.ListRow(mobile.RowOptions{
							Title: cmpOr(st.User.DisplayName, st.User.Email), Subtitle: st.User.Email,
							Leading:    func() { ui.Avatar(cmpOr(st.User.DisplayName, st.User.Email), nil) },
							Disclosure: true,
						}).OnClick(func() { w.router.Push("/settings/profile") })
						mobile.ListRow(mobile.RowOptions{Title: "Notifications", Disclosure: true}).OnClick(func() { w.router.Push("/settings/notifications") })
						mobile.ListRow(mobile.RowOptions{Title: "Sessions", Subtitle: "Devices signed in to your account", Disclosure: true}).
							OnClick(func() { w.router.Push("/settings/sessions") })
					})
					mobile.Section("Workspace", func() {
						mobile.ListRow(mobile.RowOptions{Title: wsp.Name, Subtitle: "Switch or create a workspace", Disclosure: true}).
							OnClick(func() { w.router.Push("/settings/workspaces") })
					})
					mobile.Section("About", func() {
						mobile.ListRow(mobile.RowOptions{Title: "Server", Subtitle: st.Saved.Server})
						mobile.ListRow(mobile.RowOptions{Title: "App version", Subtitle: cmpOr(w.o.Version, "development")})
					})
				})
				ui.Box().Style(s.Padding(16)).Children(func() {
					ui.Button("Sign out").OnClick(w.signOut).Style(s.Width(s.Fill), s.TextColor(s.Palette.Danger))
				})
			})
		})
	})
}

func (w *ws) profile() {
	u := ui.Untrack(w.state.Get).User
	name := ui.NewSignal(u.DisplayName)
	jobTitle := ui.NewSignal(deref(u.Title))
	pronouns := ui.NewSignal(deref(u.Pronouns))
	bio := ui.NewSignal(deref(u.Bio))
	busy := ui.NewSignal(false)
	errMsg := ui.NewSignal("")
	save := func() {
		n, t, p, b := strings.TrimSpace(name.Peek()), strings.TrimSpace(jobTitle.Peek()), strings.TrimSpace(pronouns.Peek()), strings.TrimSpace(bio.Peek())
		if n == "" {
			errMsg.Set("Enter your name.")
			return
		}
		busy.Set(true)
		w.run(func(ctx context.Context) func() {
			user, err := w.client().UpdateMe(ctx, api.ProfileChange{DisplayName: &n, Title: &t, Pronouns: &p, Bio: &b})
			return func() {
				busy.Set(false)
				if err != nil {
					errMsg.Set(message(err))
					return
				}
				errMsg.Set("")
				st := w.state.Peek()
				st.User = user
				w.state.Set(st)
				w.c.Toast("Profile saved")
			}
		})
	}
	w.screen("Profile", nil, func() {
		ui.ScrollView().Style(fill).Children(func() {
			ui.Column().Style(s.Width(s.Fill), s.MaxWidth(560), s.Gap(12), s.Padding(16)).Children(func() {
				labeled("Name", func() ui.Element { return ui.TextInput(name).Autofill(ui.AutofillName).Element })
				labeled("Title", func() ui.Element { return ui.TextInput(jobTitle).Placeholder("Engineer").Element })
				labeled("Pronouns", func() ui.Element { return ui.TextInput(pronouns).Placeholder("they/them").Element })
				labeled("Bio", func() ui.Element { return ui.TextArea(bio).Lines(3, 8).Element })
				ui.Text("Email: "+u.Email+". Change it, your password, two-factor authentication and passkeys on the web.").Style(muted, s.FontSize(13))
				errorLine(errMsg)
				ui.PrimaryButton("Save").Disabled(busy).OnClick(save)
			})
		})
	})
}

func (w *ws) sessions() {
	list := ui.NewAsync(w.version.Get, func(ctx context.Context, _ int) ([]api.Session, error) {
		return w.client().Sessions(ctx)
	})
	w.screen("Sessions", nil, func() {
		boundary(func() { ui.Refresh(list) }, func() {
			ui.ScrollView().Style(fill).Children(func() {
				ui.Dynamic(func() {
					mobile.Section("Signed in", func() {
						for _, se := range list.Get() {
							title := "Session started " + model.Ago(se.CreatedAt, w.o.Now())
							if se.Current {
								title = "This device"
							}
							mobile.ListRow(mobile.RowOptions{
								Title:    title,
								Subtitle: "Last active " + model.Ago(se.LastActivityAt, w.o.Now()),
								Trailing: func() {
									if se.Current {
										return
									}
									ui.Button("Sign out").OnClick(func() {
										w.run(func(ctx context.Context) func() {
											err := w.client().RevokeSession(ctx, se.ID)
											return func() {
												if err != nil {
													w.c.Toast(message(err))
												}
												ui.Refresh(list)
											}
										})
									})
								},
							})
						}
					})
				})
			})
		})
	})
}

func (w *ws) notifications() {
	status := ui.NewSignal("")
	busy := ui.NewSignal(false)
	enable := func() {
		busy.Set(true)
		w.run(func(ctx context.Context) func() {
			dev, err := push.Enable(ctx, w.client(), w.o.PushSandbox)
			return func() {
				busy.Set(false)
				if err != nil {
					status.Set(message(err))
					return
				}
				status.Set("Push notifications are on for " + cmpOr(dev.Label, "this device") + ".")
			}
		})
	}
	w.screen("Notifications", nil, func() {
		ui.Column().Style(s.Width(s.Fill), s.Gap(12), s.Padding(16)).Children(func() {
			ui.Text("Push notifications").Style(s.FontSize(17), s.FontWeight(600))
			if !push.Supported() {
				ui.Text(push.ErrUnsupported.Error()).Style(muted)
			} else {
				ui.Text("Get a notification on this device when you are assigned a task, mentioned, or sent a message.").Style(muted)
				ui.PrimaryButton("Turn on push notifications").Disabled(busy).OnClick(enable)
			}
			ui.Show(func() bool { return status.Get() != "" }, func() { ui.Text(status).Role(ui.RoleStatus) })
			ui.Text("Choose which events notify you, and by email, on the web under Profile → Notifications.").Style(muted, s.FontSize(13))
		})
	})
}

func (w *ws) workspaces() {
	name := ui.NewSignal("")
	busy := ui.NewSignal(false)
	errMsg := ui.NewSignal("")
	create := func() {
		n := strings.TrimSpace(name.Peek())
		if n == "" || busy.Peek() {
			return
		}
		busy.Set(true)
		w.run(func(ctx context.Context) func() {
			wsp, err := w.client().CreateWorkspace(ctx, n)
			return func() {
				busy.Set(false)
				if err != nil {
					errMsg.Set(message(err))
					return
				}
				w.tab.Set(0)
				w.state.Set(w.mgr.AddWorkspace(w.state.Peek(), wsp))
			}
		})
	}
	w.screen("Workspaces", nil, func() {
		ui.ScrollView().Style(fill).Children(func() {
			ui.Dynamic(func() {
				st := w.state.Get()
				cur, _ := st.Workspace()
				mobile.Section("Your workspaces", func() {
					for _, wsp := range st.Workspaces {
						mobile.ListRow(mobile.RowOptions{
							Title: wsp.Name, Subtitle: wsp.Role,
							Trailing: func() {
								if wsp.ID == cur.ID {
									ui.Text("Current").Style(s.TextColor(s.Palette.Accent))
								}
							},
						}).OnClick(func() {
							if wsp.ID != cur.ID {
								w.tab.Set(0)
								w.state.Set(w.mgr.ChooseWorkspace(w.state.Peek(), wsp.ID))
							}
						})
					}
				})
			})
			ui.Column().Style(s.Width(s.Fill), s.Gap(12), s.Padding(16)).Children(func() {
				labeled("New workspace", func() ui.Element {
					return ui.TextInput(name).Placeholder("Name").OnSubmit(create).Element
				})
				errorLine(errMsg)
				ui.PrimaryButton("Create workspace").Disabled(func() bool { return busy.Get() || strings.TrimSpace(name.Get()) == "" }).OnClick(create)
			})
		})
	})
}
