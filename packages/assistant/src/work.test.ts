import { expect, test } from 'bun:test'
import type { UIMessage } from 'ai'
import { elapsedText, messageLayout, progressTitle, resultSummary } from './work'

type Part = UIMessage['parts'][number]

const tool = (id: string, name: string, state: string, extra: Record<string, unknown> = {}): Part =>
  ({ type: 'dynamic-tool', toolCallId: id, toolName: name, state, input: {}, ...extra }) as Part
const read = (id: string, name: string, output: unknown, renders = ''): Part =>
  tool(id, name, 'output-available', { output, toolMetadata: { decision: 'run', renders } })
const write = (id: string, name: string): Part =>
  tool(id, name, 'output-available', { output: { id: 't1' }, toolMetadata: { decision: 'receipt', renders: 'ChangeReceipt' } })
const say = (text: string): Part => ({ type: 'text', text }) as Part
const run = (status: string, error?: string): Part => ({ type: 'data-run', id: 'r1', data: { status, ...(error ? { error } : {}) } }) as Part
const message = (...parts: Part[]): UIMessage => ({ id: 'm1', role: 'assistant', parts })

const tasks = (n: number) => ({ items: Array.from({ length: n }, (_, i) => ({ id: `t${i}`, identifier: `GEN-${i + 1}`, title: `Task ${i + 1}` })) })

test('the text before the last call is the work, and the text after it is the answer', () => {
  const m = message(say('Let me look.'), read('c1', 'list_docs', { items: [] }, 'DocList'), say('Now the tasks.'), read('c2', 'list_tasks', tasks(1), 'TaskList'), say('You finished GEN-1.'), run('done'))
  const layout = messageLayout(m)
  expect(layout.work.map((item) => (item.type === 'note' ? `note:${item.text}` : `step:${item.label}`))).toEqual([
    'note:Let me look.',
    'step:Searched docs',
    'note:Now the tasks.',
    'step:Searched tasks',
  ])
  expect(layout.answer).toEqual([3, 4])
})

test('the answer keeps the cards of the reads it was written from, but not an empty one', () => {
  const m = message(say('Looking.'), read('c1', 'list_docs', { items: [] }, 'DocList'), read('c2', 'list_tasks', tasks(2), 'TaskList'), say('Two tasks.'), run('done'))
  expect(messageLayout(m).answer).toEqual([2, 3])
})

test('the answer keeps only the cards of the last turn that read, when no note marks it', () => {
  const step = { type: 'step-start' } as Part
  const m = message(
    step,
    read('c1', 'list_members', [{ id: 'u1' }], 'MemberList'),
    read('c2', 'list_tasks', tasks(4), 'TaskList'),
    step,
    read('c3', 'list_tasks', tasks(4), 'TaskList'),
    step,
    read('c4', 'get_task', { id: 't1', identifier: 'GEN-1', title: 'Review the foundation' }, 'TaskCard'),
    step,
    say('You finished GEN-1.'),
    run('done'),
  )
  expect(messageLayout(m).answer).toEqual([6, 8])
})

test('the answer keeps no read card while the run works or after it stopped', () => {
  const parts = [read('c1', 'list_tasks', tasks(2), 'TaskList'), say('Two tasks.')]
  expect(messageLayout(message(...parts, run('running'))).answer).toEqual([1])
  expect(messageLayout(message(...parts, run('cancelled'))).answer).toEqual([1])
})

test('writes, views, questions and approvals stay in the answer, in their order', () => {
  const m = message(
    read('c1', 'list_tasks', tasks(1), 'TaskList'),
    say('Updating it.'),
    write('c2', 'update_task'),
    tool('c3', 'show_ui', 'output-available', { input: { spec: { root: 'a' } } }),
    tool('c4', 'delete_task', 'approval-requested', { approval: { id: 'a1' }, toolMetadata: { decision: 'park' } }),
    tool('c5', 'ask_user', 'input-available'),
    run('awaiting_approval'),
  )
  const layout = messageLayout(m)
  expect(layout.answer).toEqual([2, 3, 4, 5])
  expect(layout.work.filter((item) => item.type === 'step').map((step) => step.label)).toEqual(['Searched tasks', 'Updated a task'])
  // the note came before a write: it is work, not the answer
  expect(layout.work.some((item) => item.type === 'note')).toBe(true)
})

test('a view that failed is a failed step, not part of the answer', () => {
  const m = message(tool('c1', 'show_ui', 'output-error', { errorText: 'spec does not validate' }), say('Here it is in words.'), run('done'))
  const layout = messageLayout(m)
  expect(layout.answer).toEqual([1])
  expect(layout.work).toMatchObject([{ type: 'step', label: 'Could not show a view', outcome: 'failed', detail: 'spec does not validate' }])
  expect(layout.failed).toBe(1)
})

test('each step says what it found', () => {
  const layout = messageLayout(
    message(
      read('c1', 'list_docs', { items: [] }, 'DocList'),
      read('c2', 'list_tasks', tasks(3), 'TaskList'),
      read('c3', 'list_members', [{ id: 'u1' }], 'MemberList'),
      read('c4', 'get_task', { id: 't1', identifier: 'GEN-1', title: 'Review the foundation' }, 'TaskCard'),
      tool('c5', 'delete_task', 'output-denied'),
      run('done'),
    ),
  )
  expect(layout.work.map((item) => (item.type === 'step' ? item.detail : null))).toEqual(['No docs', '3 tasks', '1 person', 'GEN-1 Review the foundation', 'Denied'])
})

test('the steps are read, write or tool kinds, from the decision or else the verb', () => {
  const layout = messageLayout(message(read('c1', 'list_tasks', tasks(1)), write('c2', 'update_task'), tool('c3', 'find_tools', 'output-available'), tool('c4', 'create_doc', 'output-available'), tool('c5', 'get_me', 'output-available'), run('done')))
  expect(layout.work.map((item) => (item.type === 'step' ? item.kind : null))).toEqual(['read', 'write', 'tool', 'write', 'read'])
})

test('the header names a short run by its steps and a long one by its count', () => {
  expect(messageLayout(message(read('c1', 'list_tasks', tasks(1)), say('One.'), run('done'))).summary).toBe('Searched tasks')
  expect(messageLayout(message(read('c1', 'list_tasks', tasks(1)), read('c2', 'get_task', {}), say('One.'), run('done'))).summary).toBe('Searched tasks and read a task')
  expect(
    messageLayout(message(read('c1', 'list_tasks', tasks(1)), read('c2', 'get_task', {}), read('c3', 'list_docs', { items: [] }), read('c4', 'list_tasks', tasks(1)), say('One.'), run('done'))).summary,
  ).toBe('4 steps')
})

test('the header says how a run ended that did not answer', () => {
  const steps = [read('c1', 'list_tasks', tasks(1)), read('c2', 'get_task', {})]
  expect(messageLayout(message(...steps, run('cancelled'))).summary).toBe('Stopped after 2 steps')
  expect(messageLayout(message(...steps, run('cancelled', 'Approval expired'))).summary).toBe('Approval expired after 2 steps')
  expect(messageLayout(message(...steps, run('failed'))).summary).toBe('Failed after 2 steps')
  expect(messageLayout(message(run('failed'))).summary).toBe('Failed')
  expect(messageLayout(message(...steps, run('awaiting_approval'))).summary).toBe('Waiting for your approval')
  expect(messageLayout(message(...steps, tool('c3', 'ask_user', 'input-available'), run('awaiting_input'))).summary).toBe('Waiting for your answer')
})

test('while the run works, the header says what it does now', () => {
  expect(messageLayout(message(run('running'))).summary).toBe('Thinking')
  expect(messageLayout(message(read('c1', 'list_tasks', tasks(1)), tool('c2', 'get_task', 'input-available'), run('running'))).summary).toBe('Reading a task')
  expect(messageLayout(message(read('c1', 'list_tasks', tasks(1)), run('running'))).summary).toBe('Thinking')
  expect(messageLayout(message(read('c1', 'list_tasks', tasks(1)), say('You have'), run('running'))).summary).toBe('Thinking')
  expect(messageLayout(message(tool('c1', 'list_tasks', 'input-streaming'), run('running'))).work).toMatchObject([{ type: 'step', outcome: 'working', label: 'Searching tasks' }])
})

test('a call in the work log as it is happening', () => {
  expect(progressTitle('list_tasks')).toBe('Searching tasks')
  expect(progressTitle('get_me')).toBe('Reading your account')
  expect(progressTitle('update_task')).toBe('Updating a task')
  expect(progressTitle('set_due_date')).toBe('Setting a due date')
  expect(progressTitle('find_tools')).toBe('Loading tools')
  expect(progressTitle('show_ui')).toBe('Preparing a view')
  expect(progressTitle('remember')).toBe('Saving to memory')
  expect(progressTitle('aggregate_tasks')).toBe('Aggregating tasks')
})

test('a result summary reads lists, entities and errors', () => {
  expect(resultSummary('list_automations', { items: [{}, {}] })).toBe('2 automations')
  expect(resultSummary('list_mail_threads', [])).toBe('No mail threads')
  expect(resultSummary('get_doc', { id: 'd1', title: 'Roadmap' })).toBe('Roadmap')
  expect(resultSummary('get_me', { id: 'u1', name: 'Ada' })).toBe('Ada')
  expect(resultSummary('aggregate_tasks', { groups: [] })).toBe(null)
})

test('a result summary counts what a trash holds, not trashes', () => {
  expect(resultSummary('list_task_trash', { items: [] })).toBe('No tasks')
  expect(resultSummary('list_task_trash', { items: [{}] })).toBe('1 task')
})

test('a result summary reads a breakdown by its tasks and groups', () => {
  expect(resultSummary('aggregate_tasks', { groups: [{ label: 'Done', value: 1 }], tasks: 1 })).toBe('1 task in 1 group')
  expect(resultSummary('aggregate_tasks', { groups: [{}, {}, {}], tasks: 7 })).toBe('7 tasks in 3 groups')
  expect(resultSummary('aggregate_tasks', { groups: [], tasks: 0 })).toBe('No tasks')
})

test('a step on a trash names the trash', () => {
  const layout = messageLayout(message(read('c1', 'list_task_trash', { items: [] }), say('Empty.'), run('done')))
  expect(layout.work[0]).toMatchObject({ label: 'Searched the task trash', detail: 'No tasks' })
})

test('a message with no calls has no work', () => {
  const layout = messageLayout(message(say('Hello.'), run('done')))
  expect(layout.work).toEqual([])
  expect(layout.steps).toBe(0)
  expect(layout.answer).toEqual([0])
})

test('the work shows while the run thinks, and when it has more to say than the answer shows', () => {
  expect(messageLayout(message(run('running'))).showWork).toBe(true)
  expect(messageLayout(message(say('Hi'), run('running'))).showWork).toBe(false)
  expect(messageLayout(message(say('Hi'), run('done'))).showWork).toBe(false)
  expect(messageLayout(message(read('c1', 'list_tasks', tasks(1)), say('One.'), run('done'))).showWork).toBe(true)
  // a run whose only step is a write: its receipt says it all
  expect(messageLayout(message(write('c1', 'update_task'), say('Updated.'), run('done'))).showWork).toBe(false)
  expect(messageLayout(message(say('Updating.'), write('c1', 'update_task'), say('Updated.'), run('done'))).showWork).toBe(true)
})

test('how long a run has worked', () => {
  expect(elapsedText(0)).toBe('0s')
  expect(elapsedText(59_999)).toBe('59s')
  expect(elapsedText(65_000)).toBe('1m 05s')
  expect(elapsedText(-5)).toBe('0s')
})
