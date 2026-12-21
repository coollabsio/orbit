// The server's golden streams (server/internal/assistant/testdata/streams, written by TestGoldenStreams) read by the
// AI SDK client: the same chunk schema and message builder useChat uses. A server change the client cannot read
// fails here.
import { expect, test } from 'bun:test'
import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { DefaultChatTransport, readUIMessageStream, type UIMessage, type UIMessageChunk } from 'ai'

// The test lives here and not in apps/web: the web tests' DOM preload replaces the stream classes the SDK uses.
const goldens = join(import.meta.dir, '../../../server/internal/assistant/testdata/streams')

// The transport's own response parsing: SSE frames checked against the UI message chunk schema.
class Reader extends DefaultChatTransport<UIMessage> {
  read(body: ReadableStream<Uint8Array>): ReadableStream<UIMessageChunk> {
    return this.processResponseStream(body)
  }
}

function parse(stream: ReadableStream<Uint8Array>) {
  return new Reader().read(stream)
}

async function read(name: string, message?: UIMessage) {
  const bytes = readFileSync(join(goldens, `${name}.sse`))
  const errors: string[] = []
  const chunks = parse(
    new ReadableStream({
      start(controller) {
        controller.enqueue(new Uint8Array(bytes))
        controller.close()
      },
    }),
  )
  let last: UIMessage | undefined
  for await (const built of readUIMessageStream({
    message,
    stream: chunks,
    onError: (error) => errors.push(error instanceof Error ? error.message : String(error)),
  })) {
    last = built
  }
  if (!last) throw new Error(`${name}: no message`)
  return { message: last, errors }
}

type Part = UIMessage['parts'][number]

function tool(message: UIMessage, toolCallId: string) {
  const part = message.parts.find((p): p is Extract<Part, { type: 'dynamic-tool' }> =>
    p.type === 'dynamic-tool' && p.toolCallId === toolCallId,
  )
  if (!part) throw new Error(`no tool part ${toolCallId}`)
  return part
}

function run(message: UIMessage) {
  const parts = message.parts.filter((p) => p.type === 'data-run')
  expect(parts).toHaveLength(1)
  return (parts[0] as { id?: string; data: { status: string; saves: number; started?: unknown } }).data
}

function text(message: UIMessage) {
  return message.parts
    .filter((p): p is Extract<Part, { type: 'text' }> => p.type === 'text')
    .map((p) => p.text)
    .join('')
}

test('text: the answer and its run status', async () => {
  const { message, errors } = await read('text')
  expect(errors).toEqual([])
  expect(message.id).toBe('message-1')
  expect(text(message)).toBe('Hello there.')
  expect(message.parts.some((p) => p.type === 'step-start')).toBe(true)
  expect(run(message)).toEqual({ status: 'done', saves: 1, started: 'started' })
})

test('show_ui: the spec is the tool input and the call has an output', async () => {
  const { message } = await read('show_ui')
  const ui = tool(message, 'c1')
  expect(ui.toolName).toBe('show_ui')
  expect(ui.state).toBe('output-available')
  expect((ui.input as { spec: { root: string } }).spec.root).toBe('card')
  expect(text(message)).toBe('Here is the plan.')
  expect(run(message)).toEqual({ status: 'done', saves: 2, started: 'started' })
})

test('approval: a risky call waits for the member', async () => {
  const { message } = await read('approval')
  const call = tool(message, 'c1')
  expect(call.toolName).toBe('delete_task')
  expect(call.state).toBe('approval-requested')
  expect(call.approval?.id).toBe('approval-1')
  // the renderer and the policy come with the part
  expect(call.toolMetadata).toEqual({ renders: 'ChangeReceipt', decision: 'park', group: 'tasks' })
  expect(run(message).status).toBe('awaiting_approval')
})

test('denied: the continued message ends with the denial and the answer', async () => {
  const parked = (await read('approval')).message
  const responded: UIMessage = {
    ...parked,
    parts: parked.parts.map((p) =>
      p.type === 'dynamic-tool' && p.state === 'approval-requested'
        ? { ...p, state: 'approval-responded', approval: { id: p.approval.id, approved: false } }
        : p,
    ) as UIMessage['parts'],
  }
  const { message, errors } = await read('denied', responded)
  expect(errors).toEqual([])
  expect(tool(message, 'c1').state).toBe('output-denied')
  expect(text(message)).toBe('Deleting it.Kept it.')
  expect(run(message)).toEqual({ status: 'done', saves: 2, started: 'started' })
})

test('ask_user: the form waits for the member as a client tool call', async () => {
  const { message } = await read('ask_user')
  const ask = tool(message, 'c1')
  expect(ask.state).toBe('input-available')
  expect((ask.input as { title: string }).title).toBe('Which project?')
  expect(run(message).status).toBe('awaiting_input')
})

test('failed: the error reaches the client and the run is marked failed', async () => {
  const { message, errors } = await read('failed')
  expect(errors).toEqual(['The AI key was refused.'])
  expect(run(message).status).toBe('failed')
})
