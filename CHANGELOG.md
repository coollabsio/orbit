# Changelog

`scripts/release.sh` writes the change files of `.changes/` into this file, see [RELEASE.md](RELEASE.md). The release
workflow takes the notes of a GitHub release from the section of its version.

## [Unreleased]

## [v0.6.0] - 2026-12-07

### Security

- Refused inbound mail without exactly one `From` header
  - The SMTP server answers `550 5.7.1` to a message with no `From` header or more than one, as RFC 5322 requires one and DMARC cannot check a message without it

### Added

- MCP tools for custom task field edits, time entry edits, one database view and mail draft files
  - `update_task_field`, `delete_task_field`, `update_time_entry`, `delete_time_entry`, `get_database_view`, `upload_draft_attachment` and `update_draft_attachment` do what the REST API does. `create_comment` takes `parent_id` for a reply, and `create_doc` and `update_doc` take `icon`
- `mentioned_user_ids` on comments created through the REST API and MCP, to notify members
  - Members who cannot see the task are skipped. Write `@Display Name` in the body to show the mention
- `project_id` on task updates and bulk updates in the REST API and MCP, to move a task to another project
  - The status, labels and milestone map as in the web app. The token must be approved for both projects
- Webhook management in the REST API, with the `webhooks:manage` token scope
  - A personal token lists, creates, changes and deletes webhooks, rotates their secrets and retries deliveries while its creator is a workspace owner or admin

### Changed

- Mail that fails SPF goes to `Spam` when the sender domain has no DMARC policy
  - A DMARC pass, for example through an aligned DKIM signature on forwarded mail, still keeps the message in the inbox
- Merged the `Agentic` and `API tokens` workspace settings into one `API & MCP` page
  - The page shows the MCP address, client setup, API tokens and connected apps. `Create token` opens the token form in a dialog

### Fixed

- Mail bounced for a format or policy reason showed "The address does not exist"
  - A bounce says the address is bad only when the server status is 5.1.x or 5.2.1; other refusals say the receiving server refused the message
- Members shown offline for a moment when they closed a tab on a server with several Orbit instances
  - Other servers keep the member online until the offline delay ends
- No error in the mail provider settings when a PostShiba message was over the size limit
  - The provider shows `message over the size limit`, as for the other providers
- Notifications sent for mentions added when an import token edited a task comment
  - Comment edits through a `tasks:import` token notify nobody, as comment creation already did
- Repeated text in chat messages from Slack-style webhooks with an unclosed mark
  - The text before the mark shows once
- Wrong message counts in a channel when an Orbit import was cancelled
  - A cancelled channel keeps the counts of the messages imported so far and is not marked as done

### Maintenance

- Rewrote the server in Go
  - The image keeps the same environment variables, volumes, ports, migrations and backups, so an upgrade needs no manual step, and a rollback to 0.5.1 is an image tag change
  - `RUST_LOG` reads a bare level and directives for Orbit modules, such as `orbit_server=debug`; directives for other modules change nothing

[?12l[?25h
## [v0.5.1] - 2026-12-02

### Changed

- The `Health` dialog on `Admin → Mail → Server` to a `Receive mail on this server` card with setup steps
  - The card lists the steps in order (Mail, SMTP listener, mail hostname, A record, certificate, a workspace domain, a test message, and reverse DNS for direct sending), opens the first step that is not done, and shows what to do or the button that does it. The mail hostname is set in its step

[?12l[?25h
## [v0.5.0] - 2026-12-01

### Added

- Admin alerts for problems on the server, in the sidebar and in `Admin → Alerts`
  - Orbit opens an alert when the mail certificate renewal fails, the certificate expires within 14 days, a DNS record stays at Cloudflare, or a scheduled backup fails. The alert ends by itself when the problem ends, or when an admin dismisses it. For a failed certificate renewal or backup, every instance admin also gets one email when `System email` is set
- Automatic mail certificates through a Cloudflare API token in `Admin → Mail`
  - With the token, Orbit adds the DNS-01 TXT record itself and renews the certificate without port 80, also behind Coolify or Traefik
  - Replacing or removing the token deletes a TXT record that a stopped request left. When Cloudflare refuses, an admin alert names the record to delete by hand
- `Get certificate` button for the mail listener certificate in the `Health` dialog of `Admin → Mail`
  - The button asks Let’s Encrypt for the certificate with the HTTP check, as in the `Certificate` card
- Mail host name setting in `Admin → Mail`, so `ORBIT_MAIL_HOSTNAME` is optional
  - Every server takes a saved name within a minute. When `ORBIT_MAIL_HOSTNAME` is set, it wins and the field is read only. Until a name is set, the listener greets with the host of the public origin, and `Health` shows the missing name
  - After the name changes, the daily renewal replaces the certificate for the old name
- Task status on `Activity` notifications
  - Each task notification shows the current status of its task, and the notification of a done, cancelled or duplicate task reads muted
- Update notifications for the admins of self-hosted servers
  - When a newer Orbit release is out, the sidebar shows `Update to vX.Y.Z`, which opens its GitHub release
  - The server reads the latest version from `https://cdn.coollabs.io/orbit/version.json` at most once a day
  - `ORBIT_UPDATE_CHECK=false` turns the check off, Orbit Cloud never checks
- Warning in `Admin → Mail` when mail clients connect from 127.0.0.1 without a PROXY header
  - In production, a loopback client address means a proxy on the same host hides the sender, so SPF checks the wrong address. The health card says how to fix it

### Changed

- Admin mail settings in one `Mail` section: `Server`, `Providers` and `System email`
  - Workspace mail settings mark the providers of the server as `Shared by server`
- `Settings → Mail → Sending` shows no send limits when all domains of the workspace send through their own relay or email API
- Unknown addresses in the web app show a `Page not found` page instead of opening Tasks
  - The page names the address and links to Home

### Fixed

- `Health` dialog of `Admin → Mail` recommending a Docker setting that breaks IPv6 for all containers
  - The dialog recommends IPv6 on the Docker network or `network_mode: host` instead of `"userland-proxy": false`
- Refused requests (`HTTPS required`) and a failed container health check when `ORBIT_BIND` is `::`
  - Orbit reads an IPv4 client of an IPv6 listener (`::ffff:172.18.0.3`) as its IPv4 address, so `ORBIT_TRUSTED_PROXIES` matches it. The same applies to the addresses in `X-Forwarded-For` and to proxies listed as `::ffff:a.b.c.d`
  - The health probes `/health/live` and `/health/ready` answer without HTTPS, so the check works whatever `ORBIT_TRUSTED_PROXIES` lists
- Mailbox settings button in the `Mail` sidebar moved down when clicked and did not open the settings
- Project settings stayed locked for a member who had just created the project [#183](https://github.com/coollabsio/orbit/issues/183)
  - Creating a project reloads your permissions, so you can manage the new project at once

### Maintenance

- Removed the `ORBIT_BUILD_REVISION` build argument of the container image
  - The web build names its revision with a hash of its files, so an image build reuses its cached layers when only the docs or the mobile app change, and open tabs offer a reload only when the web app changed

[?12l[?25h
