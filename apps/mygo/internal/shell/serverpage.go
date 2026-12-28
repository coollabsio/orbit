package shell

import (
	"html/template"
	"net/http"
)

var serverTemplate = template.Must(template.New("server").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<meta name="color-scheme" content="light dark">
<title>Server · Orbit</title>
<style>
  :root { color-scheme: light dark; --bg: #fafafa; --fg: #0a0a0a; --muted: #737373; --border: #e5e5e5; --card: #fff; --error: #dc2626; }
  @media (prefers-color-scheme: dark) { :root { --bg: #0a0a0a; --fg: #fafafa; --muted: #a3a3a3; --border: #262626; --card: #171717; --error: #f87171; } }
  * { box-sizing: border-box; }
  body { margin: 0; min-height: 100vh; display: grid; place-items: center; background: var(--bg); color: var(--fg);
    font: 14px/1.5 ui-sans-serif, system-ui, -apple-system, "Segoe UI", sans-serif;
    padding: max(24px, env(safe-area-inset-top)) 24px max(24px, env(safe-area-inset-bottom)); }
  main { width: 100%; max-width: 380px; }
  h1 { font-size: 20px; font-weight: 600; margin: 0 0 4px; }
  p { margin: 0 0 20px; color: var(--muted); }
  label { display: block; font-weight: 500; margin-bottom: 6px; }
  input { width: 100%; font: inherit; padding: 9px 12px; border-radius: 8px; border: 1px solid var(--border); background: var(--card); color: inherit; }
  .error { color: var(--error); margin: 8px 0 0; }
  .row { display: flex; gap: 8px; margin-top: 16px; flex-wrap: wrap; }
  button, a.button { font: inherit; font-weight: 500; padding: 9px 14px; border-radius: 8px; border: 1px solid var(--border); background: var(--card); color: inherit; cursor: pointer; text-decoration: none; }
  button.primary { background: var(--fg); color: var(--bg); border-color: var(--fg); }
</style>
</head>
<body>
<main>
  <h1>Orbit server</h1>
  <p>Now: {{.Current}}</p>
  <form method="post">
    <label for="server">Server address</label>
    <input id="server" name="server" value="{{.Value}}" placeholder="orbit.example.com" autocapitalize="off" autocorrect="off" spellcheck="false" inputmode="url" autofocus>
    {{if .Error}}<p class="error" role="alert">{{.Error}}</p>{{end}}
    <div class="row">
      <button class="primary" type="submit">Connect</button>
      <button type="submit" name="use" value="cloud">Use Orbit Cloud</button>
      <a class="button" href="/">Cancel</a>
    </div>
  </form>
</main>
</body>
</html>
`))

type serverView struct {
	Current, Value, Error string
}

// serverPage is the shell's own page to choose the Orbit server. It is not part of apps/web: the web app links
// to it from its sign-in page when it runs in the app.
func (h *handler) serverPage(w http.ResponseWriter, r *http.Request) {
	view := serverView{Current: h.o.Server(), Value: h.o.Server()}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'")
	switch r.Method {
	case http.MethodGet:
	case http.MethodPost:
		view.Value = r.PostFormValue("server")
		if r.PostFormValue("use") == "cloud" {
			view.Value = CloudServer
		}
		server, err := NormalizeServer(view.Value)
		if err == nil && server != h.o.Server() {
			err = h.o.Probe(r, server)
			if err == nil {
				err = h.o.SetServer(server)
			}
		}
		if err == nil {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		view.Error = err.Error()
		w.WriteHeader(http.StatusUnprocessableEntity)
	default:
		http.Error(w, "Method not allowed.", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = serverTemplate.Execute(w, view)
}
