import { describe, expect, test } from 'bun:test'
import { catalog, validateSpec } from './catalog'
import { askUserInputSchema, validateAnswer, type AskUserInput } from './fields'

const card = {
  root: 'card',
  elements: {
    card: { type: 'Card', props: { title: 'Blocked tasks', description: null }, children: ['task'] },
    task: {
      type: 'TaskRef',
      props: { taskId: '01937a1e-0000-7000-8000-000000000001' },
      children: [],
      on: { press: { action: 'open', params: { kind: 'task', id: '01937a1e-0000-7000-8000-000000000001' } } },
    },
  },
}

describe('catalog', () => {
  test('accepts a card with a task reference', () => {
    const result = catalog.validate(card)
    expect(result.error?.issues ?? []).toEqual([])
    expect(result.success).toBe(true)
  })

  test('takes a count as a number in a stat and a key-value pair', () => {
    const spec = {
      root: 'card',
      elements: {
        card: { type: 'Card', props: { title: 'Tasks', description: null }, children: ['stat', 'pairs'] },
        stat: { type: 'Stat', props: { label: 'Total tasks', value: 4, change: null, tone: null }, children: [] },
        pairs: { type: 'KeyValue', props: { items: [{ label: 'Done', value: 1 }] }, children: [] },
      },
    }
    expect(catalog.validate(spec).error?.issues ?? []).toEqual([])
  })

  test('rejects an unknown component', () => {
    const spec = structuredClone(card)
    spec.elements.task.type = 'Iframe'
    expect(catalog.validate(spec).success).toBe(false)
  })

  test('rejects an action other than open and reply', () => {
    const spec = structuredClone(card)
    spec.elements.task.on.press.action = 'delete_task'
    expect(catalog.validate(spec).success).toBe(false)
  })
})

const input: AskUserInput = {
  title: 'New task',
  message: null,
  fields: [
    { name: 'title', label: 'Title', kind: 'text', required: true },
    { name: 'priority', label: 'Priority', kind: 'priority', required: false },
    { name: 'size', label: 'Size', kind: 'select', required: false, options: [{ value: 's', label: 'Small' }] },
    { name: 'labels', label: 'Labels', kind: 'label', required: false, projectId: '01937a1e-0000-7000-8000-000000000002' },
  ],
}

describe('ask_user', () => {
  test('the input schema accepts the fields', () => {
    expect(askUserInputSchema.safeParse(input).success).toBe(true)
    expect(askUserInputSchema.safeParse({ title: 'x', fields: [{ name: 'a', label: 'A', kind: 'colour' }] }).success).toBe(false)
    // two fields of one name would give one answer for both
    expect(askUserInputSchema.safeParse({ title: 'x', fields: [{ name: 'a', label: 'A', kind: 'text' }, { name: 'a', label: 'Again', kind: 'date' }] }).success).toBe(false)
  })

  test('validateAnswer accepts a complete answer', () => {
    expect(validateAnswer(input, { title: 'Ship it', priority: 'high', size: 's', labels: [] })).toBeNull()
  })

  test('validateAnswer rejects a missing required field', () => {
    expect(validateAnswer(input, { priority: 'high' })).toBe('Title is required')
    expect(validateAnswer(input, { title: '  ' })).toBe('Title is required')
  })

  test('validateAnswer rejects values of the wrong kind', () => {
    expect(validateAnswer(input, { title: 'x', priority: 'asap' })).toBe('Priority has an invalid value')
    expect(validateAnswer(input, { title: 'x', size: 'xl' })).toBe('Size has an invalid value')
    expect(validateAnswer(input, { title: 'x', labels: 'one' })).toBe('Labels has an invalid value')
    expect(validateAnswer(input, { title: 'x', extra: 1 })).toBe('extra is not a field')
  })
})

describe('validateSpec', () => {
  test('accepts the card', () => {
    expect(validateSpec(card)).toBeNull()
  })

  test('rejects state actions, bad props, dangling children and unknown fields', () => {
    const state = structuredClone(card) as any
    state.elements.task.on.press = { action: 'setState', params: { statePath: '/x', value: 1 } }
    expect(validateSpec(state)).not.toBeNull()
    const progress = { root: 'p', elements: { p: { type: 'Progress', props: { value: 150 } } } }
    expect(validateSpec(progress)).not.toBeNull()
    const dangling = structuredClone(card)
    dangling.elements.card.children = ['missing']
    expect(validateSpec(dangling)).toBe('elements.card.children: no element missing')
    expect(validateSpec({ ...card, state: {} })).not.toBeNull()
    expect(validateSpec({ ...card, root: 'nope' })).toBe('root: no element nope')
    const leaf = { root: 't', elements: { t: { type: 'Text', props: { content: 'x' }, children: ['t'] } } }
    expect(validateSpec(leaf)).not.toBeNull()
  })
})

describe('Chart', () => {
  const chart = (props: Record<string, unknown>) => ({ root: 'c', elements: { c: { type: 'Chart', props } } })
  const rows = [{ status: 'Todo', tasks: 4 }, { status: 'Done', tasks: 9 }]

  test('accepts a bar chart of rows with named series', () => {
    expect(validateSpec(chart({ kind: 'bar', title: 'Tasks by status', x: 'status', series: [{ key: 'tasks', label: 'Tasks' }], rows }))).toBeNull()
  })

  test('rejects an unknown kind, no series, colors from the model and more than 200 rows', () => {
    expect(validateSpec(chart({ kind: 'pie3d', x: 'status', series: [{ key: 'tasks', label: 'Tasks' }], rows }))).not.toBeNull()
    expect(validateSpec(chart({ kind: 'bar', x: 'status', series: [], rows }))).not.toBeNull()
    expect(validateSpec(chart({ kind: 'bar', x: 'status', series: [{ key: 'tasks', label: 'Tasks', color: '#f00' }], rows }))).not.toBeNull()
    const many = Array.from({ length: 201 }, (_, i) => ({ status: `s${i}`, tasks: i }))
    expect(validateSpec(chart({ kind: 'line', x: 'status', series: [{ key: 'tasks', label: 'Tasks' }], rows: many }))).not.toBeNull()
  })
})
