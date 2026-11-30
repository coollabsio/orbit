---
type: added
---
Warning in `Admin → Mail` when mail clients connect from 127.0.0.1 without a PROXY header

- In production, a loopback client address means a proxy on the same host hides the sender, so SPF checks the wrong address. The health card says how to fix it.
