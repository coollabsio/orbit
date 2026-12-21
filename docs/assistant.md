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

A mail send shows the draft as it is now (from, to, subject and the start of the text), read again when the approval
shows, and **Approve** waits until that read is done. When the draft changes after the member was asked, the approved
send is not made: the assistant gets an error and asks again on the new draft.

When the assistant needs a choice it cannot make (which project, which assignee), it asks with a small form that uses
Orbit's own pickers. The run waits until the member answers.

Every change shows in the task's activity as made by the member "via Orbit assistant".

A change receipt (a task or doc the assistant created or updated, a comment it wrote, a memory) has **Undo**. Undo
trashes the task or doc the assistant created, deletes the comment it wrote for good, or puts back the fields it
changed. It works once, and only while the item is as the assistant left it: after someone else changes it, Orbit
refuses and asks you to undo it by hand.

## Memory

The assistant can remember lasting facts about a member ("I lead the mobile team", "answer in German") and uses them
in every later conversation of that member in the workspace. It remembers when the member asks, or when a fact will
clearly matter again; each memory shows as a change receipt with **Undo**. A member keeps at most 50 memories.

Each member sees and manages their own memories in **Account → Assistant**: add, edit, delete, **Clear all**, or switch
off **Use memory**. With memory off, the assistant neither reads nor saves memories. No one else, workspace admins
included, sees a member's memories. Memories go to the model provider with each message, like the rest of the
conversation.

## Files

Members attach up to 5 files to one message: paste them, drop them on the composer or use the paperclip on the web,
and pick a photo, take one or choose a document on mobile. The assistant reads:

- **Images** (PNG, JPEG, GIF, WebP) up to 5 MB when the model sees images. **Test connection** shows whether it
  does. With a model that does not, or a larger image, the assistant is told an image was attached and says it cannot
  see it.
- **PDFs**: the file itself when the model reads PDFs, else the text Orbit extracts from it.
- **Text, Markdown and CSV** files, as text (UTF-8).

A file's text is cut after 100 KB. Files share the room of each request with the conversation: the newest files go to
the model first, and the text of older ones is left out when they do not fit (the assistant says so). **Admin → AI →
Limits → Largest file (MB)** sets the largest file (10 MB by default, at most 25 MB), and files count toward the
workspace's storage. Only the member who attached a file can open it. The assistant can attach a file of the
conversation to a task (`attach_file`), like any other change with a receipt. A file that was uploaded but never sent
is deleted after a day; a sent file stays with its conversation.

## Limits

**Admin → AI → Limits → Steps per answer** sets the most model calls one answer may make (1 to 100, 25 by default).
An answer that reaches it stops and says so. A member can stop a running answer at any time.

**Messages per member each month** and **Messages per workspace each month** (in the same card) limit how many
messages members may send on the instance model in a calendar month (UTC). Empty means no limit. A workspace that uses
its own model and key has no limit. When a limit is reached, the assistant says whose limit it is and when it resets,
and sends nothing to the model; the panel warns from 80 %. The **Workspaces** card of **Admin → AI** lists each
workspace's messages this month, the busiest first, and sets another limit for one workspace with **Set limit**. A
workspace's **Settings → AI assistant** shows **Usage this month**: the messages and tokens of each member, on either
model.

A tool result over 200 KB is not given to the model: it gets an error that asks for less (a filter, a smaller limit or
the next page), so one result cannot crowd out the conversation.

A run keeps going on the server when the page is closed or reloaded; the conversation picks it up again when it opens.
With several servers on one Postgres database, a run's live answer reaches members on every server, and Stop on any
server stops it at once.

A deleted conversation goes to the trash, and Orbit deletes it for good, with its messages, after 30 days. The usage
it counted stays, and so do its runs in the workspace's and the member's limits for the month. When a member leaves a
workspace or deletes their account, their conversations are hidden at once and deleted for good in the next hourly
cleanup.

## Charts

Asked a question about task counts ("open tasks per assignee", "tasks done each week"), the assistant counts them with
`aggregate_tasks` and answers with a bar, line, area or donut chart, with a table of the same numbers under it. MCP
clients get the same counts from the `aggregate_tasks` tool.

## In chat

Members ask the assistant in chat by mentioning **@Orbit** in a channel, a thread or a direct message, or by writing
to Orbit itself: **New message → Orbit** opens a direct message with Orbit that only the member sees. Orbit answers
with the access of the member who asked, never more, and its message shows who asked.

- A mention in a channel is answered in the thread of that message, and a mention in a thread in that thread. Each
  member's questions in one thread are one assistant conversation, so a follow-up mention continues it. Orbit reads the
  thread and up to 30 channel messages before it as context.
- While Orbit works on an answer, the member who asked sees **Orbit is answering…** above the composer, and everyone
  in the conversation sees **Orbit is typing** above the composer, on the web and in the mobile app.
- Each answer has **Open in assistant** for the member who asked, which opens the conversation in the assistant panel
  (or the assistant screen on mobile) to go on there.
- In a channel or thread, anyone there wrote the messages Orbit reads, so every change Orbit makes waits for the
  approval of the member who asked, and their memories and automations are left out. In the direct message with Orbit, as in the
  panel, only deletes and sent mail wait. Approvals show as a card above the composer, to the member who asked only,
  with the exact changes: **Approve** (or **Approve all**) and **Deny**. When the assistant asks a question, the card
  offers **Continue in assistant**.
- Before an answer goes into a channel, Orbit checks what it used: tasks of projects, docs and chat conversations
  every member of that channel can open are shared; anything else (mail, private projects, attached files) holds the
  answer. Only the member who asked sees a held answer, with **Post in thread** and **Keep private** (which sends it
  to their direct message with Orbit). Answers in the direct message with Orbit are never held.
- Short notices go only to the member who asked: the assistant is off, there is no model yet, the member reached a
  limit, or the answer failed. Charts and other views are not drawn in chat; the answer points to the assistant.

## Automations

An automation is an instruction the assistant runs for a member on a schedule, as that member, with their access
("every Monday at 9, summarize what I finished last week"). Members make one by asking the assistant for something
recurring, or in **Account → Assistant → Automations** on the web and on mobile, where they also pause, edit, delete
and **Run now** their automations and open their **Past runs**. A member keeps at most 20 automations in a
workspace, and no one else sees them.

- **Schedule:** every hour, every day, weekdays, chosen weekdays, a day of the month, or a five-field cron. It runs at
  most hourly (the cron's minute is one number) and reads the times in the automation's time zone, which is the
  member's own by default. A time that a clock change skips runs when the clock resumes (2:30 on the spring-forward
  night runs at 3:00). When a cron sets both the day of the month and the day of the week, it runs on the days that
  match either, as cron does.
- **Each run** is a new assistant conversation, named after the automation and the date, and counts toward the
  member's messages. Deletes and sent mail wait for the member's approval, as in the panel.
- **Inbox:** the member gets a notice, and a push on the Mentions switch of their notification settings, when a run
  answers without changing anything, waits for an approval, asks a question, or is turned off. A run that made changes
  shows them in its conversation and sends no notice. The notice opens the run in the assistant.
- **Failures:** after three failed runs in a row the automation turns itself off and says so in the inbox. Turning it
  on again starts the count over. A run is skipped, not failed, while the assistant is off or has no model.
- Every server checks for due automations each minute, and a run starts once even with several servers.
