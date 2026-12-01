---
type: added
---
Mail host name setting in `Admin → Mail`, so `ORBIT_MAIL_HOSTNAME` is optional

- Every server takes a saved name within a minute. When `ORBIT_MAIL_HOSTNAME` is set, it wins and the field is read only. Until a name is set, the listener greets with the host of the public origin, and `Health` shows the missing name
- After the name changes, the daily renewal replaces the certificate for the old name
