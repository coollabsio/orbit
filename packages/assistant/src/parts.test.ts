import { expect, test } from 'bun:test'
import type { UIMessage } from 'ai'
import { describeInput, draftIds, mailText, receiptOf, runEnded, runIdOf, runStarted, actionTitle, doneTitle, runStatus, runTrace, shouldContinue, toolInfo, viewSpec } from './parts'

type Part = UIMessage['parts'][number]

const tool = (id: string, name: string, state: string, extra: Record<string, unknown> = {}): Part =>
  ({ type: 'dynamic-tool', toolCallId: id, toolName: name, state, input: {}, ...extra }) as Part

const run = (status: string, saves = 1): Part => ({ type: 'data-run', id: 'r1', data: { status, saves } }) as Part

const message = (...parts: Part[]): UIMessage => ({ id: 'm1', role: 'assistant', parts })

test('the run trace names each kind of call once, with its count, then what the run waits for', () => {
  const m = message(
    run('awaiting_approval'),
    { type: 'step-start' } as Part,
    tool('c1', 'list_tasks', 'output-available'),
    tool('c2', 'update_task', 'output-available'),
    tool('c3', 'update_task', 'output-available'),
    tool('c4', 'update_task', 'output-available'),
    tool('c5', 'delete_task', 'approval-requested', { approval: { id: 'a1' } }),
  )
  expect(runTrace(m)).toEqual(['Searched tasks', 'Updated 3 tasks', 'Waiting for approval'])
})

test('the run trace ends with the run state: an answer, a failure or a stop', () => {
  expect(runTrace(message(tool('c1', 'get_task', 'output-available'), tool('c2', 'ask_user', 'input-available'), run('awaiting_input')))).toEqual([
    'Read a task',
    'Waiting for your answer',
  ])
  expect(runTrace(message(tool('c1', 'create_doc', 'output-error'), run('failed')))).toEqual(['Could not create a doc', 'Failed'])
  expect(runTrace(message(tool('c1', 'find_tools', 'output-available'), run('cancelled')))).toEqual(['Loaded tools', 'Stopped'])
  expect(runTrace(message(tool('c1', 'delete_task', 'output-denied'), run('done')))).toEqual(['Denied: delete a task'])
  expect(runTrace(message(run('running')))).toEqual(['Working'])
})

test('get_me reads as the account, never as "a me"', () => {
  expect(runTrace(message(tool('c1', 'get_me', 'output-available'), run('done')))).toEqual(['Read your account'])
  expect(runTrace(message(tool('c1', 'get_me', 'output-error'), run('failed')))).toEqual(['Could not get your account', 'Failed'])
})

test('a tool part carries its renderer and decision; an old part without metadata falls back to the chip', () => {
  expect(toolInfo(tool('c1', 'list_tasks', 'output-available', { toolMetadata: { renders: 'TaskList', decision: 'run', group: 'tasks' } }))).toEqual({
    name: 'list_tasks',
    renders: 'TaskList',
    decision: 'run',
  })
  expect(toolInfo(tool('c1', 'list_labels', 'output-available'))).toEqual({ name: 'list_labels', renders: '', decision: 'run' })
  expect(toolInfo({ type: 'text', text: 'hi' } as Part)).toBeNull()
})

test('an approval says what will happen, with the arguments in words', () => {
  expect(actionTitle('delete_task')).toBe('Delete a task')
  expect(actionTitle('send_mail')).toBe('Send mail')
  expect(
    describeInput({ task_id: 't1', expected_version: 3, notify: true, label_ids: ['a', 'b'], note: 'Done', extra: { a: 1 } }),
  ).toEqual([
    { key: 'task_id', label: 'Task', value: 't1', ref: 'task' },
    { key: 'notify', label: 'Notify', value: 'Yes' },
    { key: 'label_ids', label: 'Labels', value: 'a, b', ref: 'label' },
    { key: 'note', label: 'Note', value: 'Done' },
    { key: 'extra', label: 'Extra', value: '{"a":1}' },
  ])
})

test('a mail draft id is the draft, shown by what it sends', () => {
  expect(describeInput({ draft_id: 'd1' })).toEqual([{ key: 'draft_id', label: 'Draft', value: 'd1', ref: 'draft' }])
  // a schedule reads in words, as the automation list says it; a shape it cannot say keeps its cron
  expect(describeInput({ schedule: '0 16 * * 5' })).toEqual([{ key: 'schedule', label: 'Schedule', value: 'Fridays at 16:00' }])
  expect(describeInput({ schedule: '30 8 * * 1-5' })[0]?.value).toBe('Weekdays at 8:30')
  expect(describeInput({ schedule: '0 9 * * 1,3' })[0]?.value).toBe('Mondays and Wednesdays at 9:00')
  expect(describeInput({ schedule: '0 7 1 * *' })[0]?.value).toBe('Monthly on the 1st at 7:00')
  expect(describeInput({ schedule: '15 * * * *' })[0]?.value).toBe('Every hour at :15')
  expect(describeInput({ schedule: '0 9 * * *' })[0]?.value).toBe('Every day at 9:00')
  expect(describeInput({ schedule: '0 9 */2 * *' })[0]?.value).toBe('0 9 */2 * *')
  expect(mailText('<p>The team offsite moves to <b>Friday</b>.</p><p>See&nbsp;you &amp; bye &lt;3</p><style>p{}</style>')).toBe(
    'The team offsite moves to Friday. See you & bye <3',
  )
  expect(mailText(`<p>${'word '.repeat(100)}</p>`, 20)).toBe('word word word word…')
})

test('the chat continues on its own once every approval or answer is in, and only then', () => {
  const asked = message(run('awaiting_approval'), tool('c1', 'delete_task', 'approval-requested', { approval: { id: 'a1' } }))
  const answered = message(run('awaiting_approval'), tool('c1', 'delete_task', 'approval-responded', { approval: { id: 'a1', approved: true } }))
  const twoHalf = message(
    run('awaiting_approval'),
    tool('c1', 'delete_task', 'approval-responded', { approval: { id: 'a1', approved: true } }),
    tool('c2', 'delete_doc', 'approval-requested', { approval: { id: 'a2' } }),
  )
  const formOpen = message(run('awaiting_input'), tool('c1', 'ask_user', 'input-available'))
  const formSent = message(run('awaiting_input'), tool('c1', 'ask_user', 'output-available', { output: { project: 'p' } }))
  const finished = message(run('done', 3), tool('c1', 'ask_user', 'output-available', { output: { project: 'p' } }))
  expect(shouldContinue({ messages: [asked] })).toBe(false)
  expect(shouldContinue({ messages: [answered] })).toBe(true)
  expect(shouldContinue({ messages: [twoHalf] })).toBe(false)
  expect(shouldContinue({ messages: [formOpen] })).toBe(false)
  expect(shouldContinue({ messages: [formSent] })).toBe(true)
  expect(shouldContinue({ messages: [finished] })).toBe(false)
  expect(runStatus(finished)).toBe('done')
  expect(runStatus(message())).toBeNull()
})

test('a receipt names what was done, in the past tense', () => {
  expect(doneTitle('update_task')).toBe('Updated a task')
  expect(doneTitle('send_mail')).toBe('Sent mail')
  expect(doneTitle('create_doc')).toBe('Created a doc')
  expect(doneTitle('find_tools')).toBe('Loaded tools')
})

test('a memory receipt says what the assistant did with its memory', () => {
  expect(doneTitle('remember')).toBe('Saved to memory')
  expect(doneTitle('update_memory')).toBe('Updated memory')
  expect(doneTitle('forget')).toBe('Removed from memory')
})

test('a run has ended once it is done, failed, interrupted or stopped; not while it runs or waits', () => {
  const mark = (status: string) => ({ id: 'a', role: 'assistant', parts: [{ type: 'data-run', id: 'r', data: { status, saves: 1 } }] }) as never
  for (const status of ['done', 'failed', 'interrupted', 'cancelled']) expect(runEnded(mark(status))).toBe(true)
  for (const status of ['running', 'awaiting_approval', 'awaiting_input']) expect(runEnded(mark(status))).toBe(false)
  expect(runEnded({ id: 'a', role: 'assistant', parts: [] } as never)).toBe(false)
})

test('a write can be undone when its receipt says so, until it is undone', () => {
  const receipt = (data: Record<string, unknown>): Part => ({ type: 'data-receipt', data: { tool: 'create_task', ...data } }) as Part
  const m = message(run('done'), receipt({ toolCallId: 'c1', undo: true }), receipt({ toolCallId: 'c2', undo: false }), receipt({ toolCallId: 'c3', undo: true, undone: true }))
  expect(receiptOf(m, 'c1')).toEqual({ undo: true, undone: false })
  expect(receiptOf(m, 'c2')).toEqual({ undo: false, undone: false })
  expect(receiptOf(m, 'c3')).toEqual({ undo: true, undone: true })
  expect(receiptOf(m, 'c4')).toBeNull()
})

test('the run of a message is the id of its data-run part', () => {
  expect(runIdOf(message(run('done')))).toBe('r1')
  expect(runIdOf(message())).toBeNull()
})

test('a view the model failed to send is left out; the trace says so in words', () => {
  const spec = { root: 'c', elements: {} }
  expect(viewSpec(tool('c1', 'show_ui', 'output-available', { input: { spec } }))).toEqual(spec)
  expect(viewSpec(tool('c1', 'show_ui', 'input-available', { input: { spec } }))).toEqual(spec)
  expect(viewSpec(tool('c1', 'show_ui', 'input-streaming', { input: { spec } }))).toBeNull()
  expect(viewSpec(tool('c1', 'show_ui', 'output-error', { input: '{"spec": broken' }))).toBeNull()
  expect(runTrace(message(tool('c1', 'show_ui', 'output-error'), run('done')))).toEqual(['Could not show a view'])
  expect(runTrace(message(tool('c1', 'find_tools', 'output-error'), run('done')))).toEqual(['Could not load tools'])
})

test('a run says when it started, once the server put it on its mark', () => {
  expect(runStarted(message({ type: 'data-run', id: 'r1', data: { status: 'running', saves: 0, started: 1700 } } as Part))).toBe(1700)
  expect(runStarted(message(run('done')))).toBeNull()
})

test('the drafts a set of calls sends, each once: an approval waits until it has read them', () => {
  expect(draftIds([{ draft_id: 'd1' }, { task_id: 't1' }, { draft_id: 'd2' }, { draft_id: 'd1' }, null])).toEqual(['d1', 'd2'])
  expect(draftIds([{ task_id: 't1', note: 'x' }])).toEqual([])
})
