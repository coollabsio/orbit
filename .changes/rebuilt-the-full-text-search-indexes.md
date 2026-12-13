---
type: maintenance
---
Rebuilt the full-text search indexes with the workspace inside each index

- After the upgrade, a background job indexes older items in small batches, and search uses the older indexes until it finishes
- On Postgres, the upgrade enables the `btree_gin` extension
