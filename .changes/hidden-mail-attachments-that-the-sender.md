---
type: fixed
---
Hidden mail attachments that the sender marked as inline but the message body does not show [#209](https://github.com/coollabsio/orbit/issues/209)

- Only an image that the body shows through `cid:` stays out of the attachment list; other parts are listed and count for the `Has attachments` filter, also in mail received before the upgrade
