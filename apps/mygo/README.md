# Orbit MyGo app (preview)

The Orbit app for iOS, Android and the desktop, built with [MyGo](https://mygo.run) (`v1.0.0-beta.14`): a web view
of Orbit's React web app (`apps/web`), as Jean's mobile app is a web view of Jean's frontend. Users see the same UI as
on the web. The app embeds the built `apps/web` and connects it to the Orbit server the user chose: Orbit Cloud
(`https://app.orbit.so`) by default, or a self-hosted server. The Expo app (`apps/mobile`) is unchanged; this app does
not replace it yet.

It is its own Go module (`apps/mygo/go.mod`), so the server's dependencies and `go test ./server/...` do not change.

## How it works

| Path | What it is |
|---|---|
| `main.go`, `mygo.json` | The window, links, push taps, `orbit://` links, and the `OrbitApp` service the page calls on `window.mygo`. Identifier `io.coollabs.orbit`, icon and splash from `apps/mobile/assets` |
| `scripts/frontend.sh` | `mygo.json`'s `buildCommand`: builds `apps/web` and copies `dist` into `internal/shell/dist` |
| `internal/shell` | Serves the page and forwards its API calls: see below |
| `internal/platform` | The server and the page's port in the app's preferences, the session token in the system's keychain |
| `internal/push` | Push notifications through the push relay (APNs) or FCM, compiled in only with the build tag `orbit_push` |
| `cmd/preview` | The page as the app serves it, without a window, to test it in a browser |

**The page's origin.** The window loads `http://127.0.0.1:<port>`, a loopback server of the app (`internal/shell`)
that serves the embedded `apps/web` and forwards `/api` to the Orbit server, WebSockets included. Thus `apps/web` calls
`/api` and opens its sockets on its own origin, as on the web, and needs no API base URL. MyGo's own frontend scheme
(`mygo://localhost`, which Jean uses) cannot carry WebSockets, which `apps/web` uses for live updates, chat and
co-editing. The port stays the same between launches, because the page's storage (`localStorage`) belongs to its
origin. Only the app's web view gets in: the first URL carries a secret of this launch, which becomes an `HttpOnly`,
`SameSite=Strict` cookie, and the server checks it, the `Host` header (against DNS rebinding) and the `Origin` of every
request.

**Sign-in and the Origin check.** Orbit takes cookies only from its public origin (`ORBIT_PUBLIC_ORIGIN`). Towards the
server, the app is a native client, as the Expo app is: it sends no `Origin` and no cookie, signs in with the native
sign-in (which answers with a `session_token` instead of a cookie), keeps the token in the keychain, and adds it as a
bearer token to every API call and socket. The page never sees the token, and the server needs no change. While signed
out, the other POSTs of the sign-in pages (sign-up, recovery, invitations) go with the server's own origin as `Origin`:
no cookie goes with them, so there is nothing for the Origin check to protect.

**The server.** `/__orbit/server` is the app's own page (not part of `apps/web`) to choose the server. It checks the
address (`GET /api/v1/setup/status`), and changing the server ends the session. The web app's sign-in page links to it
in the app.

**What `apps/web` does in the app.** `apps/web/src/lib/orbitApp.ts` detects the app (`OrbitApp/` in the user agent and
`window.mygo`). Only then:

- the sign-in page shows the server and "Change server" instead of the passkey and provider buttons, which are bound to
  the server's origin;
- the Notifications page's "This device" turns on the app's push (`OrbitApp.EnablePush`) instead of Web Push.

A browser renders exactly what it did.

**Links.** Links to other sites open in the system's browser, and links to the Orbit server open in the app. MyGo lays
pages out inside the safe area, and the web views of iOS, Android and macOS take file inputs.

## Run it

From `apps/mygo`, with Go 1.27.4 or later and Bun (the root `bun install`):

```bash
go test ./...
ORBIT_SERVER=http://127.0.0.1:18080 go tool mygo dev .   # a desktop window; ORBIT_SERVER is the first launch's server
go tool mygo build -platform linux/amd64 .               # Linux (deb, rpm, tar.gz); needs WebKitGTK 6 to run
go tool mygo build -platform android .                   # APK (Android SDK and NDK; see .github/workflows/mygo.yml)
go tool mygo build -platform ios .                       # macOS and Xcode only
```

`mygo build` builds `apps/web` first. `ORBIT_WEB_DIST=../web/dist` reuses a build instead. Without one, the window
says that the build has no web app.

To test the page in a browser, as the app serves it:

```bash
go run ./cmd/preview -server http://127.0.0.1:18080 -dist ../web/dist   # prints the start URL
```

The Orbit server's `--origin` (`ORBIT_PUBLIC_ORIGIN`) should be its own address, as in production.

### Push notifications

Off by default: a build without the tag `orbit_push` never calls APNs or Firebase, and the Notifications page says
push needs a build with push on. With the tag (`GOFLAGS=-tags=orbit_push`):

- iOS: the profile needs the Push Notifications capability. The app gives its APNs token to the push relay
  (`push.RelayURL`, `https://push.orbit.so`), and registers the relay's device with `POST /api/v1/push/apns`.
- Android: set the Firebase project with `MYGO_LDFLAGS="-X …/internal/push.FirebaseProjectID=… …"` (see
  `.github/workflows/mygo-android.yml`). The app registers the FCM token with `POST /api/v1/push/fcm`. Without the
  Firebase values, turning push on shows an error, and nothing crashes.

A tapped notification opens its page in the app.

## Not in the app yet

- Passkeys and provider sign-in (Google, GitHub, SSO). The Expo app signs in with providers through
  `/api/v1/auth/providers/exchange` and an `orbit://` callback; the app could do the same.
- Copied links (`window.location.origin`) point to `http://127.0.0.1:<port>`, not to the server.
- After a sign-up, the app asks to sign in: the sign-up's session is a cookie, which the app does not keep.
- The status bar follows the system's theme, not Orbit's (Jean's `set_mobile_theme`).
- Downloads and exports from the web view are not handled.
