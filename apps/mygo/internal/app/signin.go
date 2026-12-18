package app

import (
	"context"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/coollabsio/orbit/apps/mygo/internal/session"
)

var (
	form  = s.Of(s.Width(s.Fill), s.MaxWidth(400), s.Gap(12))
	title = s.Of(s.FontSize(24), s.FontWeight(700))
	field = s.Of(s.Width(s.Fill))
)

// signIn is the sign-in screen: server (native builds), email and password, then the code of an authenticator app
// when the account has two-factor authentication. Passkeys, SSO and registration stay on the web for now.
func (a *App) signIn() {
	st := ui.Untrack(a.state.Get)
	server := st.Saved.Server
	if server == "" {
		server = a.o.DefaultServer
	}
	serverIn := ui.NewSignal(server)
	email := ui.NewSignal(st.Saved.Email)
	password := ui.NewSignal("")
	code := ui.NewSignal("")
	twoFactor := ui.NewSignal("")
	busy := ui.NewSignal(false)
	errMsg := ui.NewSignal(st.Error)

	submit := func() {
		if busy.Peek() {
			return
		}
		busy.Set(true)
		errMsg.Set("")
		srv := serverIn.Peek()
		if a.o.FixedServer != "" {
			srv = a.o.FixedServer
		}
		tok, mail, pw, c := twoFactor.Peek(), email.Peek(), password.Peek(), code.Peek()
		a.run(func(ctx context.Context) func() {
			var step session.Step
			var err error
			if tok != "" {
				step, err = a.mgr.SecondFactor(ctx, srv, tok, c)
			} else {
				step, err = a.mgr.SignIn(ctx, srv, mail, pw)
			}
			return func() {
				busy.Set(false)
				switch {
				case err != nil:
					errMsg.Set(message(err))
				case step.TwoFactorToken != "":
					twoFactor.Set(step.TwoFactorToken)
				default:
					a.state.Set(step.State)
				}
			}
		})
	}

	ui.ScrollView().Style(fill).Children(func() {
		ui.Column().Style(s.Width(s.Fill), s.Align(s.Center), s.Padding(48, 24)).Children(func() {
			ui.Column().Style(form).Children(func() {
				ui.Text("Orbit").Style(s.FontSize(15), s.FontWeight(700), s.TextColor(Accent))
				ui.Show(func() bool { return twoFactor.Get() == "" }, func() {
					ui.Text("Sign in").Style(title)
					if a.o.FixedServer == "" {
						labeled("Server", func() ui.Element {
							return ui.TextInput(serverIn).Placeholder("orbit.example.com").
								Keyboard(ui.KeyboardURL).Autocorrect(false).Capitalize(ui.CapitalizeNone).Element
						})
					}
					labeled("Email", func() ui.Element {
						return ui.TextInput(email).Placeholder("you@example.com").
							Keyboard(ui.KeyboardEmail).Autofill(ui.AutofillEmail).Autocorrect(false).Capitalize(ui.CapitalizeNone).Element
					})
					labeled("Password", func() ui.Element {
						return ui.TextInput(password).Placeholder("Your password").Password(true).
							Autofill(ui.AutofillPassword).OnSubmit(submit).Element
					})
				}, func() {
					ui.Text("Two-factor authentication").Style(title)
					ui.Text("Enter the code of your authenticator app, or a recovery code.").Style(muted)
					labeled("Code", func() ui.Element {
						return ui.TextInput(code).Placeholder("123456").Keyboard(ui.KeyboardNumber).
							Autofill(ui.AutofillOneTimeCode).OnSubmit(submit).Element
					}).AutoFocus()
				})
				ui.Show(func() bool { return errMsg.Get() != "" }, func() {
					ui.Text(errMsg).Role(ui.RoleAlert).Style(s.TextColor(s.Palette.Danger))
				})
				ui.PrimaryButton(func() string {
					switch {
					case busy.Get():
						return "Signing in…"
					case twoFactor.Get() != "":
						return "Verify"
					}
					return "Sign in"
				}).Disabled(func() bool {
					if busy.Get() {
						return true
					}
					if twoFactor.Get() != "" {
						return strings.TrimSpace(code.Get()) == ""
					}
					return strings.TrimSpace(email.Get()) == "" || password.Get() == ""
				}).OnClick(submit).Style(field)
				ui.Show(func() bool { return twoFactor.Get() != "" }, func() {
					ui.Button("Back").OnClick(func() { twoFactor.Set(""); code.Set(""); errMsg.Set("") }).Style(field)
				})
				ui.Text("Passkeys, single sign-on, registration and password recovery are on the web for now.").
					Style(muted, s.FontSize(13))
			})
		})
	})
}

func (a *App) signOut() {
	st := a.state.Peek()
	a.run(func(ctx context.Context) func() {
		next := a.mgr.SignOut(ctx, st)
		return func() { a.state.Set(next) }
	})
}
