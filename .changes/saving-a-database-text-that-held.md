---
type: fixed
---
Saving a database text that held a NUL character failed on Postgres

- The search text stores the character as U+FFFD, as the sort key does
