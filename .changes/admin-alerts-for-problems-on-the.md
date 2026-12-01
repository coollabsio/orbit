---
type: added
---
Admin alerts for problems on the server, in the sidebar and in `Admin → Alerts`

- Orbit opens an alert when the mail certificate renewal fails, the certificate expires within 14 days, a DNS record stays at Cloudflare, or a scheduled backup fails. The alert ends by itself when the problem ends, or when an admin dismisses it. For a failed certificate renewal or backup, every instance admin also gets one email when `System email` is set
