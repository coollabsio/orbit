---
type: changed
breaking: true
---
Moved the `ORBIT_APNS_*` variables from the server to the new `orbit push-relay` command

- The server ignores them and warns. A custom build of the iOS app needs its own relay: run `orbit push-relay` with the APNs key and set `ORBIT_PUSH_RELAY_URL` on the server
