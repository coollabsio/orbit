---
type: changed
---
The error for a stale `cursor` of `query_database` (REST and MCP), now 400 `invalid_cursor` instead of 422

- A cursor holds the place of the last row, so rows edited between two pages are not skipped or repeated
