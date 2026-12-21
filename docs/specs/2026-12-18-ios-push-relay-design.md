# iOS push relay

Date: 2026-12-18. Status: built (ada6f78f); relay deployed on `push.orbit.so` (Coolify app "Orbit push relay"). Model: Jean's relay (`coollabsio/jean`, `internal/pushrelay`,
`docs/developer/push-relay.md`, PR #1032 and #1033).

## Problem

The Orbit app in the App Store accepts a push only when it is signed with the coollabs APNs key (`.p8`). Today each
Orbit server sends to APNs itself (`server/internal/push/apns.go`) and needs that key in `ORBIT_APNS_KEY*`. We cannot
give the key to self-hosted servers. Thus native iOS push works only on Orbit Cloud. On a self-hosted server,
`POST /api/v1/push/apns` answers `503 push_not_configured`, and the user must install the web app from Safari to get
Web Push (`docs/operations.md`, "iOS push notifications (APNs)").

## Goal

- An iPhone with the App Store app gets native pushes from every Orbit server: Orbit Cloud and self-hosted, with no
  APNs setup on the server.
- No server holds the coollabs APNs key or reads a device token.
- The relay stores nothing. A restart loses only rate-limit counters.

Not in scope: Android (FCM has the same problem; see [Open questions](#open-questions)), Web Push (it needs no relay).

## Design

```
phone ──(1) APNs token──▶ relay POST /push/v1/devices ──▶ {device, device_key}
phone ──(2) device, device_key──▶ its Orbit server  POST /api/v1/push/apns
server ──(3) device + notice──▶ relay POST /push/v1/push ──▶ APNs ──▶ phone
```

1. The app gets its APNs token and sends it, with its APNs environment, to the relay. The relay answers with two
   values:
   - `device`: the token and the environment, sealed with AES-256-GCM under a key that only the relay has. A server
     cannot read it. A new random nonce makes each blob different.
   - `device_key`: HMAC-SHA256 of the environment and the token, under a second relay key, as 64 hex characters. It
     is the same for each registration of one token, and it does not show the token.
2. The app sends both values to the Orbit server where it is signed in. The server keeps one row per `device_key`.
   Thus a phone stays one row, and the row moves to the user who registers it last, as it does today with the
   token.
3. For each notice, the server sends the blob and the notice to the relay. The relay opens the blob, makes the APNs
   payload, and sends it.

### One path for every server

The app always registers through the relay, and every server (Orbit Cloud too) always sends through it. The server
loses its direct APNs code. This keeps one path in the app and one in the server, and Orbit Cloud tests the same
path that self-hosted servers use.

An operator who ships their own build of the app (another bundle ID) runs their own relay with their own key, and
builds the app with their relay URL. This replaces today's `ORBIT_APNS_*` on the server.

Alternative (not chosen): keep direct APNs when the server has `ORBIT_APNS_KEY*`, and use the relay when it has
not. The app must then ask the server for its mode before it registers, and both paths need tests.

### Where the relay runs

The relay is a subcommand of the existing binary: `orbit push-relay`. It reads only its own environment variables
and opens no database. It ships in the same image, so it needs no new Dockerfile.

On Coolify, run a second application from the Orbit image with the start command `orbit push-relay`, on
`https://push.orbit.so`. It needs no volume.

Code:

| Path | What |
| --- | --- |
| `server/internal/pushrelay/` | `config.go`, `seal.go` (AES-GCM blob and HMAC key), `apns.go` (moved from `push/apns.go`: JWT, HTTP/2 client, refusal mapping), `handler.go`, `ratelimit.go` |
| `server/cmd/orbit/` | the `push-relay` command (listen, graceful stop on `SIGTERM`), and `push-relay healthcheck` |
| `server/internal/push/relay.go` | `RelayClient`, the `ApnsSender` the service uses |

Layers: `pushrelay` is a low-layer package (it imports only `platform/config`-style helpers). `push` does not import
it: the relay API is JSON over HTTP, and each side has its own small types.

## Relay HTTP API

Like Jean's, with Orbit's payload fields.

| Route | Request | Responses |
| --- | --- | --- |
| `POST /push/v1/devices` | `{"token":"<hex>","environment":"production"\|"sandbox"}` | `200 {"device":"<base64url>","device_key":"<64 hex>"}`, `400 bad_request`, `429 rate_limited` |
| `POST /push/v1/push` | `{"device","title","body"?,"thread_id"?,"url"?,"user_id"?}` | `204`, `400 bad_request`, `410 device_gone`, `429 rate_limited`, `502 apns_error`, `503 apns_busy` |
| `GET /healthz` | | `200 ok` |

Errors are `{"error":"<code>"}`.

- **Token:** hex, 16 to 200 characters (`ParseApnsToken`'s rule today).
- **Payload:** `{"aps":{"alert":{"title","body"?},"sound":"default","thread-id"?},"url"?,"user_id"?}`. It is the same
  payload that `apnsMessage` makes today, so the app's tap handling (`apps/mobile/src/data/push-route.ts`) does not
  change. `apns-collapse-id` is `thread_id`, cut to 64 bytes.
- **Size:** the request body is at most 8 KiB. The relay cuts the title to 200 and the body to 1000 characters, and
  cuts the body more when the payload is larger than 4 KiB.
- **`410 device_gone`:** APNs status 410, or reason `BadDeviceToken`, `DeviceTokenNotForTopic` or `Unregistered`. The
  server deletes the row.
- **`503 apns_busy`:** APNs status 429 or 5xx, or no answer. The server sends once more (`sendTwice`, as today).
- **`502 apns_error`:** another APNs refusal. The server logs it and keeps the row.
- **A blob that does not open** (the seal key changed) also answers `410 device_gone`. The server deletes the row;
  the app registers again when it starts. A `400 bad_request` (no title, a payload that cannot fit) is a bad notice,
  not a bad phone: the server logs it and keeps the row.
- **Provider JWT:** kept for 40 minutes. On `403 ExpiredProviderToken` the relay makes a new one and sends once more.

### Limits

- 300 pushes per hour per device, keyed by `device_key`. Orbit sends a push per chat message, so Jean's 120 is too
  low for a busy chat. Pushes with one `thread_id` replace each other on the phone.
- 30 registrations per minute per client IP. `ORBIT_PUSH_RELAY_CLIENT_IP_HEADER=CF-Connecting-IP` behind Cloudflare;
  else the last `X-Forwarded-For` entry with `ORBIT_PUSH_RELAY_TRUST_PROXY=1`; else `RemoteAddr`.
- The counters are in memory. Run one replica.

### Relay environment

| Variable | Required | Meaning |
| --- | --- | --- |
| `ORBIT_PUSH_RELAY_SEAL_KEY` | yes | Base64 of 32 random bytes. HKDF makes two subkeys from it: one seals blobs, one makes `device_key`. |
| `ORBIT_APNS_KEY` or `ORBIT_APNS_KEY_FILE` | yes | The `.p8` key (PEM). A literal `\n` reads as a newline. |
| `ORBIT_APNS_KEY_ID`, `ORBIT_APNS_TEAM_ID` | yes | From the Apple developer account. |
| `ORBIT_APNS_TOPIC` | no | Bundle ID; default today's `apnsDefaultTopic`. |
| `ORBIT_PUSH_RELAY_ADDR` | no | Listen address, default `:8080`. |
| `ORBIT_PUSH_RELAY_TRUST_PROXY`, `ORBIT_PUSH_RELAY_CLIENT_IP_HEADER` | no | See [Limits](#limits). |

A missing or bad value names the variable and exits with status 2. The relay never prints a key, a token, a title or
a body. For a failed push it logs only the APNs status and reason.

## Orbit server changes

- **Config:** `ORBIT_PUSH_RELAY_URL`, default `https://push.orbit.so`. `off` turns native iOS push off: the
  register route then answers `503 push_not_configured`, as today without a key. `ORBIT_APNS_*` moves to the relay;
  `orbit config check` on a server that still sets it warns that the server ignores it.
- **Sender:** `RelayClient.Send(ctx, device, message)` posts to `<relay>/push/v1/push` with a 10 s timeout and maps
  the answers to today's `SendError` kinds (`Gone`, `Busy`, `Failed`). `deliverApns` does not change, apart from the
  columns it reads.
- **Payload:** `apnsMessage` returns the fields (title, body, thread, url, user id) and no longer the JSON. The size
  check (`ApnsMaxPayloadBytes`) moves to the relay.
- **Route:** `POST /api/v1/push/apns` takes `{"device","device_key","label"}`. It checks that `device_key` is 64 hex
  characters and that `device` is base64url of at most 2048 characters. It does not read the blob. The OpenAPI entry
  changes (`packages/api/src/generated/openapi.json`, `just api-check`).
- **Migration** (`just new-migration apns_devices_relay`, SQLite and Postgres): drop and create `apns_devices` again.
  The old rows hold raw tokens that the relay cannot use, and the app registers again on each start, so no data
  needs to move.

  ```sql
  CREATE TABLE apns_devices (
      id TEXT PRIMARY KEY,
      user_id TEXT NOT NULL REFERENCES users(id),
      session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
      -- The relay's HMAC of the token: one row per phone, it moves to whoever registers it last.
      device_key TEXT NOT NULL UNIQUE CHECK (length(device_key) = 64),
      -- The sealed token; only the relay can open it.
      device TEXT NOT NULL CHECK (length(device) <= 2048),
      label TEXT NOT NULL CHECK (length(label) <= 120),
      created_at BIGINT NOT NULL
  );
  CREATE INDEX apns_devices_user ON apns_devices (user_id);
  CREATE INDEX apns_devices_session ON apns_devices (session_id);
  ```

  The environment is in the blob, so the column goes. Account deletion and session revocation keep working through
  the same foreign keys.

## App changes (`apps/mobile`)

- `app.json` `extra.pushRelayUrl`, default `https://push.orbit.so`. A custom build sets its own.
- `register()` in `src/push.ts` on iOS: get the token, `POST <relay>/push/v1/devices`, then
  `account.registerApnsDevice(client, { device, device_key, label })`. Keep the blob in memory for the launch, so a
  workspace change does not call the relay again.
- If the relay cannot be reached, the "This device" card shows an error with Retry. It does not show
  `not_configured`: that state stays for a server with `ORBIT_PUSH_RELAY_URL=off`.
- Web needs no change. The device list (`GET /api/v1/push/apns`) still shows the label and the date.

## Privacy

On a self-hosted server, the title and body of each notice now pass through the coollabs relay to Apple. They can be a
chat message, a task title or a sender name. The relay does not store or log them. `docs/operations.md` must say
this, and name `ORBIT_PUSH_RELAY_URL=off` to stop it.

## Security

- A server sees only the blob and `device_key`. It cannot read the token or push to a phone that did not give it a
  blob.
- A server that has a blob can push to that phone up to the device limit, until the user removes the device or signs
  out. This is the same trust as today: the server already sends to that phone.
- `device_key` is an HMAC under a relay key, so a server cannot test a guessed token against it.
- The relay accepts any caller; the sealed blob is the authorization. The registration limit per IP stops mass
  sign-ups of blobs.
- Rotating the seal key makes all blobs and keys invalid: pushes answer `410`, servers delete the rows, and apps
  register again on the next start.

## Tests

- `pushrelay`: seal and open, a changed blob fails, `device_key` is stable for one token and differs per environment;
  the handler against a fake APNs (`httptest`) for each answer row above; payload cutting at 4 KiB; both limits.
- `push`: `RelayClient` against a fake relay for `204`, `410`, `400`, `503`, `502` and a timeout; the route checks;
  `deliverApns` deletes the row on `Gone`. Run on SQLite and Postgres (`testdb.EachBackend`).
- `TestEmbeddedCatalogFollowsTheRules` and `TestRoutesMatchOpenAPI`.
- `apps/mobile`: `bunx tsc --noEmit -p .`, `bun test src`.
- Live: a local relay with the sandbox environment and a development build on an iPhone, a test push from
  Account → Notifications, then a chat message from a second account.

## Rollout

1. Build and deploy the relay on `push.orbit.so`, with its own seal key.
2. Ship the server and the app together. The app is not public yet, so no old app version needs the old route.
3. Remove `ORBIT_APNS_*` from Orbit Cloud and set them on the relay.
4. Update `docs/operations.md` and add a change file (`added`: native iPhone notifications on self-hosted servers;
   `changed --breaking` for operators who set `ORBIT_APNS_*` for a custom app build).

## Open questions

1. **One relay for Jean and Orbit?** One `.p8` key signs pushes for every app of the team, so Jean's relay could serve
   Orbit with a per-app topic. Recommendation: no. The payloads differ, and separate deploys keep one app's changes
   from breaking the other.
2. **Android.** The relay could also hold the Firebase service account and send FCM pushes, with the same blob
   design. Recommendation: build iOS first, and add FCM to the same relay as a second step.
3. **Relay on by default on self-hosted servers?** Recommendation: yes, with `off` to opt out, and a line in the
   setup docs. The alternative is off by default, so self-hosted users get no native push until an admin turns it
   on.
4. **Hide content.** An option (per server or per phone) to send only "New notification" through the relay, as Jean's
   "Hide session names". Recommendation: not in the first version.
