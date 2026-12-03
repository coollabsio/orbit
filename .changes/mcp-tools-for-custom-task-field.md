---
type: added
---
MCP tools for custom task field edits, time entry edits, one database view and mail draft files

- `update_task_field`, `delete_task_field`, `update_time_entry`, `delete_time_entry`, `get_database_view`, `upload_draft_attachment` and `update_draft_attachment` do what the REST API does. `create_comment` takes `parent_id` for a reply, and `create_doc` and `update_doc` take `icon`
