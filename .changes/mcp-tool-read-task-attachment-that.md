---
type: added
---
MCP tools `read_task_attachment` and `read_doc_file` that show a task or doc image to the AI client [#45](https://github.com/coollabsio/orbit/issues/45)

- They return a PNG, JPEG, GIF or WebP file of up to 3 MiB as MCP image content, with the same access checks as `download_task_attachment` and `download_doc_file`
