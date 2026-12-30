---
type: added
---
Voice and video calls with screen share in channels, group messages and direct messages, in beta

- Calls are in beta: `Admin → Calls`, `Voice & video` and the call view show a `Beta` mark
- Calls connect people directly (P2P) and move to the Relay in Orbit when they grow, with a built-in TURN server. Calls are off until the root user turns them on in `Admin → Calls`, and they are set there
- Incoming calls ring on the web, iOS and Android, and a call in progress shows on its channel and on the `Chat` link
- Calls have their own sounds: the ring, joining and leaving, others coming and going, mute, deafen and reconnecting. The `Call sounds` switch in `Notifications → Sounds` turns them off; an incoming call still rings
- Open UDP ports 3478 and 49160–49359 (TURN) and 3479 (Relay) on the server. See `docs/operations.md`
