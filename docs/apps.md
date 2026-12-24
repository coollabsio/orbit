# Agents & integrations

Use an **agent** when people need to assign work to a named worker, mention it or send it
a direct message. Use an **integration** when an external service needs to report an event
or sync tasks. Existing service accounts appear as integrations. Their IDs, tokens, permissions
and task history stay the same. No migration is required.

## Set up an agent

1. Open **Settings → Integrations → Agents** on web or mobile. Select **New agent**.
   Enter a name, title and bio. Use **… → Edit** to add a picture or change the profile.
   You need the `members.manage` permission to manage profiles.
2. Add the agent to each private project and channel it needs. An agent has no interactive
   sign-in and uses no paid seat. You can assign a task to it and open its profile from the task.
3. As a workspace owner or administrator, select **… → Create token** beside the agent.
   Select the projects, permissions and expiry. Copy the token when Orbit shows it.
   Store it in the external worker's secret store.
4. Call `GET /api/public/v1/me` with that token. Check that `user.id` matches the agent and
   that the workspace is correct. See [API authentication](public-api.md#authentication).
5. To start work on assignment, [connect a worker](#receive-work-as-an-agent).
   Creating the profile alone does not run code.

For example, a worker that reads tasks and posts comments needs `tasks:write`, which includes
task reads. Add `docs:read` to read documentation or `chat:write` to reply in chat over REST.
A project selection limits task access. Selecting all projects does not give the agent access
to private projects it cannot open. Orbit attributes the agent's work and notifications to
its own identity.

## Rotate a token or remove an agent

To rotate a token, create a replacement, update the worker and check its identity with
`GET /api/public/v1/me`. Open **Settings → Integrations → Tokens** and select **Revoke**
beside the old token. It stops working immediately. Other tokens remain active.

To remove the agent, open **Settings → Integrations → Agents** and select **… → Remove**.
Orbit clears its task assignments and revokes all its tokens. Check any incoming webhooks
that assign work to it and update the worker configuration. Creating an agent with the same
name gives it a new ID. It does not inherit the previous agent's private access or DMs.

The audit log retains the original actor. On the web, earlier chat messages can show
**Unknown**, mentions can show **@unknown**, and task comments can show **Someone**
after removal. To stop API access while keeping the profile, revoke all its tokens instead.

## Connect an integration

Owners and administrators can create integrations and configure webhooks.
In an integration's **Manage** panel, you can select a default agent for new webhooks.
This does not change existing webhooks, transfer tokens or grant the agent permissions.

An integration can receive events without an API token. Revoking the last integration
token stops token access. To stop incoming events, pause or revoke the incoming webhook
separately. The built-in GitHub integration keeps its existing lifecycle.

## Send an Owlee issue to Orbit

1. In **Settings → Integrations → Agents**, select **New integration** and name it Owlee.
   Select **… → Manage → Add incoming webhook**.
2. Select **Owlee**, **Review in chat**, a channel you manage and belong to, and a project status.
   Select an assignee if needed. Everyone in the channel can see the title and source link.
3. Select **Create webhook**. Copy the endpoint and the one-time signing secret. Use the public
   HTTPS address of your Orbit instance. The server needs `ORBIT_APP_KEY`.
4. In Owlee, configure a webhook notification channel with this URL and secret. Select the error
   alerts you want to send. Owlee signs the exact JSON request bytes.
5. On a new issue, open the selected channel. Choose **Create ticket** or **Ignore**.
   Orbit records the person who selects **Create ticket** as the task creator. The task
   links to the source. Open it with **View task**. Orbit checks channel membership and project
   access and saves the decision, task and changed message in one transaction.

**Notify only** posts a message. **Create a task automatically** creates a task under the
integration identity. Choose **No channel** to create tasks without chat. Only the creator
can manage a task-only webhook. Select a channel to also post a notification. Use this mode only for trusted sources. The webhook stops accepting events
if its creator loses management access or channel membership. Pause stops delivery and decisions
until resumed. Rotate invalidates the old signing secret immediately. Revoke is permanent.

## Connect a custom source

POST a JSON object of at most 65,536 bytes to the generated `/api/v1/hooks/apps/{hook_id}` URL.
Choose **Custom** and one authentication method. Orbit shows the secret once.

- **HMAC-SHA256 signature** accepts `X-Orbit-Signature` or `X-Owlee-Signature`. Send `sha256=` followed by the lowercase hex HMAC-SHA256 of the raw request body with the secret as the key.
- **Bearer token** accepts `Authorization: Bearer <secret>`.
- **Secret in a custom header** accepts the exact secret in the configured header, for example `X-Alert-Token`. Use an `X-` name with letters, digits and hyphens. Orbit reserves `X-Forwarded-*`, `X-Request-ID`, `X-Real-IP`, `X-Correlation-ID` and `X-Orbit-Contract`.

Use HTTPS and keep credentials out of URLs. Each endpoint accepts only the method you select.

The Owlee template accepts `issue.new` and `issue.regressed`.

```json
{
  "event": "issue.new",
  "issue": {
    "id": "abc123",
    "title": "Image failed to load",
    "url": "https://example.com/errors/abc123"
  }
}
```

The following example assumes the endpoint is in `ORBIT_HOOK_URL` and the secret is in
`ORBIT_HOOK_SECRET`. Keep both out of logs. Run it against a test channel.

```sh
body='{"event":"issue.new","issue":{"id":"demo-1","title":"Image failed to load"}}'
signature=$(printf %s "$body" | python3 -c 'import hmac,os,sys; print(hmac.digest(os.environ["ORBIT_HOOK_SECRET"].encode(),sys.stdin.buffer.read(),"sha256").hex())')
curl --fail-with-body -H 'Content-Type: application/json' -H "X-Orbit-Signature: sha256=$signature" --data-binary "$body" "$ORBIT_HOOK_URL"
```

For a new webhook, select a destination and **Capture sample first**. Send an authenticated
test event. Orbit saves only field names, skips the action and pauses delivery. Select
**Refresh activity**, then **Edit mapping**. Save the mapping and select **Resume**.
On an active endpoint, **Capture next event** skips one distinct delivery, then continues.

- Enter a title path such as `issue.title` or a template such as `[{{level}}] {{issue.title}}`.
  A task description can include text and field names such as `Reported by {{source}}`.
  The preview shows placeholders. The server never executes expressions.
- Enter a source URL path if available. Use a numeric index for arrays, such as `alerts.0.url`.
- Set **Filter field** to a path such as `data.severity`. Enter comma-separated exact values
  such as `warning,error`. Empty values allow all events. The default field is `event`.
- Leave **Group by field** blank for one item per distinct body. Use a stable ID such
  as `issue.id` to combine occurrences. The Sentry and Grafana presets supply example paths.
  The sender must support a listed authentication method or use an adapter.

Orbit identifies a retry by its exact body and identifies an issue by its external ID within
the webhook. Repeated deliveries have no effect. A different body for the same issue increments
its count and updates its message. Ignored issues stay ignored. A regression keeps the task link
so a person can reopen it. Include a stable event timestamp or delivery ID in each original payload
when distinct occurrences have the same content. Keep those bytes unchanged on retry.

## Receive work as an agent

Under **Settings → Integrations → Webhooks**, select **Add webhook**. Choose the agent in **Send events for**.
Select triggers and one or more accessible projects. The project list limits task events only.
Chat signals apply to conversations the agent belongs to. Store the one-time signing secret in
the external service. Create an agent API token separately and grant only the needed scopes.

| Event | When it is sent |
| --- | --- |
| `agent.assigned` | Someone assigns a new or existing task to the agent |
| `agent.unassigned` | Someone removes that assignment |
| `agent.comment` | Someone comments on an assigned task |
| `agent.mentioned` | A new task comment mentions the agent |
| `agent.chat_mention` | A new channel message mentions the agent |
| `agent.dm` | A new message arrives in a direct conversation with the agent |

One comment that matches both selected triggers sends one mention. The agent's own actions do
not trigger its subscription. Events contain IDs only. Use `data.agent_id`, `data.task_id` or
`data.conversation_id`. The `resource.id` identifies the task, comment or message.

### Receiver contract for Jean or another worker

1. Verify the [signature and timestamp](webhooks.md#request) over the untouched body. Match the
   workspace and agent IDs against local configuration. Reject unknown event types.
2. Store the event in a durable queue with a unique key on subscription and `webhook-id`.
   Return a 2xx response after the queue commits. Return 2xx for duplicates. Failed deliveries
   use the existing retry schedule. See **Outgoing webhooks → Deliveries** for results.
3. For an assignment, use the agent token with `tasks:read` to fetch
   `GET /api/public/v1/workspaces/{workspace_id}/tasks/{task_id}`. Stop if the task is no longer
   assigned to this agent, has closed or is inaccessible. Deliveries can arrive out of order.
4. Use a configured project-to-repository mapping. Treat titles, links and comments as untrusted
   data. Never use payload text as a command, repository path or permission to publish code.
   Pass the task to the configured Jean workflow and keep human approval for sensitive actions.
5. Report results with `tasks:write` and
   `POST /api/public/v1/workspaces/{workspace_id}/tasks/{task_id}/comments`. Send a JSON
   `body` string and an `Idempotency-Key` derived from the event ID and action. Reuse it for retries.

The receiver runs outside Orbit. Creating an agent alone does not start Jean. See the
[public API](public-api.md) for scopes and [chat webhooks](chat-webhooks.md) for channel bots.
