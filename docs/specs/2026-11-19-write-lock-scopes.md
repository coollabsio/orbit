# Write-lock scopes for write transactions

Date: 2026-11-19. Status: classification. The server is written in Go now; the names and sites below are the Go ones
(`server/internal/...`). The rows were first classified on the earlier Rust code, so a row whose Site is
`no 1:1 Go site` has no Go function of the same name; find its transaction with the Function column.

## What this is

On Postgres, every `Database.ImmediateTransaction()` and the collab hub's write transaction take one global
advisory lock (`server/internal/platform/db/writelock.go`). All writers of the cluster run one at a
time. `Database.WorkspaceTransaction(workspaceID)` will take the global lock in shared mode and an exclusive lock
for one workspace. Transactions of different workspaces then run in parallel. Transactions of the same workspace
still run one at a time. `ImmediateTransaction()` keeps the global lock in exclusive mode, so it still excludes
every other writer. SQLite does not change: every writer keeps `BEGIN IMMEDIATE`.

This document puts each write transaction in one of three classes:

- **W (workspace-safe).** The transaction reads and then writes only rows of one workspace. The workspace id is
  known before the transaction starts. A global or cross-workspace row that it touches is protected by a unique
  constraint, by `ON CONFLICT`, or by one atomic statement. Insert-only rows (audit, notifications, job enqueue,
  live events) are safe.
- **G (needs global).** The transaction reads and then writes rows that several workspaces share, touches several
  workspaces, or finds its workspace only inside the transaction. Keep `ImmediateTransaction()`.
- **A (atomic).** The transaction is one atomic statement, or independent atomic statements, guarded by
  constraints. It is correct with no serialization at all. A later step can move these to a plain
  `Transaction()`. Until then, `WorkspaceTransaction` is also correct for an A site that has a workspace id.

**The rule.** Move a site to `WorkspaceTransaction` only when it is W. A W site and a G site still exclude each
other, because G takes the global lock in exclusive mode. Thus a mixed state is always safe: you can move one
site at a time, and any site that stays on `ImmediateTransaction()` stays correct. The only new risk is between
two W transactions of different workspaces. Each W row below names why that pair cannot break an invariant.

**How the list was made.** The site list is `rg -n "ImmediateTransaction\(|WorkspaceTransaction\(|JobsTransaction\(" server
--glob '!**/*_test.go'` on the Rust code at commit `1454f60c`. It gives 340 hits. Three hits are doc comments, not calls
(three in the mail code). One hit is test code. This leaves
336 production call sites.

## Shared helpers checked

These helpers run inside many W candidates. Each one is per workspace:

- `ensureStorageQuota` (`server/internal/platform/files/upload.go:451`) reads the quota from `instance_settings` and
  only reads it. It sums `attachment_blobs` of one workspace. The invariant is per workspace. `SaveLimits` writes
  the quota under the global exclusive lock, so it never runs during a W transaction.
- `ensureTrialCapacity` (`server/internal/billing/store.go:122`) reads the subscription and the usage of
  one workspace.
- `appendEvents` (`server/internal/live/events.go:23`) numbers events with `MAX(seq)+1` per workspace.
- Task numbers come from a trigger that runs one atomic `UPDATE projects SET task_counter = task_counter + 1` per
  project. The unique index `tasks_project_number` backs it.
- Positions (`MAX(position)+1`, renumbering) are per project, status, database, parent page, category or
  workspace. A workspace lock covers them.
- `notifications` and `oauth_grants` have a `workspace_id` column. Notifications are insert-only or use
  `ON CONFLICT`.
- `attachment_blobs` are unique per `(workspace_id, sha256, byte_size)`. Profile-picture blobs use the user id in
  the `workspace_id` column (see the unsure list).
- Collab updates (`page_collab_updates`) use a global identity `seq`. Every reader filters by `page_id AND seq > $n`
  (`server/internal/collab/hub.go`). Every writer to the log of one page holds that page's workspace
  lock. Per-page order thus matches commit order.

## Chat

| Site | Function | Class | Workspace id source | Reason |
|---|---|---|---|---|
| `server/internal/chat/conversations.go:168` | CreateChannel | W | `workspace_id` | Name check, position and members are per workspace. |
| `server/internal/chat/conversations.go:231` | UpdateChannel | W | `workspace_id` | Name check, position and member backfill per workspace. |
| `server/internal/chat/conversations.go:342` | ArchiveChannel | W | `workspace_id` | One UPDATE after an access check. |
| `server/internal/chat/conversations.go:372` | JoinChannel | W | `workspace_id` | Membership check, then member and system row. |
| `server/internal/chat/conversations.go:411` | LeaveChannel | W | `workspace_id` | Deletes members of one conversation. |
| `server/internal/chat/conversations.go:441` | AddChannelMembers | W | `workspace_id` | Reads members, inserts the difference. |
| `server/internal/chat/conversations.go:514` | RemoveChannelMember | W | `workspace_id` | Same shape as leave_channel. |
| `server/internal/chat/conversations.go:558` | OpenDm | W | `workspace_id` | Select by `(workspace_id, dm_key)`, then insert. Reads `user_blocks` only. |
| `server/internal/chat/conversations.go:650` | CreateCategory | W | `workspace_id` | `MAX(position)+1` per workspace. |
| `server/internal/chat/conversations.go:678` | RenameCategory | W | `workspace_id` | One UPDATE in the workspace. |
| `server/internal/chat/conversations.go:700` | DeleteCategory | W | `workspace_id` | Moves channels, deletes the category. |
| `server/internal/chat/conversations.go:774` | PlaceCategory | W | `workspace_id` | Renumbers categories of the workspace. |
| `server/internal/chat/conversations.go:820` | PlaceChannel | W | `workspace_id` | Renumbers sibling channels. |
| `server/internal/chat/messages.go:301` | SendMessage | W | `workspace_id` | Nonce dedupe, counters, mentions, notifications, mark-read: all per conversation. |
| `server/internal/chat/bots.go:101` | PostAsBot | W | `target.workspace_id` (webhook lookup before the tx) | Same as send_message, plus `last_used_at` of this webhook. |
| `server/internal/chat/messages.go:471` | ForwardMessage | W | `workspace_id` | The source must be in the same workspace. |
| `server/internal/chat/messages.go:604` | EditMessage | W | `workspace_id` | Recounts counters of one conversation. |
| `server/internal/chat/messages.go:642` | DeleteMessage | W | `workspace_id` | `removeMessage`, one conversation. |
| `server/internal/chat/messages.go:676` | SetReaction | W | `workspace_id` | Reaction cap per message, insert `ON CONFLICT`. |
| `server/internal/chat/messages.go:724` | SetPinned | W | `workspace_id` | Reads pin state, then UPDATE and system row. |
| `server/internal/chat/state.go:95` | MarkRead | W | `workspace_id` | One member row and notifications of one conversation. |
| `server/internal/chat/state.go:139` | MarkUnread | W | `workspace_id` | Cursor and recount, one conversation. |
| `server/internal/chat/state.go:208` | MarkThreadRead | W | `workspace_id` | Thread member upsert `ON CONFLICT`. |
| `server/internal/chat/state.go:239` | SetThreadFollow | W | `workspace_id` | Reads, then upserts the thread member. |
| `server/internal/chat/state.go:275` | MarkAllRead | W | `workspace_id` | Loops over the actor's conversations, filtered by workspace. |
| `server/internal/chat/state.go:393` | RestoreRead | W | `workspace_id` | Every cursor is limited to the workspace. |
| `server/internal/chat/state.go:448` | UpdateState | W | `workspace_id` | Reads, then updates one member row. |
| `server/internal/chat/files.go:163` | FinalizeFile | W | `workspace_id` (= `upload.workspace_id`) | Upload state and blob, both per workspace. |
| `server/internal/chat/interactions.go:79` | PrepareClick | W | `call.workspace_id` | Token insert by unique hash. See unsure list: it also deletes expired tokens of all workspaces. |
| `server/internal/chat/interactions.go:204` | UseResponseToken | G | - | Workspace found inside the tx. Read-then-decrement of `uses_left`; a race gives a CHECK error. See unsure list. |
| `server/internal/chat/interactions.go:269` | ReplaceBotMessage | W | `response.target.workspace_id` | Loads the conversation in that workspace, then rewrites. |
| `server/internal/chat/interactions.go:293` | DeleteBotMessage | W | `response.target.workspace_id` | `removeMessage`. |
| `server/internal/chat/webhooks.go:270` | CreateWebhook | W | `workspace_id` | Webhook cap per channel. |
| `server/internal/chat/webhooks.go:311` | UpdateWebhook | W | `workspace_id` | One webhook row. |
| `server/internal/chat/webhooks.go:336` | RotateWebhook | W | `workspace_id` | One webhook row. |
| `server/internal/chat/webhooks.go:374` | SetRequestURL | W | `workspace_id` | One webhook row. |
| `server/internal/chat/webhooks.go:411` | SigningSecret | W | `workspace_id` | Reads, then maybe rotates one row. |
| `server/internal/chat/webhooks.go:483` | RecordDelivery | A | - | Insert, then trim to the newest 20 of one webhook. Callers have `target.workspace_id` for W. |
| `server/internal/chat/webhooks.go:506` | RevokeWebhook | W | `workspace_id` | One UPDATE. |
| `server/internal/chat/emoji.go:177` | CreateEmoji | W | `workspace_id` | Emoji cap and name per workspace. |
| `server/internal/chat/emoji.go:213` | DeleteEmoji | W | `workspace_id` | One DELETE. |
| `server/internal/chat/stickers.go:153` | CreateSticker | W | `workspace_id` | Sticker cap and name per workspace. |
| `server/internal/chat/stickers.go:189` | DeleteSticker | W | `workspace_id` | One DELETE. |
| `server/internal/chat/safety.go:144` | ReportMessage | W | `workspace_id` | One report per (message, reporter); notifications `ON CONFLICT`. |
| `server/internal/chat/safety.go:241` | DeleteReportedMessage | W | `workspace_id` | `removeMessage` in one conversation. |
| `server/internal/chat/safety.go:336` | BlockUser | A | - | `user_blocks` is user-level. One `INSERT ON CONFLICT DO NOTHING`. Keep on the global lock until the unsure item is settled. |

## Docs, pages and collab

| Site | Function | Class | Workspace id source | Reason |
|---|---|---|---|---|
| no 1:1 Go site | insert_page | W | `workspace_id` | Trial capacity, sibling renumber, schema, mentions, audit. Reads the global collab generation only. |
| `server/internal/pages/store.go:224` | OrderChildren | W | `workspace_id` | Renumbers siblings. |
| no 1:1 Go site | write_page | W | `workspace_id` | Version-guarded UPDATE, per-page versions, per-page collab log. |
| no 1:1 Go site | move_page_expecting | W | `workspace_id` | Siblings, descendants and row values in the workspace. |
| no 1:1 Go site | delete_page_expecting | W | `workspace_id` | Trashes a subtree of the workspace. |
| no 1:1 Go site | unlink_trashed | W | `workspace_id` | One tx per linking page of the workspace. |
| no 1:1 Go site | restore_page | W | `workspace_id` | Trial capacity, then siblings and restore. |
| no 1:1 Go site | purge_trashed_root | W | `workspace_id` | Deletes pages in batches; cascades are per page. |
| no 1:1 Go site | duplicate_page | W | `workspace_id` | Copies pages and files of the same workspace; trial capacity. |
| `server/internal/pages/favorites.go:30` | AddFavorite | W | `workspace_id` | Favorites of (user, this workspace). |
| `server/internal/pages/favorites.go:77` | RemoveFavorite | W | `workspace_id` | Same. |
| `server/internal/pages/favorites.go:110` | MoveFavorite | W | `workspace_id` | Same. |
| `server/internal/pages/favorites.go:224` | SetLock | W | `workspace_id` | Reads lock state, then UPDATE and audit. |
| `server/internal/pages/favorites.go:279` | RecordVisit | A | - | Upsert `ON CONFLICT (user_id, page_id)` and a trim. W with `workspace_id` is also fine. |
| `server/internal/pagecomments/store.go:99` | CreateThread | W | `workspace_id` | Thread, comment, mentions, audit. |
| `server/internal/pagecomments/store.go:131` | AddComment | W | `workspace_id` | Comment, `touch_thread`, notifications. |
| `server/internal/pagecomments/store.go:164` | UpdateComment | W | `workspace_id` | Mentions of one comment. |
| `server/internal/pagecomments/store.go:205` | DeleteComment | W | `workspace_id` | Counts comments of one thread, then deletes. |
| `server/internal/pagecomments/store.go:256` | DeleteThread | W | `workspace_id` | Role check and count per thread. |
| `server/internal/pagecomments/store.go:299` | SetResolved | W | `workspace_id` | Conditional UPDATE and audit. |
| no 1:1 Go site | restore_page_version | W | `workspace_id` | Per-page versions and collab log. |
| `server/internal/pagefiles/pagefiles.go:128` | Finalize | W | `workspace_id` (= `upload.workspace_id`) | Upload state, blob, file row, audit. |
| no 1:1 Go site | initialize | W | `room.workspace_id` (set in `load()` before the tx) | Insert `page_collab_docs ON CONFLICT (page_id)`. |
| no 1:1 Go site | rebuild | W | `room.workspace_id` | Overwrites the snapshot of one page, deletes its log. |
| no 1:1 Go site | persist | W | `room.workspace_id` | Per-page log and snapshot; projection writes that page or task only. A page never changes workspace. |

## Tasks

| Site | Function | Class | Workspace id source | Reason |
|---|---|---|---|---|
| `server/internal/tasks/core_write_integrations.go:103` | reconcileGithubAttribution | W | loop `workspace_id` (read before each tx) | One workspace per tx. Runs once at startup. |
| `server/internal/tasks/meta_projects.go:126` | CreateProjectWithID | W | `workspace_id` | Key unique per `(workspace_id, project_key)`. |
| `server/internal/tasks/meta_projects.go:196` | UpdateProject | W | `workspace_id` | Version check; key constraint. |
| `server/internal/tasks/meta_projects.go:272` | DeleteProject | W | `workspace_id` | Version-checked tombstone. |
| `server/internal/tasks/meta_projects.go:311` | RestoreProject | W | `workspace_id` | Key conflict check in the workspace. |
| no 1:1 Go site | empty_trash_batches | W | `workspace_id` | Blobs per workspace; deletion queue `ON CONFLICT`. |
| no 1:1 Go site | purge_trashed_project | W | `workspace_id` | Token rows changed by project id in single statements. |
| `server/internal/tasks/meta_statuses.go:87` | CreateStatus | W | `workspace_id` | `MAX(position)+1` per project. |
| `server/internal/tasks/meta_statuses.go:125` | UpdateStatus | W | `workspace_id` | Version check; bulk update of that status's tasks. |
| `server/internal/tasks/meta_statuses.go:191` | DeleteStatus | W | `workspace_id` | Counts tasks, then deletes. |
| `server/internal/tasks/meta_statuses.go:231` | ReorderStatuses | W | `workspace_id` | Positions per project. |
| `server/internal/tasks/meta_statuses.go:308` | CreateLabel | W | `workspace_id` | `UNIQUE(project_id, name)`. |
| `server/internal/tasks/meta_statuses.go:336` | UpdateLabel | W | `workspace_id` | Version check; name constraint. |
| `server/internal/tasks/meta_statuses.go:372` | DeleteLabel | W | `workspace_id` | Version-checked delete. |
| `server/internal/tasks/core_write.go:50` | insertTask | W | `workspace_id` | Trial capacity, positions, atomic per-project counter, notifications. |
| `server/internal/tasks/core_write_integrations.go:173` | SyncGithubWorkItem | W | `workspace_id` | Service account per workspace (unique index); link key includes `workspace_id`. |
| `server/internal/tasks/core_write_integrations.go:459` | CreateDiscordTask | W | `workspace_id` | Idempotency in `integration_events` per workspace. |
| `server/internal/tasks/core_write.go:276` | UpdateTask | W | `workspace_id` | Task, relations, assignees, labels, sub-issue automation; project move uses the atomic counter. |
| `server/internal/tasks/core_write.go:468` | updateManyTasks | W | `workspace_id` | Same as update_task, several tasks of one workspace. |
| `server/internal/tasks/core_trash.go:34` | deleteTask | W | `workspace_id` | Trash of task and descendants. |
| `server/internal/tasks/core_trash.go:71` | purgeTask | W | `workspace_id` | Blob reference counts per workspace. |
| `server/internal/tasks/core_trash.go:175` | restoreTask | W | `workspace_id` | Trial capacity, then restore. |
| `server/internal/tasks/social_comments.go:131` | ImportComment | W | `workspace_id` | Comment insert and notifications. |
| `server/internal/tasks/social_comments.go:245` | UpdateComment | W | `workspace_id` | Version check; mentions. |
| `server/internal/tasks/social_comments.go:311` | DeleteComment | W | `workspace_id` | Version-checked delete. |
| `server/internal/tasks/social_notifications.go:105` | MarkNotificationRead | A | - | One `UPDATE … COALESCE(read_at)` on one row. |
| `server/internal/tasks/meta_plans.go:153` | CreateCycle | W | `workspace_id` | Overlap check, `MAX(number)+1` per project. |
| `server/internal/tasks/meta_plans.go:186` | FindOrCreateCycle | W | `workspace_id` | Same. |
| `server/internal/tasks/meta_plans.go:233` | UpdateCycle | W | `workspace_id` | Version and overlap check. |
| `server/internal/tasks/meta_plans.go:283` | DeleteCycle | W | `workspace_id` | Version-checked delete. |
| `server/internal/tasks/meta_plans.go:313` | MoveUnfinishedTasks | W | `workspace_id` | Bulk task update; carryover `ON CONFLICT`. |
| `server/internal/tasks/meta_plans.go:459` | CreateMilestone | W | `workspace_id` | Position per project; name unique. |
| `server/internal/tasks/meta_plans.go:490` | UpdateMilestone | W | `workspace_id` | Version check. |
| `server/internal/tasks/meta_plans.go:541` | DeleteMilestone | W | `workspace_id` | Version-checked delete. |
| `server/internal/tasks/meta_plans.go:570` | ReorderMilestones | W | `workspace_id` | Positions per project. |
| `server/internal/tasks/core_relations.go:460` | AddTaskRelation | W | `workspace_id` | Pair lookup; unique pair indexes. |
| `server/internal/tasks/core_relations.go:551` | RemoveTaskRelation | W | `workspace_id` | Delete, or unmark through `update_task_in_tx`. |
| no 1:1 Go site | create_view | A | - | Plain insert and audit. |
| no 1:1 Go site | update_view | W | `workspace_id` | Version check, then update. |
| no 1:1 Go site | delete_view | W | `workspace_id` | Permission check, then delete. |
| `server/internal/views/store.go:348` | SetFavorite | W | `workspace_id` | Favorite position over this workspace's views. |
| `server/internal/views/store.go:392` | ReorderFavorites | W | `workspace_id` | Same. |
| `server/internal/views/store.go:448` | SetProjectOrder | W | `workspace_id` | Positions of (workspace, user). |
| `server/internal/views/store.go:516` | PutPreference | A | - | One upsert `ON CONFLICT (workspace_id, user_id, page_key)`. |
| `server/internal/tasks/meta_members.go:82` | AddProjectMember | W | `workspace_id` | Insert `ON CONFLICT`. |
| `server/internal/tasks/meta_members.go:135` | RemoveProjectMember | W | `workspace_id` | One delete and audit. |
| no 1:1 Go site | create_teamspace | W | `workspace_id` | `MAX(position)+1` per workspace. |
| no 1:1 Go site | update_teamspace | W | `workspace_id` | Unique index `teamspaces_project`. |
| no 1:1 Go site | move_teamspace | W | `workspace_id` | Renumbers teamspaces of the workspace. |
| no 1:1 Go site | delete_teamspace_unchecked | W | `workspace_id` | Counts, then deletes in the workspace. |

## Databases

| Site | Function | Class | Workspace id source | Reason |
|---|---|---|---|---|
| `server/internal/databases/rows.go:40` | CreateRowWithID | W | `workspace_id` | `open` rejects other workspaces; counter per property. |
| `server/internal/databases/rows.go:64` | insertRow | W | `workspace_id` | Row cap per database, trial capacity, positions, unique_id per property. |
| `server/internal/databases/rows.go:181` | UpdateValues | W | `workspace_id` | Values, relations, dependents in the workspace. |
| `server/internal/databases/rows.go:250` | TrashRows | W | `workspace_id` | Subtree UPDATE in the workspace. |
| `server/internal/databases/rows.go:308` | MoveRow | W | `workspace_id` | Renumbers rows of one database. |
| no 1:1 Go site | create_view | W | `workspace_id` | View cap and position per database. |
| no 1:1 Go site | update_view | W | `workspace_id` | Renumbers views of one database. |
| no 1:1 Go site | delete_view | W | `workspace_id` | Last-view check per database. |
| `server/internal/databases/properties.go:50` | CreateProperty | W | `workspace_id` | Property cap per database; relation target in the same workspace. |
| `server/internal/databases/properties.go:194` | UpdateProperty | W | `workspace_id` | Counter per property. |
| `server/internal/databases/properties.go:371` | DeleteProperty | W | `workspace_id` | Relations, positions, views in the workspace. |
| `server/internal/databases/templates.go:677` | CreateTemplate | W | `workspace_id` | Template cap per database; trial capacity. |
| `server/internal/databases/templates.go:777` | UpdateTemplate | W | `workspace_id` | Renumbers per database. |
| `server/internal/databases/templates.go:828` | DeleteTemplate | W | `workspace_id` | Deletes a subtree of this database. |
| `server/internal/databases/links.go:34` | CreateLink | W | `workspace_id` | Link, view, audit. |
| `server/internal/databases/links.go:112` | DeleteLink | W | `workspace_id` | Delete by id, audit. |
| `server/internal/databases/forms.go:45` | SubmitForm | W | `workspace_id` | Hourly cap counts audit rows per (workspace, actor). |
| `server/internal/databases/buttons.go:357` | PressButton | W | `workspace_id` | Target database in the same workspace. |
| `server/internal/databases/import.go:520` | ImportCSV | W | `workspace_id` | Row cap, trial capacity, counter per property. |
| `server/internal/databases/relation_import.go:61` | ImportRelation | W | `workspace_id` (Notion import job) | Property id PK; links `ON CONFLICT`. |
| `server/internal/databases/relation_import.go:117` | ImportRollup | W | `workspace_id` (Notion import job) | Same. |
| `server/internal/databases/search.go:215` | FillSearchText | G | - | Picks any row of any workspace inside the tx. Could become W (see unsure list). |

## Mail

| Site | Function | Class | Workspace id source | Reason |
|---|---|---|---|---|
| `server/internal/mailintake/intake.go:279` | Accept | A | - | Mail keys: SELECT, then `INSERT … ON CONFLICT (workspace_id, version)`, then SELECT. |
| `server/internal/mailintake/intake.go:279` | Accept | G | - | One tx writes receipts and jobs for every recipient workspace. |
| `server/internal/mailstore/ingest.go:270` | Ingest | W | `receipt.workspace_id` (loaded before the tx; a trigger keeps it fixed) | Message unique per receipt; thread message unique per mailbox. |
| `server/internal/mailstore/ingest.go:417` | RetryReceipt | W | `workspace_id` | Receipt and jobs of the workspace; enqueue only. |
| `server/internal/mailstore/ingest.go:460` | Purge | G | - | Daily cleanup over all workspaces. |
| `server/internal/mailstore/reading.go:810` | UpdateThreads | W | `workspace_id` | Threads, user state upserts, labels of the workspace. |
| `server/internal/mailstore/content.go:152` | SetSenderPref | A | - | One upsert `ON CONFLICT (membership_id, address)`. |
| `server/internal/mailstore/mailboxes.go:876` | CreateMailbox | W | `workspace_id` | Address `UNIQUE(domain_id, local_part)`; domain must be in the workspace. |
| no 1:1 Go site | update_mailbox | W | `workspace_id` | One mailbox. |
| `server/internal/mailstore/mailboxes.go:1062` | DeleteMailbox | W | `workspace_id` | One mailbox; cascades stay inside. |
| no 1:1 Go site | set_mailbox_status | W | `workspace_id` | One mailbox. |
| no 1:1 Go site | add_member | W | `workspace_id` | Insert `ON CONFLICT`. |
| `server/internal/workspaces/members.go:336` | removeMember | W | `workspace_id` | One member row. |
| no 1:1 Go site | add_alias | W | `workspace_id` | Address unique constraint. |
| no 1:1 Go site | remove_address | W | `workspace_id` | One alias. |
| `server/internal/mailstore/mailboxes.go:1254` | BulkPersonal | W | `workspace_id` | Same as create_mailbox for members of one workspace. |
| `server/internal/mailstore/labels.go:146` | CreateLabel | W | `workspace_id` | `UNIQUE(workspace_id, lower(name))`. |
| `server/internal/mailstore/labels.go:186` | UpdateLabel | W | `workspace_id` | Same. |
| `server/internal/mailstore/labels.go:236` | DeleteLabel | W | `workspace_id` | One label. |
| `server/internal/mailstore/providers.go:484` | CreateProvider | W or G | `ProviderScopeWorkspace(id)` | Workspace scope is W. Instance scope is G (instance-wide provider). |
| `server/internal/mailstore/providers.go:529` | UpdateProvider | W or G | `ProviderScopeWorkspace(id)` | Same split. |
| `server/internal/mailstore/providers.go:599` | DeleteProvider | W or G | `ProviderScopeWorkspace(id)` | Instance scope counts domains of all workspaces. |
| `server/internal/mailstore/providers.go:761` | SetDomainRoute | W | `workspace_id` | Updates its own domain; FK guards the provider. |
| `server/internal/mailstore/domains.go:745` | CreateDomain | G | - | Parent and child name claim across workspaces. No constraint covers subdomains. |
| `server/internal/mailstore/domains.go:848` | DeleteDomain | W | `workspace_id` | Address count of its own domain. |
| `server/internal/mailstore/domains.go:880` | SetCatchAll | W | `workspace_id` | Mailbox and domain in the workspace. |
| `server/internal/mailstore/domains.go:928` | SetDomainEnabled | W | `workspace_id` | Own domain. |
| `server/internal/mailstore/domains.go:977` | RequestDnsCheck | W | `workspace_id` | Job dedupe by domain id; a duplicate only adds a check. |
| `server/internal/mailstore/domains.go:413` | RecordDnsReport | G | - | Workspace found inside the tx; `move_domain` can change it. |
| `server/internal/mailstore/domains.go:1175` | MoveDomain | G | - | Touches two workspaces; cross-workspace name claim. |
| `server/internal/mailstore/health.go:119` | CreateHealthTest | G | - | Instance admin action; deletes expired tests of all workspaces. |

## Accounts and auth

Only two sites here are per workspace. Login, sessions, passwords, 2FA and instance settings stay global.

| Site | Function | Class | Workspace id source | Reason |
|---|---|---|---|---|
| `server/internal/identity/pending.go:69` | InsertFor | G | - | Install-wide `MAX_PENDING` cap: count, then insert. |
| `server/internal/identity/pending.go:107` | Take | A | - | One `DELETE … RETURNING`. |
| no 1:1 Go site | restore | A | - | One `INSERT … ON CONFLICT DO NOTHING`. |
| `server/internal/identity/throttle.go:256` | recordFailure | G | - | Per-email rate counter: read, compute, upsert. |
| `server/internal/identity/pending.go:107` | Take | G | - | Email caps by address, user or workspace: count, then insert. |
| no 1:1 Go site | claim_idempotency_key | A | - | `INSERT ON CONFLICT DO NOTHING` decides the claim. |
| `server/internal/oauth/routes.go:186` | register | G | - | Per-IP and install-wide client caps. |
| `server/internal/oauth/oauth.go:156` | PruneClients | G | - | Cluster-wide client cleanup. |
| `server/internal/oauth/routes.go:387` | authorize | A | - | Deletes expired requests, inserts one. |
| `server/internal/oauth/routes.go:453` | consent | A | - | One guarded UPDATE, then reads. |
| `server/internal/oauth/routes.go:581` | approve | G | - | Grants for up to 20 workspaces; final UPDATE has no single-use guard. |
| `server/internal/oauth/routes.go:715` | token | G | - | Code and refresh reuse detection: read, then write. |
| `server/internal/oauth/routes.go:913` | disconnect | A | - | One guarded UPDATE and audit. |
| `server/internal/admin/settings_store.go:79` | SetRegistrationOpen | G | - | `instance_settings`: open only when email works. |
| `server/internal/instance/zz_d7a.go:26` | SetMailSwitches | G | - | `instance_settings` singleton. |
| `server/internal/admin/settings_store.go:175` | SaveSMTP | G | - | `instance_settings` read-then-write. |
| `server/internal/admin/settings_store.go:213` | ClearSMTP | G | - | `instance_settings` with the registration rule. |
| `server/internal/admin/settings_store.go:245` | SaveLimits | G | - | Storage quota and owned-workspace limit that W txs read. |
| `server/internal/admin/settings_store.go:270` | SaveS3 | G | - | `instance_settings` S3 and files bucket. |
| `server/internal/admin/settings_store.go:296` | ClearS3 | G | - | Same. |
| `server/internal/admin/settings_store.go:316` | SaveStorageOptions | G | - | Files bucket rule. |
| `server/internal/platform/objectstorage/settings.go:121` | keepFilesBucket | G | - | Files bucket record. |
| `server/cmd/orbit/devdata.go:197` | forgetFilesBucket | G | - | Files bucket record (CLI). |
| `server/internal/admin/settings_store.go:434` | SaveJobLimits | G | - | `job_limits`, which job claim reads. |
| `server/internal/identity/account.go:212` | DeleteAccount | G | - | User row and memberships in every workspace. |
| `server/internal/identity/account.go:327` | StoreEmailChangeToken | G | - | One pending link per user. |
| `server/internal/identity/account.go:351` | ConfirmEmailChange | G | - | Email unique across users. |
| `server/internal/admin/accounts_store.go:447` | ChangeEmail | G | - | Email unique across users. |
| `server/internal/identity/providers_store.go:104` | ProviderAccount | G | - | Email and identity unique; may create a user. |
| `server/internal/identity/providers_store.go:194` | CreateProviderSessionAudited | G | - | Session vs suspend or unlink. |
| `server/internal/identity/providers_store.go:245` | ConnectIdentity | G | - | One identity per (provider, subject). |
| `server/internal/identity/providers_store.go:276` | ConfirmWithProvider | G | - | Reauthentication vs disconnect. |
| `server/internal/identity/providers_store.go:309` | DisconnectIdentity | G | - | A user keeps at least one sign-in method. |
| `server/internal/admin/settings_store.go:473` | SaveSignInProvider | A | - | Upsert `ON CONFLICT (provider)` and audit. |
| `server/internal/admin/settings_store.go:508` | RemoveSignInProvider | G | - | Registration rule counts providers. |
| `server/internal/apitokens/store.go:172` | Create | W | `workspace_id` | Service account name unique per workspace (index). |
| `server/internal/apitokens/store.go:293` | Revoke | W | `workspace_id` | Guarded UPDATE of a token of the workspace. |
| `server/internal/identity/store.go:105` | RecordSecurityEvent | A | - | One global audit insert. |
| `server/internal/identity/store.go:146` | InitializeSetupToken | G | - | `installation_state` singleton. |
| `server/internal/identity/store.go:174` | RotateSetupToken | G | - | Same. |
| no 1:1 Go site | store_setup_token | G | - | Same. |
| `server/internal/identity/zz_d10.go:18` | CompleteSetup | G | - | Creates the root user and first workspace. |
| no 1:1 Go site | set_suspended_unchecked | G | - | User row and all sessions. |
| `server/internal/identity/store.go:640` | StoreRegistrationToken | G | - | One link per email; no unique index. |
| `server/internal/identity/store.go:661` | RegisterOpenAccount | G | - | Email unique; creates user and session. |
| no 1:1 Go site | issue_recovery_token_as_admin | G | - | Admin checks on users. |
| `server/internal/admin/accounts_store.go:356` | SetInstanceAdmin | G | - | `users.installation_admin`. |
| `server/internal/identity/operator.go:34` | SetRootAsOperator | G | - | `installation_state.root_user_id`. |
| no 1:1 Go site | is_root | A | - | Read only. Needs no write tx. |
| `server/internal/identity/profile.go:95` | UpdateProfileAudited | A | - | One UPDATE of `users`, audits in each workspace of the user. |
| `server/internal/identity/profile_routes.go:373` | setAvatarAudited | G | - | Avatar blob scope is the user id; races reconcile and `replace_blob`. |
| `server/internal/identity/profile_routes.go:400` | removeAvatar | A | - | One DELETE and audits. |
| `server/internal/identity/store.go:498` | ChangePasswordKeepingSession | G | - | Password vs concurrent login. |
| no 1:1 Go site | store_recovery_token | G | - | One token per user; no unique index. |
| `server/internal/identity/store.go:547` | StoreRecoveryTokenAudited | G | - | Same. |
| no 1:1 Go site | complete_recovery | G | - | Single-use token; password vs login. |
| `server/internal/identity/store.go:580` | CompleteRecoveryAudited | G | - | Same. |
| `server/internal/identity/store.go:392` | CreateSessionAudited | G | - | Login vs password change or suspend. |
| `server/internal/identity/store.go:463` | RevokeSessionAudited | A | - | One guarded UPDATE and audit. |
| `server/internal/identity/twofactor_store.go:141` | EnableTOTP | G | - | Recovery code set vs regenerate. |
| `server/internal/identity/twofactor_store.go:178` | UseRecoveryCode | A | - | One DELETE; row count decides. |
| `server/internal/identity/twofactor_store.go:204` | RegenerateRecoveryCodes | G | - | Reads TOTP state, replaces codes. |
| `server/internal/identity/twofactor_store.go:238` | DisableTOTP | A | - | Two unconditional DELETEs. |
| no 1:1 Go site | reset_two_factor_as_admin | G | - | Admin checks on users. |
| `server/internal/identity/passkeys.go:843` | SavePasskey | A | - | `INSERT ON CONFLICT (credential_id)`. |
| `server/internal/identity/passkeys.go:872` | DeletePasskey | G | - | Last sign-in method rule. |
| `server/internal/identity/passkeys.go:925` | CreatePasskeySessionAudited | G | - | Login vs suspend or delete. |

## Imports

No importer creates users. `import_people` only maps a person to a member who already exists. The `create`,
`start`, `insert` and `store_upload` sites are G for one reason: they count the user's active imports across all
workspaces, then write. No unique index enforces this.

| Site | Function | Class | Workspace id source | Reason |
|---|---|---|---|---|
| `server/internal/orbitimport/import.go:495` | Create | G | - | One active import per user, across workspaces. |
| `server/internal/orbitimport/import.go:584` | storeUpload | G | - | Same. |
| `server/internal/orbitimport/import.go:716` | Start | G | - | Same. |
| `server/internal/orbitimport/jobs.go:626` | plan | A | - | Inserts `ON CONFLICT (import_id, kind, source_id)`. |
| `server/internal/orbitimport/jobs.go:858` | failItem | A | - | Two atomic UPDATEs by import id. |
| `server/internal/orbitimport/chat.go:521` | writeMessage | W | `run.workspace_id` (pass it in) | Message, reactions and links `ON CONFLICT`. |
| `server/internal/orbitimport/chat.go:666` | refreshConversation | W | `run.workspace_id` (pass it in) | Rewrites counters; must exclude `send_message` of the same workspace. |
| `server/internal/obsidian/import.go:326` | insert | G | - | One active import per user. |
| no 1:1 Go site | start | G | - | Same. |
| no 1:1 Go site | fail_item | A | - | Two atomic UPDATEs by import id. |
| no 1:1 Go site | create | G | - | One active import per user. |
| no 1:1 Go site | start | G | - | Same. |
| `server/internal/asana/import.go:1067` | listTasks | W | `run.workspace_id` | Item inserts `ON CONFLICT`; reuse reads this workspace only. |
| no 1:1 Go site | fail_item | A | - | Two atomic UPDATEs. |
| no 1:1 Go site | create | G | - | One active import per user. |
| no 1:1 Go site | start | G | - | Same. |
| `server/internal/trello/import.go:1114` | prepareBoard | A | - | Two plain UPDATEs by import id. |
| no 1:1 Go site | list_cards | W | `run.workspace_id` | Same as asana list_tasks. |
| no 1:1 Go site | fail_item | A | - | Two atomic UPDATEs. |
| no 1:1 Go site | create | G | - | One active import per user. |
| no 1:1 Go site | start | G | - | Same. |
| no 1:1 Go site | list_issues | W | `run.workspace_id` | Inserts `ON CONFLICT`, cursor, reuse in this workspace. |
| no 1:1 Go site | fail_item | A | - | Two atomic UPDATEs. |
| no 1:1 Go site | create | G | - | One active import per user. |
| no 1:1 Go site | start | G | - | Same. |
| no 1:1 Go site | fail_item | A | - | Two atomic UPDATEs. |
| no 1:1 Go site | map | W | `workspace_id` | Maps to an existing member; reads users only. |
| no 1:1 Go site | move_tasks | W | `workspace_id` (job payload) | Up to 200 `update_task_in_tx` calls per tx, all in the workspace. |

## Jobs and platform

| Site | Function | Class | Workspace id source | Reason |
|---|---|---|---|---|
| `server/internal/platform/jobs/store.go:129` | Claim | G | - | Per-kind and per-workspace running limits read across all workspaces, then a lease. |
| no 1:1 Go site | complete | A | - | Compare-and-set on `claim_token`. |
| `server/internal/platform/jobs/store.go:335` | Fail | A | - | Only the claim-token UPDATE decides. |
| no 1:1 Go site | release | A | - | Compare-and-set, then delete its own attempt row. |
| no 1:1 Go site | append | W | `workspace_id` | `MAX(seq)+1` per workspace, insert, trim. |
| no 1:1 Go site | finalize | W | `upload.workspace_id` | Upload and reference in one workspace. Only tests call it. |
| `server/internal/platform/files/upload.go:718` | DeleteBlob | W | `workspace_id` | One UPDATE with NOT EXISTS; races an emoji finalize without a lock, so not A. |
| `server/internal/platform/files/upload.go:809` | ReplaceBlob | W | blob `workspace_id`, read before the tx (user id for avatars) | CAS on the blob, then references. See unsure list. |
| `server/internal/platform/files/upload.go:925` | unclaim | W | `claimed.blob.workspace_id` (user id for avatars) | Counts references, then deletes. See unsure list. |
| `server/internal/platform/files/upload.go:959` | claimBlob | W | `upload.workspace_id` (user id for avatars) | Quota per workspace; blob row `ON CONFLICT`. |
| no 1:1 Go site | reconcile | G | - | Reference count and delete over blobs of all workspaces. |
| no 1:1 Go site | reconcile | G | - | Untracked object has no workspace; deletes from the store inside the tx. |
| no 1:1 Go site | move_images_to_blobs | G | - | One-off move of avatars (user scope) and emoji. |
| no 1:1 Go site | composed_backup_waits_for_retention_attachment_mutation | test | - | Test code; not counted. |

## Other: workspaces, members, files, billing, export, integrations

| Site | Function | Class | Workspace id source | Reason |
|---|---|---|---|---|
| `server/internal/workspaces/store.go:361` | Create | G | - | Per-user cap of owned workspaces, counted across workspaces; `users.trial_started_at`. |
| no 1:1 Go site | delete_storage_file | A | - | Audit insert only. |
| `server/internal/workspaces/store.go:426` | Rename | W | `workspace_id` | Version CAS; names are not unique. |
| `server/internal/workspaces/members.go:204` | SetNote | W | `workspace_id` | `user_notes` written by one upsert or one delete. |
| `server/internal/workspaces/invitations.go:130` | Invite | W | `workspace_id` | Invitations per (workspace, email) with a unique index. |
| `server/internal/workspaces/invitations.go:236` | RevokeInvitation | W | `workspace_id` | One conditional UPDATE. |
| `server/internal/workspaces/invitations.go:344` | AcceptInvitation | W | invitation `workspace_id`, read by token hash before the tx (`invitation_write_lock`) | Membership unique; `email_verified_at` by one COALESCE. If the token is not found, only a global audit insert runs. |
| `server/internal/workspaces/invitations.go:439` | RegisterInvitedAccount | G | - | Creates a user and a session; email unique. |
| `server/internal/workspaces/invitations.go:606` | recordRegistrationFailure | A | - | Audit insert only. |
| `server/internal/workspaces/members.go:265` | ChangeRole | W | `workspace_id` | Version CAS; trial capacity; channel joins `ON CONFLICT`. |
| `server/internal/workspaces/members.go:336` | removeMember | W | `workspace_id` | Mailboxes, membership, tokens, grants and exports filtered by workspace. |
| `server/internal/workspaces/members.go:404` | TransferOwnership | G | - | Target's owned-workspace cap across workspaces. |
| `server/internal/workspaces/store.go:525` | setDeleted | G | - | Restore checks the owner's owned-workspace cap. |
| no 1:1 Go site | purge_expired | G | - | Picks tasks across all workspaces. |
| no 1:1 Go site | purge_expired | A | - | One DELETE over page versions. |
| no 1:1 Go site | purge_expired | G | - | Picks projects across workspaces. |
| no 1:1 Go site | purge_expired | W | `workspace_id` from the expired list | Blob batch of one deleted workspace. |
| no 1:1 Go site | purge_expired | W | `workspace_id` from the expired list | Pending uploads of one workspace. |
| no 1:1 Go site | purge_expired | W | `workspace_id` from the expired list | Deletes the workspace row. |
| no 1:1 Go site | purge_expired | A | - | One DELETE. |
| no 1:1 Go site | delete_in_batches | G | - | `DELETE … WHERE id IN (SELECT … LIMIT)` across workspaces; the subquery is not re-checked on Postgres. |
| no 1:1 Go site | record_maintenance | A | - | Insert only. |
| no 1:1 Go site | purge_attachment_files | G | - | Cluster-wide deletion queue checked against blobs of any workspace. |
| no 1:1 Go site | requeue_file_deletion | A | - | One `INSERT ON CONFLICT DO NOTHING`. |
| `server/internal/workspaces/roles.go:264` | SetProjectGrant | W | `workspace_id` | Grants of one project and user. |
| `server/internal/workspaces/roles.go:309` | RevokeProjectGrant | W | `workspace_id` | One DELETE. |
| `server/internal/workspaces/roles.go:337` | CreateRole | W | `workspace_id` | Role cap and name per workspace. |
| `server/internal/workspaces/roles.go:397` | UpdateRole | W | `workspace_id` | Version CAS, name per workspace. |
| `server/internal/workspaces/roles.go:457` | DeleteRole | W | `workspace_id` | One delete. |
| `server/internal/workspaces/roles.go:482` | SetMemberCustomRole | W | `workspace_id` | Membership version check. |
| no 1:1 Go site | save | W | `workspace_id` | Upsert `ON CONFLICT (workspace_id)`. |
| no 1:1 Go site | remove | W | `workspace_id` | Conditional UPDATE. |
| `server/internal/platform/objectstorage/settings.go:156` | forgetDrained | A | - | One DELETE. |
| `server/internal/attachments/store.go:151` | List | A | - | Read only. Needs no write tx. |
| `server/internal/attachments/store.go:219` | Delete | W | `workspace_id` | Reference delete; quarantine bump is one UPDATE. |
| no 1:1 Go site | finalize_for_member | W | `workspace_id` (= `upload.workspace_id`) | Permission read, then finalize in one workspace. |
| `server/internal/attachments/store.go:350` | finalize | W | `workspace_id` (checked equal to `upload.workspace_id`) | Comment and reference insert in one workspace. |
| `server/internal/billing/store.go:303` | recordAudit | A | - | Audit insert only. |
| `server/internal/billing/store.go:347` | applySubscription | W | `workspace_id` | Upsert `ON CONFLICT (workspace_id)`; customer id unique. |
| `server/internal/backupitems/store.go:441` | writePages | W | `meta.workspace_id` | Trial and row capacity, page tree, files in one workspace. |
| `server/internal/backupitems/store.go:778` | writeTask | W | `meta.workspace_id` | Trial capacity, positions, task rows. |
| `server/internal/workspaceexport/export.go:291` | queue | W | `workspace_id` | One active export per (workspace, requester, mode); unique index. |
| no 1:1 Go site | download | A | - | Audit insert only. |
| `server/internal/workspaceexport/export.go:464` | Run | A | - | One `UPDATE … RETURNING`. |
| `server/internal/workspaceexport/export.go:464` | Run | W | `workspace` (returned by the first tx) | Keep-newest update per (workspace, requester, mode). |
| `server/internal/workspaceexport/export.go:575` | Fail | A | - | One conditional UPDATE. |
| `server/internal/workspaceexport/export.go:590` | Expire | A | - | One UPDATE over all workspaces. |
| `server/internal/workspaceexport/export.go:644` | deleteExpired | A | - | One DELETE by id. |
| `server/internal/webhooks/routes.go:260` | write | W | `self.workspace_id` (route path) | Subscriptions and deliveries of the workspace; audit and enqueue. |
| `server/internal/integrations/routes.go:397` | saveGithubProjectConnection | A | - | One upsert `ON CONFLICT (project_id)`. W with path `workspace` is also fine. |
| `server/internal/integrations/routes.go:435` | deleteGithubProjectConnection | A | - | One DELETE. |
| `server/internal/integrations/webhook.go:169` | storeGithubApp | A | - | Atomic DELETE of the registration, insert with unique `app_id`. |
| no 1:1 Go site | github_webhook_from_database | A | - | One guarded UPDATE. |
| `server/internal/integrations/webhook.go:541` | updateGithubInstallation | W | `workspace` (resolved by webhook signature before the tx) | Upsert `ON CONFLICT … WHERE workspace_id = excluded.workspace_id`, then ownership check. |

## Helpers that open the transaction for many callers

Move these first: one change covers many uses.

- `appendEvents` through `Hub.Publish` (`server/internal/live/hub.go:717`). 21 callers. It runs as a
  second write transaction after almost every chat, page and task write.
- The collab hub's write transaction (`server/internal/collab/hub.go`). Used by `initialize`, `rebuild` and
  `persist`. `persist` runs on the tick, on flush, on `FlushWorkspace` and at shutdown.
- `insertTask`, through `createTask` (8 callers) and `ImportTask` (8 callers).
- `updateTask`, 9 callers.
- `ImportComment`, through `createComment` (7 callers) and 2 direct callers.
- `insert_page`, `write_page` (3 callers each), `move_page_expecting`, `delete_page_expecting`.
- `insertRow` (`databases/rows.go`), 4 callers. `UpdateValues`, 3 callers.
- `UploadService.claimBlob` (`server/internal/platform/files/upload.go:950`), reached from every upload, emoji, sticker, mail receipt and avatar
  (12 sites through `prepare`, `PrepareBytes` and `PrepareUnmeteredBytes`).
- `Call.write` (`server/internal/webhooks/routes.go`), 5 handlers.
- `JobStore.Complete`, `Fail` and `Release`: run once after every job (`server/internal/platform/jobs/worker.go`).
  They are A. Moving them to a plain `Transaction()` removes one or two global lock waits per job.
- `JobStore.Claim` (`server/internal/platform/jobs/store.go:128`): every worker on every server polls it, and it stays G. After the W move, it is the main
  remaining global writer. Each claim stops all workspace transactions while it runs.

## Counts

Out of 336 production call sites:

| Class | Sites |
|---|---|
| W | 198 |
| G | 83 |
| A | 52 |
| W or G by scope (mail providers) | 3 |

By area: chat W 43, G 1, A 2. Docs and collab W 24, A 1. Tasks W 47, A 3. Databases W 21, G 1. Mail W 20, G 6,
A 2, split 3. Accounts and auth W 2, G 50, A 15. Imports W 7, G 13, A 8. Jobs and platform W 6, G 4, A 3. Other W 28,
G 8, A 18. A script checked these numbers against the tables and the `rg` list.

## First wave

These W sites carry the most traffic. Each one is safe for the reason given. They are in order of expected gain.

1. **`appendEvents`**. It runs after most user writes. The sequence is `MAX(seq)+1`
   per workspace, and the trim deletes only rows of that workspace.
2. **`sendMessage`**. All rows hang off one conversation that `loadAccess` ties to
   `workspace_id`. It writes only chat tables and per-workspace notifications. The DM block check only reads
   `user_blocks`.
3. **`MarkRead`, `MarkThreadRead`, `UpdateState`**. They change one user's
   member row of one conversation in the workspace, and that workspace's notifications.
4. **`SetReaction`**. The reaction cap is per message. The insert uses `ON CONFLICT`.
5. **Collab `persist`**, with `initialize` . The workspace id is set in `load()`
   before any transaction, and a page never changes workspace. The log and the snapshot are per page. Every
   writer to one page's log holds that page's workspace lock, so the per-page `seq` order stays correct.
6. **`write_page`**. A version-guarded UPDATE, per-page versions, and the per-page collab log.
7. **`updateTask`**. Every row is in the workspace. A project move uses the atomic per-project
   counter. Notifications use `ON CONFLICT`.
8. **`updateManyTasks`**. Board drag and bulk edit. Version-checked updates in one workspace.
9. **`insertTask`**. Trial capacity and positions are per workspace. The number comes from the
   atomic counter trigger, backed by `tasks_project_number`.
10. **`editMessage`, `deleteMessage`**. Counters of one conversation.
11. **`ImportComment`**. Task comment create. Insert and notifications in the workspace.
12. **`AddComment`**. Per-thread writes, notification and audit inserts.
13. **`UpdateValues`**. Cell edits. Value rows and dependents of the workspace.
14. **`insertRow`, `MoveRow`**. Row cap, positions and counters are per database.
15. **`UpdateThreads`**. Mail read, star, label, move. Every row is filtered by workspace
    and membership. User state uses upserts.
16. **`ingest`**. Every received mail. The receipt's workspace is read before the
    transaction, and a trigger keeps it fixed. Unique constraints make retries safe.
17. **`claimBlob`, `finalize_inner`**. Every upload. The quota is per
    workspace. The blob row uses `ON CONFLICT` on a per-workspace key. Read the avatar item in the unsure list first.
18. **`PostAsBot`** and **`Call.write`**.
    Bot and webhook bursts. The workspace comes from the webhook or the route before the transaction.
19. **`moveTasks`** (`server/internal/importpeople/store.go:271`) and the importer list steps (in `asana`, `trello` and `linear`). Few calls, but they hold the lock for a long time. A code
    comment in `importpeople` says that 4,000 tasks in one transaction held every writer for 15 seconds. All rows
    are in `run.workspace_id`. Inserts use `ON CONFLICT`.

## Unsure

Do not move these sites until the question has an answer.

1. **`UseResponseToken`**. The workspace is found inside the transaction through the
   webhook. Two parallel uses can both read `uses_left = 1`. The CHECK then fails one of them with an error, not
   with `None`. Should it look up the workspace from `webhook_id` before the transaction (a webhook never changes
   workspace), or become one `UPDATE … WHERE uses_left > 0 AND expires_at >= $n RETURNING`?
2. **`PrepareClick`**. It also runs `DELETE FROM chat_action_responses WHERE
   expires_at < $n` over all workspaces. The statement is atomic, but two workspaces can now run it at the same
   time. Can the two deletes deadlock on rows in a different order? Should the delete move to a job, or be scoped
   to the webhook?
3. **Avatar blob scope**. For a profile picture, `attachment_blobs.workspace_id`
   holds the user id. Does `WorkspaceTransaction` accept a scope id that is not a workspace? Do all avatar writers
   (`identity`, `replaceBlob`, `unclaim`) use the same key? Until then, the avatar path must keep the
   global lock.
4. **`RecordDnsReport`**. The workspace is found inside the transaction, and
   `MoveDomain` can change it. Is it enough to read the workspace before the transaction and check it again inside
   (retry on a mismatch)?
5. **`FillSearchText`**. It picks a row of any workspace inside the transaction.
   Can the pick move before the transaction, with that row's workspace as the key?
6. **`MailIntake.Accept`**. One transaction writes for every recipient workspace. Should
   `WorkspaceTransaction` take several workspace locks in sorted order, or should the transaction split per
   workspace?
7. **Importer `create` and `start`** (13 sites in `orbitimport`, `obsidian`, `asana`, `trello`, `linear`,
   `notion`). The rule "one active import per user" spans workspaces. A partial unique index on
   `user_id WHERE status IN (active)` would make each of them W. Do we want that index?
8. **`BlockUser`**. It is atomic. If it ever leaves the global lock, a DM send that is
   already running can commit just after the block. Is that acceptable? On the global lock it stays exact.
9. **`deleteInBatches`**. On Postgres the `IN (SELECT … LIMIT)` subquery is not checked
   again after a concurrent update. A parallel chat send or page restore could lose a row. It stays G. Should the
   predicate also go into the outer `WHERE`?
10. **Mail providers**. The class depends on the scope. The call site must
    branch: `WorkspaceTransaction` for `ProviderScopeWorkspace`, `ImmediateTransaction` for the instance scope.
11. **`writeMessage`, `refreshConversation`** (`server/internal/orbitimport/chat.go:501`, `:665`). They are W, but they do not
    take a workspace id today. The caller has `run.workspace_id` and must pass it in.

## Notes for the change

- **`Hub.WriteLock`.** `invitationWriteLock` (`server/internal/workspaces/invitations.go:308`) already takes an in-process lock per
  workspace through `Hub.WriteLock`. Check how it orders against the new database lock, so that a server
  does not wait on its own mutex while it holds the workspace lock in a different order.
- **Read-only sites.** `attachments` `list` and `IsRoot` (`server/internal/identity/store.go:337`) open a write transaction
  but write nothing. They can use the pool, with no lock.
- **Postgres errors.** A W transaction can still fail with a lock timeout (55P03). The 30 second `lock_timeout` in
  the write lock must apply to both advisory locks.

## Status (2026-11-19)

These sites use the new scopes now. All other sites still use `ImmediateTransaction()` (global).

| Scope | Sites |
|---|---|
| Jobs (`JobsTransaction`) | `JobStore.Claim` (`server/internal/platform/jobs/store.go:128`), `complete`, `fail`, `release` (`server/internal/platform/jobs/store.go`) |
| Workspace | `appendEvents`; chat `sendMessage`, `editMessage`, `deleteMessage`, `SetReaction`, `MarkRead`, `MarkThreadRead`, `UpdateState`; collab `persist`, `initialize`; `write_page`; page `AddComment`; `insertTask`, `updateTask`, `updateManyTasks`, `ImportComment`; database `insertRow`, `UpdateValues`, `MoveRow`; mail `UpdateThreads`, `ingest` |

Writers of one page or task collab log now hold that workspace's lock or the global lock. `rebuild`, `unlinkTrashed`, `restore_page_version`, the GitHub sync and the cascade deletes stay global, which is still correct. `ORBIT_WRITE_LOCK=global` turns every scope back into the global lock. The write-lock tests are in `server/internal/platform/db/db_test.go`.
