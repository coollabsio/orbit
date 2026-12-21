import { expect, test } from 'bun:test'
import { dropUnknownActions, withDefaultOpen } from './catalog'
import { compactAnswer, initialAnswer, submitAnswer, type AskUserInput } from './fields'

const input: AskUserInput = {
  title: 'New task',
  message: null,
  fields: [
    { name: 'title', label: 'Title', kind: 'text', required: true },
    { name: 'notify', label: 'Tell the team', kind: 'confirm', required: false },
    { name: 'priority', label: 'Priority', kind: 'priority', required: false, default: 'high' },
  ],
} as AskUserInput

test('a form starts with the defaults, and a confirm starts as no', () => {
  expect(initialAnswer(input)).toEqual({ notify: false, priority: 'high' })
})

test('blank values are left out of the answer', () => {
  expect(compactAnswer({ title: '', labels: [], due: null, note: undefined, notify: false, priority: 'low' })).toEqual({ notify: false, priority: 'low' })
})

test('a send checks the compacted answer: a problem, or the answer to send', () => {
  expect(submitAnswer(input, { title: '', notify: false })).toEqual({ problem: expect.any(String) })
  expect(submitAnswer(input, { title: 'Fix login', notify: false, priority: '' })).toEqual({ answer: { title: 'Fix login', notify: false } })
})

test('a press bound to an action outside the catalog is dropped, the rest of the view stays', () => {
  const spec = {
    root: 'a',
    elements: {
      a: { type: 'Button', props: { label: 'Go' }, children: [], on: { press: { action: 'delete_task', params: {} } } },
      b: { type: 'Button', props: { label: 'Open' }, children: [], on: { press: { action: 'open', params: { kind: 'task', id: 'x' } } } },
    },
  }
  const out = dropUnknownActions(spec) as typeof spec
  expect('on' in out.elements.a).toBe(false)
  expect(out.elements.b.on.press.action).toBe('open')
})

test('an entity reference with no press of its own opens its entity; a bound one keeps its binding', () => {
  const spec = {
    root: 's',
    elements: {
      s: { type: 'Stack', props: {}, children: ['t', 'd', 'p', 'r'] },
      t: { type: 'TaskRef', props: { taskId: 't1' }, children: [] },
      d: { type: 'DocRef', props: { docId: 'd1' }, children: [], on: { press: { action: 'reply', params: { text: 'Use this doc' } } } },
      p: { type: 'PersonRef', props: { userId: 'u1' }, children: [] },
      r: { type: 'MailThreadRef', props: { threadId: 'm1' }, children: [] },
    },
  }
  const out = withDefaultOpen(spec) as { elements: Record<string, { on?: { press?: { action: string; params: unknown } } }> }
  expect(out.elements.t.on?.press).toEqual({ action: 'open', params: { kind: 'task', id: 't1' } })
  expect(out.elements.d.on?.press).toEqual({ action: 'reply', params: { text: 'Use this doc' } })
  expect(out.elements.r.on?.press).toEqual({ action: 'open', params: { kind: 'mail_thread', id: 'm1' } })
  expect(out.elements.p.on?.press).toEqual({ action: 'open', params: { kind: 'person', id: 'u1' } })
  expect(out.elements.s.on).toBeUndefined()
})
