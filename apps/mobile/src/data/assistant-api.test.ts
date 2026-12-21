import { expect, test } from 'bun:test'
import { CONTRACT_ID } from '@orbit/api/generated/contract'
import type { UIMessage } from 'ai'

import { addMemory, automationRuns, automations, createAutomation, deleteAutomation, runAutomation, updateAutomation, answerApprovals, assistantFileUrl, chatPrompts, replyHeld, assistantPaths, assistantTransport, clearMemories, connectedText, deleteMemory, editMemory, memories, memorySource, modelBody, assistantFrom, pageContext, problemMessage, savedOverride, refreshAfterUndo, savePreferences, saveWorkspaceLimit, uploadAssistantFile, usage, workspaceLimits } from './assistant-api'
import { sessionHeaders } from './accounts'

type Call = { url: string; method: string; headers: Headers; body: unknown }

/** A fetch that records each request and answers with an empty event stream. */
function recorder() {
  const calls: Call[] = []
  const fetch = async (input: RequestInfo | URL, init?: RequestInit) => {
    calls.push({ url: String(input), method: init?.method ?? 'GET', headers: new Headers(init?.headers), body: init?.body ? JSON.parse(String(init.body)) : undefined })
    return new Response('data: [DONE]\n\n', { status: 200, headers: { 'Content-Type': 'text/event-stream' } })
  }
  return { calls, fetch: fetch as typeof globalThis.fetch }
}

const message: UIMessage = { id: 'm2', role: 'user', parts: [{ type: 'text', text: 'Close ENG-12' }] }

test('the paths of a conversation are under the workspace, encoded', () => {
  expect(assistantPaths('https://orbit.example.com', 'w/1', 'c 1')).toEqual({
    messages: 'https://orbit.example.com/api/v1/workspaces/w%2F1/assistant/conversations/c%201/messages',
    stream: 'https://orbit.example.com/api/v1/workspaces/w%2F1/assistant/conversations/c%201/stream',
  })
})

test('a send posts only the last message with the context, signed with the session headers and the contract', async () => {
  const { calls, fetch } = recorder()
  let token = 'first'
  const access = { clientId: 'access-id', clientSecret: 'access-secret' }
  const transport = assistantTransport({ server: 'https://orbit.example.com', headers: () => sessionHeaders({ token, access }), workspaceId: 'w1', conversationId: 'c1', context: () => ({ route: '/tasks/t1', entity: { type: 'task', id: 't1' } }), fetch })
  token = 'second'
  await transport.sendMessages({ trigger: 'submit-message', chatId: 'c1', messageId: undefined, messages: [{ id: 'm1', role: 'user', parts: [] }, message], abortSignal: undefined })
  expect(calls).toHaveLength(1)
  expect(calls[0].url).toBe('https://orbit.example.com/api/v1/workspaces/w1/assistant/conversations/c1/messages')
  expect(calls[0].method).toBe('POST')
  // the token is read when the request goes, so a refreshed session is used
  expect(calls[0].headers.get('Authorization')).toBe('Bearer second')
  // a server behind Cloudflare Access gets the account's service token too
  expect(calls[0].headers.get('CF-Access-Client-Id')).toBe('access-id')
  expect(calls[0].headers.get('CF-Access-Client-Secret')).toBe('access-secret')
  expect(calls[0].headers.get('X-Orbit-Contract')).toBe(CONTRACT_ID)
  expect(calls[0].body).toEqual({ message, context: { route: '/tasks/t1', entity: { type: 'task', id: 't1' } } })
})

test('a reconnect asks for the run stream with the same headers', async () => {
  const { calls, fetch } = recorder()
  const transport = assistantTransport({ server: 'https://orbit.example.com', headers: () => sessionHeaders({ token: 'tok' }), workspaceId: 'w1', conversationId: 'c1', context: () => ({ route: '/' }), fetch })
  await transport.reconnectToStream({ chatId: 'c1' })
  expect(calls[0].url).toBe('https://orbit.example.com/api/v1/workspaces/w1/assistant/conversations/c1/stream')
  expect(calls[0].method).toBe('GET')
  expect(calls[0].headers.get('Authorization')).toBe('Bearer tok')
})

test('the page context names the open task, doc or mail thread', () => {
  expect(pageContext('/tasks/t1')).toEqual({ route: '/tasks/t1', entity: { type: 'task', id: 't1' } })
  expect(pageContext('/docs/d1')).toEqual({ route: '/docs/d1', entity: { type: 'doc', id: 'd1' } })
  expect(pageContext('/mail/th1')).toEqual({ route: '/mail/th1', entity: { type: 'mail_thread', id: 'th1' } })
  expect(pageContext('/tasks')).toEqual({ route: '/tasks', entity: null })
  expect(pageContext('/tasks/views')).toEqual({ route: '/tasks/views', entity: null })
  // a project's tasks and a saved view are what the list shows
  expect(pageContext('/tasks?project=p1')).toEqual({ route: '/tasks?project=p1', entity: { type: 'project', id: 'p1' } })
  expect(pageContext('/tasks/view/v1')).toEqual({ route: '/tasks/view/v1', entity: { type: 'view', id: 'v1' } })
  expect(pageContext('/tasks?view=mine')).toEqual({ route: '/tasks?view=mine', entity: null })
})

test('the screen the assistant opens from keeps the list it shows', () => {
  expect(assistantFrom('/tasks', { project: 'p1', view: 'mine', id: 'x' })).toBe('/tasks?project=p1&view=mine')
  expect(assistantFrom('/tasks/t1', { id: 't1' })).toBe('/tasks/t1')
  expect(assistantFrom('/tasks', { project: ['a', 'b'] })).toBe('/tasks')
})

test('a refused send shows the server words, else a plain message', () => {
  expect(problemMessage(new Error(JSON.stringify({ title: 'Conflict', detail: 'A run is still going.' })))).toBe('A run is still going.')
  expect(problemMessage(new Error('The stream ended'))).toBe('The stream ended')
  expect(problemMessage(undefined)).toBeNull()
})

test('an empty key field keeps the saved key: the body leaves it out', () => {
  expect(modelBody({ provider: 'anthropic', base_url: 'ignored', model: ' claude-sonnet-5-5 ', api_key: '' })).toEqual({ provider: 'anthropic', base_url: '', model: 'claude-sonnet-5-5' })
  expect(modelBody({ provider: 'openai_compatible', base_url: ' http://localhost:11434/v1 ', model: 'llama3.1', api_key: 'sk' })).toEqual({ provider: 'openai_compatible', base_url: 'http://localhost:11434/v1', model: 'llama3.1', api_key: 'sk' })
})

test('a passed test names what the model reads', () => {
  expect(connectedText({ tools: true, images: false, pdfs: false })).toBe('Connected — tools supported')
  expect(connectedText({ tools: true, images: true, pdfs: true })).toBe('Connected — tools supported, reads images and PDFs')
})

test('a workspace on the instance model sends no override; one with its own model sends it back without the key', () => {
  const base = { base_url: '', capabilities: { tools: true, images: false, pdfs: false }, enabled: true, has_key: true, instance_configured: true, key_hint: '…wxyz', model: 'm', provider: 'openai' }
  expect(savedOverride({ ...base, use_instance: true })).toBeNull()
  expect(savedOverride({ ...base, use_instance: false })).toEqual({ provider: 'openai', base_url: '', model: 'm' })
})

test('a continuation posts only the answered calls of the assistant message', async () => {
  const { calls, fetch } = recorder()
  const transport = assistantTransport({ server: 'https://orbit.example.com', headers: () => sessionHeaders({ token: 'tok' }), workspaceId: 'w1', conversationId: 'c1', context: () => ({ route: '/' }), fetch })
  const answered = { type: 'dynamic-tool', toolName: 'delete_task', toolCallId: 'c2', state: 'approval-responded', input: { task_id: 't1' }, approval: { id: 'ap1', approved: true } }
  const assistant = {
    id: 'a1',
    role: 'assistant',
    parts: [{ type: 'text', text: 'x'.repeat(100_000), state: 'done' }, { ...answered, toolMetadata: { renders: '' } }],
  } as unknown as UIMessage
  await transport.sendMessages({ trigger: 'submit-message', chatId: 'c1', messageId: undefined, messages: [message, assistant], abortSignal: undefined })
  expect(calls[0].body).toEqual({ message: { id: 'a1', role: 'assistant', parts: [answered] }, context: { route: '/' } })
})

test('memory calls go to the member\'s own memories and switches in the workspace', async () => {
  const seen: string[] = []
  const { createOrbitClient } = await import('@orbit/api/client')
  const client = createOrbitClient({
    baseUrl: 'https://orbit.test',
    token: () => 'session-token',
    fetch: async (request: Request) => {
      const body = request.method === 'GET' || request.method === 'DELETE' ? '' : ` ${await request.text()}`
      seen.push(`${request.method} ${new URL(request.url).pathname.replace('/api/v1/workspaces/w1/assistant', '')}${body}`)
      if (request.method === 'DELETE') return new Response(null, { status: 204 })
      if (new URL(request.url).pathname.endsWith('/preferences')) return Response.json({ memory_enabled: false })
      if (request.method === 'GET') return Response.json({ memories: [], limit: 50 })
      return Response.json({ id: 'm1', content: 'Works in Berlin', source: 'user', conversation_id: null, created_at: 1, updated_at: 1, version: 1 })
    },
  })
  expect(await memories(client, 'w1')).toEqual({ memories: [], limit: 50 })
  await addMemory(client, 'w1', 'Works in Berlin')
  await editMemory(client, 'w1', 'm1', 'Works in Lisbon')
  await deleteMemory(client, 'w1', 'm1')
  await clearMemories(client, 'w1')
  expect(await savePreferences(client, 'w1', { memory_enabled: false })).toEqual({ memory_enabled: false })
  expect(seen).toEqual([
    'GET /memories',
    'POST /memories {"content":"Works in Berlin"}',
    'PATCH /memories/m1 {"content":"Works in Lisbon"}',
    'DELETE /memories/m1',
    'DELETE /memories',
    'PUT /preferences {"memory_enabled":false}',
  ])
})

test('a memory says who saved it', () => {
  const at = Date.UTC(2026, 11, 18)
  expect(memorySource({ id: 'm1', content: 'x', source: 'assistant', conversation_id: null, created_at: at, updated_at: at, version: at })).toBe('Saved by the assistant')
  expect(memorySource({ id: 'm1', content: 'x', source: 'user', conversation_id: null, created_at: at, updated_at: at, version: at })).toBe('Written by you')
})

test('usage and an installation admin\'s workspace limit use their own routes', async () => {
  const seen: string[] = []
  const { createOrbitClient } = await import('@orbit/api/client')
  const client = createOrbitClient({
    baseUrl: 'https://orbit.test',
    token: () => 'session-token',
    fetch: async (request: Request) => {
      const body = request.method === 'GET' ? '' : ` ${await request.text()}`
      seen.push(`${request.method} ${new URL(request.url).pathname}${body}`)
      return request.method === 'GET' ? Response.json({ runs: 0, members: [] }) : Response.json({ runs_per_month_override: null })
    },
  })
  await usage(client, 'w1')
  await saveWorkspaceLimit(client, 'w1', null)
  await workspaceLimits(client)
  expect(seen).toEqual([
    'GET /api/v1/workspaces/w1/assistant/usage',
    'PUT /api/v1/admin/assistant/workspaces/w1 {"runs_per_month_override":null}',
    'GET /api/v1/admin/assistant/workspaces',
  ])
})

test('a file uploads as one multipart part with the session token, and its url is read with the server', async () => {
  const { createOrbitClient } = await import('@orbit/api/client')
  const sent: { url: string; auth: string | null; form: FormData | null }[] = []
  const stored = { id: 'f1', name: 'a.png', media_type: 'image/png', size: 3, url: '/api/v1/workspaces/w1/assistant/files/f1' }
  const client = createOrbitClient({
    baseUrl: 'https://orbit.test',
    token: () => 'secret',
    fetch: async (request) => {
      sent.push({ url: request.url, auth: request.headers.get('authorization'), form: await request.formData() })
      return Response.json(stored, { status: 201 })
    },
  })
  expect(await uploadAssistantFile(client, 'w1', new File(['png'], 'a.png', { type: 'image/png' }))).toEqual(stored)
  expect(sent[0]!.url).toBe('https://orbit.test/api/v1/workspaces/w1/assistant/files')
  expect(sent[0]!.auth).toBe('Bearer secret')
  const part = sent[0]!.form!.get('file') as File
  expect([part.name, await part.text()]).toEqual(['a.png', 'png'])
  expect(assistantFileUrl('https://orbit.test/', stored.url)).toBe('https://orbit.test/api/v1/workspaces/w1/assistant/files/f1')
})

test('a refused upload throws the server words', async () => {
  const { createOrbitClient } = await import('@orbit/api/client')
  const client = createOrbitClient({
    baseUrl: 'https://orbit.test',
    token: () => 'secret',
    fetch: async () =>
      Response.json({ type: 'about:blank', title: 'The assistant cannot read this file', status: 415, code: 'assistant_file_type', detail: 'Attach an image, a PDF or a text file.', instance: '/x', request_id: 'r1' }, { status: 415, headers: { 'content-type': 'application/problem+json' } }),
  })
  await expect(uploadAssistantFile(client, 'w1', new File(['x'], 'a.zip'))).rejects.toThrow('Attach an image, a PDF or a text file.')
})

// After an undo the stored conversation (its receipt now says Undone) and the task or doc it changed are stale.
test('an undo refreshes every query of the workspace, and only of it', async () => {
  const { QueryClient } = await import('@tanstack/react-query')
  const client = new QueryClient()
  const conversation = ['assistant', 'w1', 'conversation', 'c1']
  const task = ['task', 'w1', 'task-1']
  const elsewhere = ['task', 'w2', 'task-9']
  for (const key of [conversation, task, elsewhere]) client.setQueryData(key, {})
  await refreshAfterUndo(client, 'w1')
  expect(client.getQueryState(conversation)?.isInvalidated).toBe(true)
  expect(client.getQueryState(task)?.isInvalidated).toBe(true)
  expect(client.getQueryState(elsewhere)?.isInvalidated).toBe(false)
})

test('chat prompts, approvals and held answers use their own routes', async () => {
  const seen: string[] = []
  const { createOrbitClient } = await import('@orbit/api/client')
  const client = createOrbitClient({
    baseUrl: 'https://orbit.test',
    token: () => 'session-token',
    fetch: async (request: Request) => {
      const url = new URL(request.url)
      const body = request.method === 'GET' ? '' : ` ${await request.text()}`
      seen.push(`${request.method} ${url.pathname}${url.search}${body}`)
      if (url.pathname.endsWith('/reply')) return new Response(null, { status: 204 })
      return request.method === 'GET' ? Response.json({ prompts: [] }) : Response.json({ run_id: 'r2' })
    },
  })
  expect(await chatPrompts(client, 'w1', 'c1')).toEqual([])
  await answerApprovals(client, 'w1', 'a1', false)
  await replyHeld(client, 'w1', 'r1', 'private')
  expect(seen).toEqual([
    'GET /api/v1/workspaces/w1/assistant/chat/prompts?conversation_id=c1',
    'POST /api/v1/workspaces/w1/assistant/conversations/a1/approval {"approved":false}',
    'POST /api/v1/workspaces/w1/assistant/runs/r1/reply {"to":"private"}',
  ])
})

test('automation calls go to the member\'s own automations in the workspace', async () => {
  const seen: string[] = []
  const { createOrbitClient } = await import('@orbit/api/client')
  const client = createOrbitClient({
    baseUrl: 'https://orbit.test',
    token: () => 'session-token',
    fetch: async (request: Request) => {
      const path = new URL(request.url).pathname.replace('/api/v1/workspaces/w1/assistant', '')
      const text = request.method === 'GET' || request.method === 'DELETE' ? '' : await request.text()
      const body = text ? ` ${text}` : ''
      seen.push(`${request.method} ${path}${body}`)
      if (request.method === 'DELETE') return new Response(null, { status: 204 })
      if (path.endsWith('/runs')) return Response.json({ runs: [] })
      if (path.endsWith('/run')) return Response.json({ conversation_id: 'c9' }, { status: 201 })
      if (request.method === 'GET') return Response.json({ automations: [], limit: 20 })
      return Response.json({ id: 'a1', name: 'Standup' })
    },
  })
  expect(await automations(client, 'w1')).toEqual({ automations: [], limit: 20 })
  await createAutomation(client, 'w1', { name: 'Standup', instruction: 'List what is due', schedule: '0 9 * * 1-5', timezone: 'Europe/Berlin' })
  await updateAutomation(client, 'w1', 'a1', { enabled: false })
  expect(await runAutomation(client, 'w1', 'a1')).toEqual({ conversation_id: 'c9' })
  expect(await automationRuns(client, 'w1', 'a1')).toEqual([])
  await deleteAutomation(client, 'w1', 'a1')
  expect(seen).toEqual([
    'GET /automations',
    'POST /automations {"name":"Standup","instruction":"List what is due","schedule":"0 9 * * 1-5","timezone":"Europe/Berlin"}',
    'PATCH /automations/a1 {"enabled":false}',
    'POST /automations/a1/run',
    'GET /automations/a1/runs',
    'DELETE /automations/a1',
  ])
})

test('a network failure reads as the connection, not as the platform words it', () => {
  for (const message of ['Network request failed', 'Failed to fetch', 'Load failed']) {
    expect(problemMessage(new TypeError(message))).toBe("Orbit can't be reached. Check your connection and try again.")
  }
  expect(problemMessage(new Error(JSON.stringify({ detail: 'The AI key was refused.' })))).toBe('The AI key was refused.')
})
