# Orbit assistant

The assistant works across tasks, docs and mail from plain language. It runs inside the Orbit server with the same
tools as the [MCP endpoint](mcp.md), and it acts as the member who asks: it can do what that member can do, and
nothing more. You bring the model: Orbit does not include one.

Members open it with the sparkle button in the sidebar (web) or the top bar (mobile), or with **⌘J** / **Ctrl+J** on
the web. The button shows only when a model is set up and the assistant is on for the workspace.

## Choose a model

The assistant needs a model that calls tools. Orbit supports three providers:

| Provider            | Model example       | Base URL                                                  | Key                  |
| ------------------- | ------------------- | --------------------------------------------------------- | -------------------- |
| Anthropic           | `claude-sonnet-5-5` | not needed                                                | required             |
| OpenAI              | a model ID          | not needed                                                | required             |
| OpenAI-compatible   | `llama3.1`, `qwen3` | required, for example `http://localhost:11434/v1`         | optional             |

There are two places to set a model:

- **Admin → AI** (installation admins): the instance model. Every workspace uses it unless the workspace sets its
  own. This is the usual setup on a self-hosted server.
- **Settings → AI assistant** (workspace owners and admins): turn the assistant on or off for the workspace, and
  optionally bring the workspace's own provider and key (switch off **Use the instance model**).

**Test connection** sends one small tool-calling request with the form as it is. Orbit refuses to save a model that
does not call tools. A passed test also says whether the model reads images and PDFs.

A workspace's own model must be an `https` server on the public internet. Orbit refuses a local or private address
there, and checks the address again on every connection, so a workspace admin cannot make the server call its own
network. Set a local server (Ollama, LM Studio, vLLM on your network) as the instance model instead.

### Ollama

1. Run Ollama where the Orbit server can reach it, and pull a model that calls tools, for example
   `ollama pull qwen3`.
2. In **Admin → AI**, choose **OpenAI-compatible**, enter the model name (`qwen3`) and the base URL
   (`http://localhost:11434/v1`, or the host Ollama runs on). Leave the key empty.
3. Select **Test connection**, then **Save model**.

In Docker, `localhost` is the Orbit container: use the host's address or the Ollama service's name instead.

## Keys and privacy

- API keys are encrypted with `ORBIT_APP_KEY` before they are saved. Orbit never sends a saved key to a browser or the
  app again: the form shows only its last four characters. Saving a key without `ORBIT_APP_KEY` fails.
- A saved key goes only to the provider and base URL it was saved with. When you change either, enter the key again
  (or remove it for a server that needs none).
- The provider receives the member's messages, the page the member has open (its path, and the task, doc or mail
  thread it shows), and the results of the tools the assistant calls, which can include task, doc and mail content.
  Choose a provider your workspace may send this data to.
- Orbit keeps the conversations in its own database. Each member sees only their own conversations.

## Approvals

The assistant runs reads at once, and ordinary changes (create or update a task, write a doc) with a receipt in the
conversation. A destructive call (a delete) or a call that leaves Orbit (send mail) waits for the member: the
conversation shows what it will do, with its arguments, and **Approve** or **Deny**. Nothing the model writes changes
these rules.

When the assistant needs a choice it cannot make (which project, which assignee), it asks with a small form that uses
Orbit's own pickers. The run waits until the member answers.

Every change shows in the task's activity as made by the member "via Orbit assistant".

## Limits

**Admin → AI → Limits → Steps per answer** sets the most model calls one answer may make (1 to 100, 25 by default).
An answer that reaches it stops and says so. A member can stop a running answer at any time.

A tool result over 200 KB is not given to the model: it gets an error that asks for less (a filter, a smaller limit or
the next page), so one result cannot crowd out the conversation.

A run keeps going on the server when the page is closed or reloaded; the conversation picks it up again when it opens.
With several servers on one Postgres database, a run's live answer reaches members on every server, and Stop on any
server stops it at once.

A deleted conversation goes to the trash, and Orbit deletes it for good, with its messages, after 30 days. The usage
it counted stays.

## Not in this version yet

- Memory across conversations and file uploads.
- Charts, and run quotas with a usage meter.
- Undo on a change receipt.
- The assistant in chat channels and direct messages.
- Scheduled and background runs.
