# Orbit MyGo app (preview)

One Orbit client for the web (WebAssembly), iOS and Android, written in Go with [MyGo](https://mygo.run) native UI
(MyGo `v1.0.0-beta.14`). It draws the same screens on each platform from one view tree (`internal/app`), and talks to
the Orbit server's existing API. The Expo app (`apps/mobile`) and the React web app (`apps/web`) are unchanged; this app
does not replace them yet.

It is its own Go module (`apps/mygo/go.mod`), so the server's dependencies and `go test ./server/...` do not change.

## Layout

| Path | What it is |
|---|---|
| `main.go`, `mygo.json` | The app's entry and MyGo configuration: identifier `io.coollabs.orbit` on iOS and Android, icon and splash from `apps/mobile/assets` |
| `internal/api` | The API client: Bearer token (native) or the browser's session cookie (web), RFC 9457 problems, cursor paging |
| `internal/session` | The account state: resume, sign-in with two-factor, offline and retry, expired session, workspace choice |
| `internal/model` | The display rules: task keys and grouping, dates, the docs tree, BlockNote content as Markdown, chat sections, inbox wording |
| `internal/app` | The screens |
| `internal/platform` | Storage: Keychain or Keystore plus preferences on native; `localStorage` and the page's origin on the web |
| `internal/push` | Push notifications through the push relay (APNs) or FCM, compiled in only with the build tag `orbit_push` |
| `cmd/webdev` | A development server: the web build plus `/api` forwarded to an Orbit server, on one origin |

## Run it

From `apps/mygo`, with Go 1.27.4 or later (`go.mod`'s toolchain):

```bash
go test ./...
go tool mygo dev .                         # a desktop window; set ORBIT_SERVER to fill in the server field

# the web build, served next to the API on one origin (cookie sign-in needs it)
go tool mygo build -platform web -o build .
go run ./cmd/webdev -dir build/web -api http://127.0.0.1:18080 -listen 127.0.0.1:18090
# start the Orbit server with --origin http://127.0.0.1:18090

go tool mygo build -platform android .     # APK (Android SDK and NDK; see .github/workflows/mygo.yml)
go tool mygo build -platform ios .         # macOS and Xcode only
```

The web build has no server field: it uses the page's origin, and the Orbit server's `--origin`
(`ORBIT_PUBLIC_ORIGIN`) must be that origin. Native builds sign in like the Expo app (no `Origin` header, a
`session_token` kept in the system keychain).

### Push notifications

Off by default: a build without the tag `orbit_push` never calls APNs or Firebase, and the Notifications screen says
push needs a build with push on. With the tag (`GOFLAGS=-tags=orbit_push`):

- iOS: the profile needs the Push Notifications capability. The app gives its APNs token to the push relay
  (`push.RelayURL`, `https://push.orbit.so`), and registers the relay's device with `POST /api/v1/push/apns`.
- Android: set the Firebase project with `MYGO_LDFLAGS="-X …/internal/push.FirebaseProjectID=… …"` (see
  `.github/workflows/mygo-android.yml`). The app registers the FCM token with `POST /api/v1/push/fcm`. Without the
  Firebase values, turning push on shows an error and nothing crashes.

## Parity with the Expo app and the web UI

"Done" means it works end to end against an Orbit server, in the tests (`internal/app/app_test.go`) and on the web
build. Everything else is not in the app: it shows no screen for it.

### Done

- **Sign-in:** email and password, two-factor code or recovery code, error messages from the server. Server field on
  native.
- **Session:** resume at launch, offline screen with Try again, expired or revoked session back to sign-in, sign out.
- **Workspaces:** the saved workspace, switch, create (also the first one).
- **Home:** greeting, open tasks assigned to me, unread activity, recent pages.
- **Tasks:**
  - Per-project list grouped by status (started, unstarted, backlog, closed), with search and pull to refresh.
  - Task page: change status and priority (with `expected_version`), see assignees, due date, sub-issue and
    blocked facts, a Markdown description and comments.
  - Add a comment, move to the trash.
  - New task: title, project, priority, description.
- **Docs:**
  - Teamspace and Private trees.
  - Page content read-only: BlockNote blocks shown as Markdown (headings, lists, checklists, quotes, code, tables,
    images, mentions).
  - Rename a page, create a page.
- **Chat:** sections (favorites, channels, categories, direct messages) with unread and mention counts. A conversation
  shows its latest messages (with mentions as names) and earlier pages, sends messages, marks itself read, and polls
  for new messages every 5 seconds.
- **Activity:** All, Unread, Mentions. A tap marks a notification read and opens its task, page or conversation.
  Mark all read.
- **Settings:**
  - Profile: name, title, pronouns, bio.
  - Sessions: sign out other sessions.
  - Notifications: turn on push, behind the build tag.
  - About: server and version.
- **Push routing:** a tapped notification's web path opens the matching screen (same rules as the Expo app's
  `pushRoute`, for the screens this app has).

### Remaining (not in the app yet)

- **Sign-in:** passkeys, single sign-on (OIDC, GitHub, Google), registration, password recovery, email confirmation,
  invitations, onboarding, setup, OAuth consent, more than one account (`add-account`).
- **Tasks:**
  - Saved views and the views list.
  - Filters beyond search, and board and calendar layouts.
  - Editing the title, description, assignees, labels, due date, custom fields, sub-issues and relations.
  - Editing and deleting comments, mentions in comments, attachments.
  - Task trash and restore, project settings.
  - GitHub pull requests (list, review, files).
  - Task imports (Linear, Trello, Asana).
- **Docs:**
  - Editing page bodies: the web's editor is a shared Yjs document over the collaboration socket, which this app
    does not speak yet.
  - Databases and forms, page comments, docs search, docs trash, imports (Notion, Obsidian, CSV), custom pages.
- **Chat:**
  - The realtime socket (the app polls).
  - Threads, reactions, files and images, pins, members, search, browse channels, unreads and threads views.
  - Editing and deleting messages, DMs to start, emoji and stickers.
- **Mail:** the whole mail client (`/mail/*`, compose) and its settings (domains, mailboxes, labels, providers,
  sending, failed, suppressions).
- **Search:** global search.
- **Settings:**
  - Security (password, 2FA setup, passkeys), appearance, agentic settings, API tokens.
  - Members, roles, webhooks, task fields, emoji, stickers, blocked people, reports.
  - Export and import, file storage, GitHub (workspace and account), billing, danger zone.
- **Admin:** users, alerts, audit, backups, email, jobs, limits, mail, sign-in providers, storage.
- **Platform:** deep links (`orbit://`), offline cache, background refresh, a desktop layout (wider than a phone), and
  localization.
