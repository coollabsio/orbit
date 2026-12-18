# Orbit Mobile

The iOS and Android app for Orbit, in `apps/mobile` of the Orbit monorepo. Built with Expo and React Native.

The app signs in to an Orbit server and works in one workspace at a time. It follows the web app's phone layout: the same bottom dock (Home, Tasks, Docs, Chat, Mail, Settings) and the ☰ drawer (workspace switcher, Activity, the task views, Settings).

- Home: greeting, Due this week, Unread in Inbox, Recently updated docs.
- Tasks: project picker, filter, search, status groups; task detail with every property (status, priority, assignees, labels, due date, parent, source), relations, sub-issues, activity and comments with attachments; New task dialog.
- Docs: teamspaces, private pages and favorites; create, rename, icon, cover, comment, trash and restore. The page body is BlockNote in a DOM component (a web view) that co-edits the page live with the web, with a formatting bar above the keyboard.
- Chat: channels and DMs, new channel/DM, browse, unreads, threads, search, members, pins, files, reactions, emoji, attachments and message actions.
- Mail (when Mail is on for the server): search, the folder tabs of the web's phone layout (Inbox, Starred, Drafts, Sent, Scheduled, Outbox while something waits, Archive, Spam, Trash), All/Unread, pull to refresh and more pages as the list scrolls; a long press on a row archives, reads, stars, reports or trashes it. A thread shows its messages (folded as on the web), the safety banners, Load images, the files, the delivery of sent mail with Retry, and star, unread, labels, archive, spam, trash and restore. New email, Reply, Reply all and Forward open a compose screen (From, To/Cc/Bcc with contact suggestions, subject, plain-text body) that saves the draft as you type; Send shows the web's checks first, and Undo stops the message during the undo time. Drafts, Scheduled and Outbox continue or cancel a message. The app cannot attach files to a new message, and it has no mail settings: an admin sets mail up on the web.
- Activity (from the drawer): notifications with All, Unread and Mentions.
- Settings: workspace General and Members, the account pages (Profile, Notifications, Security, Sessions), and Admin for instance admins.

Every action runs in the app; nothing opens the web.

## Code map

- `src/data/`: no React. `orbit.ts` has every API call over the generated SDK (`@orbit/api`), `keys.ts` every query key, and `tasks.ts`, `activity.ts`, `chat.ts`, `docs.ts`, `inbox.ts`, `profile.ts`, `format.ts`, `color.ts`, `markdown.ts`, `live.ts`, `socket.ts` the logic the screens and the live sockets use (`color.ts` and `format.ts` reproduce the web's color mixing and date wording). Unit tests sit next to them.
- `src/components/`: the dock, the drawer, the task row and the New task dialog. `src/ui/`: the web's primitives (header, buttons, inputs, avatar, icons).
- `src/session-context.tsx`: the stored session and one API client per session. A 401 signs out.
- `src/orbit-context.tsx`: `useOrbit()` gives the client, the user and the current workspace (the last one chosen, else the first).
- `src/components/docs/PageEditor.dom.tsx`: the page editor, an Expo DOM component (`'use dom'`) running BlockNote with the web's schema from `@orbit/editor` (`packages/editor`). It connects to the page's collab socket with a one-time ticket (`getTicket` native action), and the screen (`src/app/(tabs)/docs/[id].tsx`) drives it through props, native actions and `ref.run(command)`. `src/data/page-editor.ts` holds the commands, the toolbar state and the answers to close codes.
- `src/live.ts`: the workspace events socket (marks task, project and inbox queries stale) and the chat live socket (patches messages and read states, and marks mail stale on its `mail` events). Both close in the background and reconnect in the foreground.
- Mail: `src/data/mail.ts` (the tabs, which threads a list holds, live events, web paths), `mail-api.ts` (the calls), `mail-compose.ts` (the plain-text body as the `body_html` a draft saves, recipients, the pre-send checks, the signature), `mail-status.ts` (delivery and Outbox wording) and `mail-frame.ts`; `src/hooks/mail.ts` (queries, the optimistic thread change, the undo-send state); the screens in `src/app/(tabs)/mail/` and `src/app/mail/compose.tsx`; the parts in `src/components/mail/`. The server keeps the rules: it fills a reply's recipients, quotes the parent when it sends, holds a sent message for the undo time and sanitizes every body.
- `src/components/mail/MailHtml.dom.tsx`: a message's HTML. The view document's CSP says `frame-ancestors <public origin>`, so the app cannot frame its URL. `mail-frame.ts` fetches it natively (the URL's token is its key; no session header), moves the CSP header into a `<meta>` first in `<head>` (without `sandbox` and `frame-ancestors`, which a `<meta>` cannot carry), and adds a link script under the document's own nonce. The DOM component frames that text as `srcdoc` in the web's sandbox (`allow-scripts allow-popups allow-popups-to-escape-sandbox`, never `allow-same-origin`), takes only posts from the frame's own window (its height, plain or not, blocked images, theme), and the app opens a tapped link in the system browser.
- `src/push.ts`: native push notifications with no Expo push service. iOS goes straight through APNs, and Android goes straight through Firebase Cloud Messaging (FCM). Settings → Notifications turns them on. iOS sends `POST /api/v1/push/apns` with the raw device token and the profile's APNs environment. Android makes the notification channel `default` and sends `POST /api/v1/push/fcm` with the FCM registration token. Launch, sign-in and a workspace change register the token again when the system allows notifications. A tapped notification's `url` (a web path) opens the matching screen (`src/data/push-route.ts`). The server pushes only when the user has no active live connection, which is why the sockets close in the background. Expo Go cannot get them: use a TestFlight, release or development build.

## How the app talks to Orbit

- The app sends no `Origin` header, so the server treats it as a native client.
- `POST /api/v1/auth/login` (and `/login/two-factor` when 2FA is on) returns `session_token` in the body. No cookie is set.
- The app keeps the token in the device keychain (`expo-secure-store`). It sends the token as `Authorization: Bearer <token>` on every request and on the WebSocket upgrade.
- The token is a normal Orbit session. It shows in Account → Sessions, and you can revoke it there.
- **Continue with Google / GitHub** shows on the sign-in screen for each provider the server's admin set up (`providers` in `GET /api/v1/auth/options`). The app starts the flow (`POST /api/v1/auth/providers/{provider}/start` with a PKCE challenge), opens the provider in the system browser's auth session (`expo-web-browser`), and gets back a one-time `handoff` on its redirect URL. It exchanges the handoff and the PKCE verifier for the session token (`POST /api/v1/auth/providers/exchange`). The token never goes in a URL. Two-factor sign-in still asks for the code after this.
- **Sign in with a passkey** shows when the server has passkeys (`passkeys_enabled` in `GET /api/v1/auth/options`). A passkey belongs to the server's web address, and an app can use it natively only with an associated-domains entitlement for each server, which self-hosted servers cannot have. Thus the app starts a flow (`POST /api/v1/auth/passkey/app/start` with a PKCE challenge and its redirect) and opens the server's own page (`/login/app#flow=…`) in the auth session. The page asks for the passkey (`POST /api/v1/auth/passkey/app/finish`) and sends the browser to the app's redirect with a one-time `handoff`. The app exchanges it as for a provider (`POST /api/v1/auth/providers/exchange`). The browser step makes no session and sets no cookie. A passkey needs no two-factor code.
- Security → Connected accounts connects and disconnects providers. An account without a password confirms authenticator changes with a fresh provider sign-in when the server answers `reauthentication_required`.

The server side lives in `apps/server` of the same repo.

## Develop

Requirements: Bun, the Orbit dev server (`just dev` at the repo root), and a phone with **Expo Go**, or an iOS simulator or Android emulator.

1. Install dependencies at the repo root. The web and mobile apps share one Bun workspace and one React version.

   ```bash
   bun install
   ```

2. Set the server the sign-in screen fills in.

   ```bash
   cp apps/mobile/.env.example apps/mobile/.env.local
   ```

   The phone must reach this URL. Use one of these:

   - **Tailscale** (recommended). Put the phone on the same tailnet and use the dev server's `https://<host>.ts.net:<port>` URL. The Vite dev server proxies `/api` and WebSockets to the Rust server.
   - **LAN.** Use `http://<computer-LAN-IP>:8888`. Vite must listen on `0.0.0.0`.

3. Sign in to Expo. iOS Expo Go only opens a project when Expo CLI and Expo Go use the same account. On a remote server, `bunx expo login` opens a browser that calls back to `localhost`, so use `bunx expo login --no-browser`, or put a **personal** access token in `.env.local` as `EXPO_TOKEN` (a robot token does not work). Sign in to the same account in Expo Go.

4. Start Metro.

   ```bash
   just mobile               # Metro on port 8082, advertised as ORBIT_MOBILE_HOST
   ```

   If the phone cannot reach the computer directly, run `bunx expo start --tunnel` in `apps/mobile`.

5. Open the app in Expo Go. The phone must be on the tailnet. Use one of these:

   - Tap the server under **Development servers** on the Expo Go Home tab (shows when both sides use the same Expo account).
   - iOS: type `exp://devbox.example.ts.net:8082` in the Safari address bar and open it in Expo Go.
   - Android: tap **Enter URL manually** in Expo Go and enter the same URL.
   - Scan the QR code that Metro prints.

   `just mobile` sets `REACT_NATIVE_PACKAGER_HOSTNAME` from `ORBIT_MOBILE_HOST`, so Metro tells the phone to load the app from that host.

6. Optional: to test Google, GitHub or passkey sign-in in Expo Go, allow the app's Expo Go redirect on the server. A development or store build sends `orbit://auth/callback`, which every server accepts. Expo Go sends its own URL instead, for example `exp://devbox.example.ts.net:8082/--/auth/callback` (the Metro host and port, then `/--/auth/callback`). Add that exact value to the server's environment and restart it:

   ```bash
   ORBIT_DEV_NATIVE_REDIRECTS=exp://devbox.example.ts.net:8082/--/auth/callback
   ```

   The variable takes a comma-separated list, and production configurations ignore it. Without it, the start request fails with `invalid_redirect`.

7. Sign in with a seed account: `member@example.com` / `password` (create it with `just seed`).

You should see the Home tab. Settings shows your profile and the server, and signs you out.

## Checks

```bash
cd apps/mobile
bunx tsc --noEmit
bunx tsc --noEmit -p scripts
bun test
bun scripts/api-check.ts            # a running server (default http://127.0.0.1:18080, test@example.com / password); creates a task, a comment and a message, then deletes them
bun scripts/api-check-tasks.ts      # every task property, relations, sub-issues and comment attachments
bun scripts/api-check-chat.ts       # channels, reactions, threads, uploads, search
bun scripts/api-check-settings.ts   # profile, avatar, notifications, sessions, members, docs, admin reads
bunx expo-doctor
```

## Theme and icons

The colors, radii and icons come from the web app. Do not edit the generated files; regenerate them from the repo root after the web changes:

```bash
bun apps/mobile/scripts/generate-theme.ts   # apps/web/src/index.css → src/theme/tokens.gen.ts and theme.gen.css
bun apps/mobile/scripts/generate-icons.ts   # reicon-react Outline icons → src/ui/icons.gen.ts
```

To add an icon, add its reicon name to `ICONS` in `scripts/generate-icons.ts` and rerun the script. Use the name the web imports.

`just check` at the repo root also runs the mobile typecheck.

## Store builds

The project does not use EAS. The GitHub workflow `.github/workflows/testflight.yml` (manual run) makes the iOS store build: `expo prebuild`, then `xcodebuild` on a macOS runner, signed with the certificate and the profile in the `IOS_*` secrets, and uploaded to TestFlight with the App Store Connect API key. The workflow sets `ios.buildNumber` from the run number, sets `expo-notifications` to the production APNs environment and stops if the entitlement does not say `production`. The same build goes to TestFlight and, after review, to the App Store. The certificate and the profile expire each year: renew them at developer.apple.com and update the secrets.

The sign-in screen's Server dropdown starts on Orbit Cloud (`https://app.orbit.so`), so a cloud user only types an email and a password. A self-hosted user picks Custom and types the address of their Orbit server. When `EXPO_PUBLIC_ORBIT_SERVER` is set to another server, the dropdown starts on Custom with that address. The workflow sets it to Orbit Cloud, so a release build never fills in a dev server from `.env.local`.

What is configured for App Review:

- `app.json`: the iOS bundle identifier and the Android package are `io.coollabs.orbit`. `ios.config.usesNonExemptEncryption` is `false`. `ios.privacyManifests` declares no tracking, the data the app collects (email, name, photos or videos, and other user content, linked to the user, for app functionality only), and the required-reason APIs that React Native and the Expo modules use (UserDefaults, file timestamps, system boot time, disk space). The reasons are copied from each package's `PrivacyInfo.xcprivacy`. After you add a native module, check its manifest and add its reasons.
- The `expo-image-picker` plugin in `app.json` sets the camera, photo library and microphone texts. Guideline 5.1.1 asks each text to say why the app needs the access.
- On iOS the sign-in screen and Security → Connected accounts offer only the OpenID Connect provider, not Google or GitHub (`offeredProviders` in `src/data/sign-in-provider.ts`). Guideline 4.8 asks an app with a third-party or social login to also offer Sign in with Apple (or an equal private login). Accounts that are already connected stay listed, so they can be disconnected, and they still confirm changes.
- On iOS the Billing page is not in Settings, and its route goes back to Settings (`allowedNav` in `src/components/settings/Shell.tsx`, `settings/billing.tsx`). The billing banner shows only the trial's days left or that the workspace is read-only, with no link. Guideline 3.1.1 forbids pointing to purchases outside the app.
- Mail is in the dock and the drawer only when Mail is on for the server (`mail_enabled` in `GET /api/v1/auth/options`). The web shows it disabled otherwise; guideline 2.1 refuses "coming soon" items.
- The sign-in screen and the account menu link to the terms of service and the privacy policy (`src/data/legal.ts`). Guideline 5.1.1 asks for the privacy policy inside the app.
- Chat has Report on a message and Block on a person, and owners and admins see the reports in Settings → Reports (guideline 1.2, user-generated content).
- Settings → Profile has Delete account (guideline 5.1.1(v)).

What you do by hand in App Store Connect:

1. Run the TestFlight workflow, and wait until the build shows in TestFlight.
2. In the app version, pick that build, and add the screenshots from `marketing/app-store/`.
3. Fill in the privacy labels so that they match `ios.privacyManifests`, the age rating, the category, the support URL and the privacy policy URL (`https://coollabs.io/privacy-policy/`).
4. In App Review information, give a demo account on `https://app.orbit.so` with data in a workspace that does not become read-only. Say that the app cannot create an account, and that workspaces are private and invite-only.
5. Submit the version for review.

## Android test build

The GitHub workflow `.github/workflows/android.yml` builds a release APK on a Linux runner: `expo prebuild --platform android`, then `./gradlew assembleRelease` with Java 17. It runs on a manual run (Actions → Android → Run workflow), on a push to `main` that changes the app, and on a pull request that changes the app. The APK has the JS bundle in it, so it needs no Metro server, and the sign-in screen starts on Orbit Cloud (`EXPO_PUBLIC_ORBIT_SERVER=https://app.orbit.so`), as in the TestFlight build. `android.versionCode` is the run number, so a newer build installs over an older one. The APK has the `arm64-v8a`, `armeabi-v7a` and `x86_64` libraries (phones and emulators).

To install it on a phone:

1. Open the run in GitHub Actions, and download the `orbit-android` artifact at the bottom of the summary page. It is a zip with `orbit-<version>-<run>.apk` in it, kept for 30 days.
2. Unzip it, and copy the APK to the phone, or install it from a computer with `adb install -r orbit-*.apk`.
3. On the phone, open the APK, and allow your browser or file manager to install unknown apps when Android asks.

Optional repository secrets:

| Secret | What it does |
| --- | --- |
| `ANDROID_KEYSTORE_BASE64`, `ANDROID_KEYSTORE_PASSWORD`, `ANDROID_KEY_ALIAS`, `ANDROID_KEY_PASSWORD` | Sign the APK with this keystore (`base64 -w0 upload.jks`). Set all four, or none. |
| `GOOGLE_SERVICES_JSON` | The content of the Firebase project's `google-services.json`, for push (see below). |

Without the keystore secrets, the APK is signed with the debug keystore of the Expo template. It installs for testing, and the next debug-signed build installs over it. Android refuses to update an app with a different signature, so after you add the keystore, uninstall the debug-signed app once. Make the keystore once and keep it: a Play Store app must be signed with the same key forever.

```bash
keytool -genkeypair -v -keystore upload.jks -alias orbit -keyalg RSA -keysize 2048 -validity 10000
base64 -w0 upload.jks   # the value of ANDROID_KEYSTORE_BASE64
```

This keystore is PKCS12, which has one password: set `ANDROID_KEY_PASSWORD` to the keystore password too. The alias is `ANDROID_KEY_ALIAS` (`orbit` here).

Without `GOOGLE_SERVICES_JSON`, the app works but cannot get notifications: Settings → Notifications says that this build cannot get them.

## Android push (FCM)

The Android app gets its FCM token from the Firebase project in `google-services.json`. This file is not in git (`.gitignore`). `app.config.js` adds `android.googleServicesFile` only when the file exists, because prebuild stops when `app.json` names a file that is missing. It also sets `extra.androidPush`: without the file the app does not ask for an FCM token (that would throw), and Settings → Notifications says that this build cannot get notifications. The Android workflow writes the file from the `GOOGLE_SERVICES_JSON` secret.

To build the Android app with push:

1. In the [Firebase console](https://console.firebase.google.com/), open the Firebase project (or create one), and add an Android app with the package name `io.coollabs.orbit`.
2. Download `google-services.json` and put it in `apps/mobile/`. Do not commit it.
3. Make the native project again: `bunx expo prebuild --platform android --clean`, then `bunx expo run:android`.
4. Give the Orbit server a service account key of the same Firebase project (`ORBIT_FCM_SERVICE_ACCOUNT_FILE`). See "Android push notifications (FCM)" in `docs/operations.md`.

The server and the app must use the same Firebase project. If they do not, FCM refuses the tokens (`SENDER_ID_MISMATCH`), and the server removes them.

## Next steps

- Test Android push from end to end with a real Firebase project. The server and the app have the code, but no push went through a real Firebase project yet.
- iOS push needs a TestFlight or development build (`bunx expo run:ios`). Android push needs a build with `google-services.json` (`bunx expo run:android`). Expo Go cannot get either.
