import { afterEach, expect, mock, test } from 'bun:test'
import { render } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { ShowUI } from './ShowUI'
import { stubFetch, Wrapper } from './testing'

const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
  document.body.innerHTML = ''
})

test('a view renders a Card with a live TaskRef', async () => {
  stubFetch()
  const spec = {
    root: 'card',
    elements: {
      card: { type: 'Card', props: { title: 'Due this week' }, children: ['task'] },
      task: { type: 'TaskRef', props: { taskId: 'task-1' } },
    },
  }
  const view = render(<Wrapper><ShowUI spec={spec} onReply={() => {}} /></Wrapper>)
  expect(view.getByText('Due this week')).toBeTruthy()
  expect(await view.findByText('Fix the login page')).toBeTruthy()
})

test('a binding to an action outside the catalog is dropped; the rest of the view stays', async () => {
  stubFetch()
  const onReply = mock(() => {})
  const spec = {
    root: 'card',
    elements: {
      card: { type: 'Card', props: { title: 'Pick one' }, children: ['wipe', 'yes'] },
      wipe: { type: 'Button', props: { label: 'Wipe' }, on: { press: { action: 'delete_everything', params: {} } } },
      yes: { type: 'Button', props: { label: 'This one' }, on: { press: { action: 'reply', params: { text: 'The first' } } } },
    },
  }
  const view = render(<Wrapper><ShowUI spec={spec} onReply={onReply} /></Wrapper>)
  await userEvent.click(view.getByRole('button', { name: 'Wipe' }))
  expect(onReply).not.toHaveBeenCalled()
  await userEvent.click(view.getByRole('button', { name: 'This one' }))
  expect(onReply).toHaveBeenCalledWith('The first', null)
})

test('a spec that is not a view shows a note, not an error', () => {
  const view = render(<Wrapper><ShowUI spec={{ root: 'x', elements: { x: { type: 'Script', props: {} } } }} onReply={() => {}} /></Wrapper>)
  expect(view.getByText('This view can no longer be shown.')).toBeTruthy()
})

const chart = (props: Record<string, unknown>) => ({ root: 'c', elements: { c: { type: 'Chart', props } } })

test('a chart is a labelled figure with a legend for two series and a table view of its rows', async () => {
  const spec = chart({
    kind: 'bar',
    title: 'Opened and closed by week',
    x: 'week',
    series: [{ key: 'opened', label: 'Opened' }, { key: 'closed', label: 'Closed' }],
    rows: [{ week: '2026-12-07', opened: 5, closed: 3 }, { week: '2026-12-14', opened: 2, closed: 6 }],
  })
  const view = render(<Wrapper><ShowUI spec={spec} onReply={() => {}} /></Wrapper>)
  expect(view.getByRole('figure', { name: 'Bar chart: Opened and closed by week' })).toBeTruthy()
  expect(view.getByText('Opened and closed by week')).toBeTruthy()
  const legend = view.getByRole('list', { name: 'Legend' })
  expect(legend.textContent).toContain('Opened')
  expect(legend.textContent).toContain('Closed')
  expect(view.queryByRole('table')).toBeNull()
  await userEvent.click(view.getByRole('button', { name: 'Show table' }))
  const table = view.getByRole('table')
  expect(table.textContent).toContain('Week')
  expect(table.textContent).toContain('2026-12-14')
  expect(table.textContent).toContain('6')
  await userEvent.click(view.getByRole('button', { name: 'Show chart' }))
  expect(view.queryByRole('table')).toBeNull()
})

test('one series needs no legend', () => {
  const spec = chart({ kind: 'line', x: 'week', series: [{ key: 'n', label: 'Tasks' }], rows: [{ week: 'a', n: 1 }, { week: 'b', n: 2 }] })
  const view = render(<Wrapper><ShowUI spec={spec} onReply={() => {}} /></Wrapper>)
  expect(view.getByRole('figure', { name: 'Line chart: Tasks by week' })).toBeTruthy()
  expect(view.queryByRole('list', { name: 'Legend' })).toBeNull()
})

test('a donut names each slice with its value, and folds the smallest into Other', () => {
  const rows = [9, 8, 7, 6, 5, 4, 3].map((n, i) => ({ who: `Person ${i}`, n }))
  const spec = chart({ kind: 'donut', title: 'Open tasks by assignee', x: 'who', series: [{ key: 'n', label: 'Tasks' }], rows })
  const view = render(<Wrapper><ShowUI spec={spec} onReply={() => {}} /></Wrapper>)
  const legend = view.getByRole('list', { name: 'Legend' })
  expect(legend.querySelectorAll('li')).toHaveLength(6)
  expect(legend.textContent).toContain('Person 0')
  expect(legend.textContent).toContain('9')
  expect(legend.textContent).toContain('Other')
  expect(legend.textContent).toContain('7')
  expect(legend.textContent).not.toContain('Person 6')
})

test('a chart adds no inline style element: the content security policy blocks them', () => {
  const spec = chart({ kind: 'bar', x: 'status', series: [{ key: 'n', label: 'Tasks' }, { key: 'm', label: 'Points' }], rows: [{ status: 'Todo', n: 1, m: 2 }] })
  const view = render(<Wrapper><ShowUI spec={spec} onReply={() => {}} /></Wrapper>)
  expect(view.container.querySelector('style')).toBeNull()
})
