import { afterEach, expect, test } from 'bun:test'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, waitFor } from '@testing-library/react'
import { render } from '@/test/render'
import userEvent from '@testing-library/user-event'
import { useEffect, useState, type ReactNode } from 'react'
import { MemoryRouter, useLocation } from 'react-router'
import { useCommand } from '@/shortcuts/useCommand'
import { queryKeys } from '@/api/queryKeys'
import { chatKeys } from '@/features/chat/api/keys'
import { chatEnabled } from './productNavigation'
import { WorkspaceProvider } from '@/features/workspaces/WorkspaceProvider'
import { CommandPalette } from './CommandPalette'

const PLACEHOLDER = /^Search tasks/
const SHIP_IT = {
  id: 'task-ship-it', number: 12, workspace_id: 'workspace-1', project_id: 'project-1', status_id: 'todo', title: 'Ship the invite flow',
  description: '', position: 0, priority: 'none', assignee_ids: [], creator_id: 'user-1', label_ids: [],
  created_at: '2026-09-05T10:00:00Z', updated_at: '2026-09-05T10:00:00Z', version: 1,
}
const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
})

function Location() {
  const location = useLocation()
  return <output data-testid="location">{location.pathname}</output>
}

let searches: { q: string; section: string | null }[] = []
let recentItems: unknown[] = []
let corrected: string | null = null
/** A tab's search that has not answered yet: its request waits until the test lets it go. */
let heldSection: { section: string; release: () => void } | null = null
/** Filters the server offers for a query that has "from sam". */
const SAM = { label: 'From Sam Lee', token: 'from:sam@acme.test' }

const TASK_HIT = {
  kind: 'task', id: 'task-ship-it', project_id: 'project-1', project_key: 'ENG', project_name: 'Engineering', number: 12,
  title: 'Ship the invite flow', status_id: 'todo', title_highlights: [], snippet: '', snippet_highlights: [], updated_at: 0,
}
const PAGE_HITS = [
  {
    kind: 'page', id: 'page-handbook', parent_id: null, teamspace_id: 'teamspace-1', private: false, title: 'Team handbook', icon: null,
    snippet: 'How we onboard new people', snippet_highlights: [{ start: 7, end: 14 }], title_highlights: [], database_title: null,
  },
  {
    kind: 'page', id: 'page-diary', parent_id: null, teamspace_id: null, private: true, title: 'Onboarding diary', icon: null,
    snippet: 'My <b>onboard</b> notes', snippet_highlights: [{ start: 6, end: 13 }], title_highlights: [{ start: 0, end: 10 }], database_title: null,
  },
  {
    kind: 'page', id: 'row-paper', parent_id: 'db-research', teamspace_id: 'teamspace-1', private: false, title: 'Onboard paper', icon: null,
    snippet: 'Status: Onboarding', snippet_highlights: [{ start: 8, end: 18 }], title_highlights: [{ start: 0, end: 7 }], database_title: 'Research',
  },
]
const MAIL_HIT = {
  kind: 'mail', id: 'thread-1', mailbox_id: 'mailbox-1', subject: 'Invite for Acme', snippet: 'Here is the invite', from: [{ name: 'Sam', address: 'sam@acme.test' }],
  last_message_at: '2026-10-28T10:00:00Z', last_sent_at: null, message_count: 1, unread: false, starred: false, labels: [], has_attachments: false,
  folder: 'inbox', sent_to: [], sent_to_more: 0,
}
const CHANNEL_HIT = { kind: 'conversation', id: 'c-general', conversation_kind: 'public', name: 'general', topic: 'Company news', member_ids: [], member_names: [], last_message_at: null }

/** What the server finds for `q` in `section` (`null`: all). */
function answer(q: string, section: string | null) {
  const words = q.toLowerCase()
  const sections = []
  const wants = (kind: string) => section === null || section === kind
  if (wants('tasks') && /invite|onboard|eng-12|ship/.test(words)) sections.push({ kind: 'tasks', total: 1, more: false, items: [TASK_HIT] })
  if (wants('docs') && /onboard|eng-12/.test(words)) sections.push({ kind: 'docs', total: 3, more: false, items: PAGE_HITS })
  if (wants('chat') && /gen|in:#general/.test(words)) sections.push({ kind: 'chat', total: 1, more: false, items: [CHANNEL_HIT] })
  if (wants('mail') && /invite/.test(words)) sections.push({ kind: 'mail', total: 1, more: false, items: [MAIL_HIT] })
  const at = words.indexOf('from sam')
  const suggestions = at >= 0 ? [{ ...SAM, replace: { start: at, end: at + 'from sam'.length } }] : []
  return { top: [], sections, corrected, partial: false, suggestions }
}

const ran: string[] = []
/** Commands of the page in view, mounted before the palette opens as in the app. */
function PageCommands({ target, children }: { target: boolean; children: ReactNode }) {
  useCommand('task.create', () => void ran.push('create'))
  useCommand('task.setStatus', () => void ran.push('status'), { available: () => target })
  useCommand('nav.inbox', () => {})
  const [ready, setReady] = useState(false)
  useEffect(() => setReady(true), [])
  return ready ? children : null
}

function setup(onClose = () => {}, target = false, path = '/tasks', mail = true) {
  searches = []
  corrected = null
  window.localStorage.clear()
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } })
  client.setQueryData(chatKeys.conversations('workspace-1'), [
    { id: 'c-general', kind: 'public', name: 'general', topic: 'Company news', memberIds: [], isMember: true, archived: false },
  ])
  client.setQueryData(queryKeys.authOptions, { mail_enabled: mail })
  client.setQueryData(queryKeys.workspaces, [
    { id: 'workspace-1', name: 'Alpha', role: 'owner', permissions: [], version: 1 },
  ])
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = String(input instanceof Request ? input.url : input)
    const parsed = new URL(url)
    if (url.includes('/statuses')) {
      return Response.json({ items: [{ id: 'todo', project_id: 'project-1', name: 'Todo', description: '', color: '#888', category: 'unstarted', position: 0, version: 1 }], next_cursor: null })
    }
    if (parsed.pathname.endsWith('/search')) {
      const q = parsed.searchParams.get('q') ?? ''
      const section = parsed.searchParams.get('section')
      searches.push({ q, section })
      if (heldSection && section === heldSection.section) {
        const held = heldSection
        await new Promise<void>((resolve) => { held.release = resolve })
      }
      return Response.json(answer(q, section))
    }
    if (parsed.pathname.endsWith('/search/recent')) return Response.json({ items: recentItems })
    if (url.includes('/teamspaces')) {
      return Response.json({ items: [{ id: 'teamspace-1', workspace_id: 'workspace-1', name: 'General', icon: null, position: 0, version: 1, is_default: true, created_at: '2026-09-05T10:00:00Z', updated_at: '2026-09-05T10:00:00Z' }] })
    }
    if (/\/tasks\/task-ship-it$/.test(parsed.pathname)) return Response.json(SHIP_IT)
    return new Response('not found', { status: 404 })
  }) as unknown as typeof fetch
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[`${path}?workspace=workspace-1`]}>
        <WorkspaceProvider>
          <PageCommands target={target}><CommandPalette onClose={onClose} /></PageCommands>
          <Location />
        </WorkspaceProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

test('command palette never advertises disabled products or mock store titles', async () => {
  const view = setup()
  await waitFor(() => expect(view.getByPlaceholderText(PLACEHOLDER)).toBeTruthy())

  const labels = view.getAllByRole('option').map((option) => option.textContent ?? '')
  for (const forbidden of ['Go to Direct Messages', 'Infrastructure', 'Proxy issue', '#general']) {
    expect(labels.some((label) => label.includes(forbidden))).toBe(false)
  }
})

test('searching a live task opens it in the active workspace', async () => {
  const closed: string[] = []
  const view = setup(() => closed.push('closed'))
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, 'invite')
  const task = await view.findByRole('option', { name: /Ship the invite flow/ })
  expect(view.queryByRole('option', { name: /Go to Home/ })).toBeNull()
  fireEvent.click(task)
  expect(closed).toEqual(['closed'])
  expect(view.getByTestId('location').textContent).toBe('/tasks/ENG-12')
})

test('empty search shows enabled navigation and Escape closes the palette', async () => {
  let closed = 0
  const view = setup(() => { closed += 1 })
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  expect(view.getByRole('option', { name: /Go to Tasks/ })).toBeTruthy()
  expect(view.getByRole('option', { name: /Go to Settings/ })).toBeTruthy()
  expect(view.getByRole('option', { name: /Go to Mail/ })).toBeTruthy()
  fireEvent.keyDown(input, { key: 'Escape' })
  expect(closed).toBe(1)
})

test('the palette offers no Go to Mail while Mail is off for the server', async () => {
  const view = setup(() => {}, false, '/tasks', false)
  await view.findByPlaceholderText(PLACEHOLDER)
  expect(view.getByRole('option', { name: /Go to Tasks/ })).toBeTruthy()
  expect(view.queryByRole('option', { name: /Go to Mail/ })).toBeNull()
})

test('unknown search terms show an empty state', async () => {
  const view = setup()
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, 'zzzz-no-such-item')
  expect(await view.findByText(/No results for/)).toBeTruthy()
  expect(view.getByText(/zzzz-no-such-item/)).toBeTruthy()
})

test('Enter opens the highlighted navigation result', async () => {
  let closed = 0
  const view = setup(() => { closed += 1 })
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, 'settings')
  expect(await view.findByRole('option', { name: /Go to Settings/ })).toBeTruthy()
  expect(view.queryByRole('option', { name: /Go to Home/ })).toBeNull()
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(closed).toBe(1)
  expect(view.getByTestId('location').textContent).toBe('/settings')
})

test('docs are reachable from the palette', async () => {
  let closed = 0
  const view = setup(() => { closed += 1 })
  await view.findByPlaceholderText(PLACEHOLDER)
  fireEvent.click(view.getByRole('option', { name: /Go to Docs/ }))
  expect(closed).toBe(1)
  expect(view.getByTestId('location').textContent).toBe('/docs')
})

test('search runs only for a non-empty query and opens the page', async () => {
  const view = setup()
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await new Promise((resolve) => setTimeout(resolve, 300))
  expect(searches).toEqual([])

  await userEvent.type(input, 'onboard')
  const page = await view.findByRole('option', { name: /Team handbook/ }, { timeout: 2000 })
  // Debounced: one request for the settled query, not one per keystroke.
  expect(searches).toEqual([{ q: 'onboard', section: null }])
  // The secondary text names the page's space.
  await waitFor(() => expect(page.textContent).toContain('General'))
  expect(view.getByRole('option', { name: /Onboarding diary/ }).textContent).toContain('Private')
  // A row names its database, and a row found by a property value shows it.
  const row = view.getByRole('option', { name: /Onboard paper/ })
  expect(row.textContent).toContain('Row · Research')
  expect(row.querySelector('[data-snippet]')!.textContent).toBe('Status: Onboarding')
  fireEvent.click(page)
  expect(view.getByTestId('location').textContent).toBe('/docs/page-handbook')
})

test('typing another key keeps the current hits until the new search answers', async () => {
  const view = setup()
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, 'onboard')
  await view.findByRole('option', { name: /Team handbook/ }, { timeout: 2000 })
  await view.findByRole('option', { name: /Ship the invite flow/ })

  await userEvent.type(input, 'i')
  // the debounced searches have not run yet: the last hits stay instead of blinking out
  expect(view.queryByRole('option', { name: /Team handbook/ })).not.toBeNull()
  expect(view.queryByRole('option', { name: /Ship the invite flow/ })).not.toBeNull()
  // one search per pause, not one per key
  await waitFor(() => expect(searches.map((search) => search.q)).toEqual(['onboard', 'onboardi']))
})

test('page hits show the snippet with the matched words in bold, as text', async () => {
  const view = setup()
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, 'onboard')
  const handbook = await view.findByRole('option', { name: /Team handbook/ }, { timeout: 2000 })
  const snippet = handbook.querySelector('[data-snippet]')!
  expect(snippet.textContent).toBe('How we onboard new people')
  expect([...snippet.querySelectorAll('strong')].map((node) => node.textContent)).toEqual(['onboard'])

  const diary = view.getByRole('option', { name: /Onboarding diary/ })
  expect([...diary.querySelectorAll('strong')].map((node) => node.textContent)).toEqual(['Onboarding', 'onboard'])
  // Markup in page text stays text.
  expect(diary.querySelector('[data-snippet]')!.textContent).toBe('My <b>onboard</b> notes')
  expect(diary.querySelector('b')).toBeNull()
})

test('an empty query lists what was opened last, of every kind; typing hides it; a tab keeps its kind', async () => {
  recentItems = [
    { kind: 'page', id: 'page-roadmap', parent_id: null, teamspace_id: 'teamspace-1', private: false, title: 'Roadmap', icon: null, snippet: '', snippet_highlights: [], title_highlights: [], database_title: null },
    { kind: 'task', id: 'task-ship-it', project_id: 'project-1', project_key: 'ENG', project_name: 'Engineering', number: 7, title: 'Ship it', status_id: 'todo', title_highlights: [], snippet: '', snippet_highlights: [], updated_at: 0 },
    { kind: 'page', id: 'page-notes', parent_id: null, teamspace_id: null, private: true, title: '', icon: null, snippet: '', snippet_highlights: [], title_highlights: [], database_title: null },
  ]
  try {
    const view = setup()
    const input = await view.findByPlaceholderText(PLACEHOLDER)
    const roadmap = await view.findByRole('option', { name: /Roadmap/ })
    const group = roadmap.closest('[data-section=recent]')!
    expect(group.textContent).toContain('Recent')
    expect([...group.querySelectorAll('[role=option]')].map((option) => option.textContent)).toEqual([
      expect.stringContaining('Roadmap'),
      expect.stringContaining('Ship it'),
      expect.stringContaining('Untitled'),
    ])
    // Navigation stays below, shortened.
    expect(view.getByRole('option', { name: /Go to Tasks/ })).toBeTruthy()

    await userEvent.type(input, 'settings')
    await view.findByRole('option', { name: /Go to Settings/ })
    expect(view.container.ownerDocument.querySelector('[data-section=recent]')).toBeNull()
    await userEvent.type(input, '{Backspace}'.repeat('settings'.length))

    // In the Tasks tab, only the tasks opened last.
    await userEvent.type(input, 'tasks:')
    await waitFor(() => expect(view.container.ownerDocument.querySelector('[data-scope=tasks]')).not.toBeNull())
    const scoped = (await view.findByRole('option', { name: /Ship it/ })).closest('[data-section=recent]')!
    expect(scoped.querySelectorAll('[role=option]')).toHaveLength(1)
    fireEvent.click(view.getByRole('option', { name: /Ship it/ }))
    expect(view.getByTestId('location').textContent).toBe('/tasks/ENG-7')
  } finally {
    recentItems = []
  }
})

test('a task command is listed only while there is a task to act on', async () => {
  const without = setup()
  await without.findByPlaceholderText(PLACEHOLDER)
  expect(without.queryByRole('option', { name: /Change status/ })).toBeNull()
  without.unmount()

  let closed = 0
  ran.length = 0
  const view = setup(() => { closed += 1 }, true)
  fireEvent.click(await view.findByRole('option', { name: /Change status/ }))
  expect(closed).toBe(1)
  await waitFor(() => expect(ran).toEqual(['status']))
})

test('a command is found by its name and runs after the palette closes', async () => {
  ran.length = 0
  const order: string[] = []
  const view = setup(() => order.push('closed'))
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, 'create')
  fireEvent.click(await view.findByRole('option', { name: /Create task/ }))
  await waitFor(() => expect(ran).toEqual(['create']))
  expect(order).toEqual(['closed'])
})

test('a navigation command with a shortcut shows its keys and opens its page', async () => {
  const view = setup()
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, 'activity')
  const activity = await view.findByRole('option', { name: /Go to Activity/ })
  expect([...activity.querySelectorAll('[data-slot=kbd]')].map((key) => key.textContent)).toEqual(['G', 'A'])
  fireEvent.click(activity)
  expect(view.getByTestId('location').textContent).toBe('/activity')
})

test('a task hit shows its ID, status and project, and a typed ID puts tasks first', async () => {
  const view = setup(() => {}, false, '/docs')
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, 'eng-12')
  const task = await view.findByRole('option', { name: /Ship the invite flow/ }, { timeout: 2000 })
  // the ID stands at the right edge and names the project on hover
  const id = task.querySelector('[data-meta] [title]')!
  expect(id.textContent).toBe('ENG-12')
  expect(id.getAttribute('title')).toBe('Engineering')
  expect(searches.map((search) => search.q)).toContain('eng-12')
  // in Docs, pages usually lead; an ID means the user wants the task
  await view.findByRole('option', { name: /Team handbook/ }, { timeout: 2000 })
  const sections = [...view.container.ownerDocument.querySelectorAll('[data-section]')].map((node) => node.getAttribute('data-section'))
  expect(sections.slice(0, 2)).toEqual(['tasks', 'docs'])
})

test('results of the part of the app in view come first', async () => {
  const view = setup(() => {}, false, '/docs')
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, 'onboard')
  await view.findByRole('option', { name: /Team handbook/ }, { timeout: 2000 })
  await view.findByRole('option', { name: /Ship the invite flow/ })
  const sections = [...view.container.ownerDocument.querySelectorAll('[data-section]')].map((node) => node.getAttribute('data-section'))
  expect(sections.slice(0, 2)).toEqual(['docs', 'tasks'])
})

test('a channel is found by "#name", as messages write it', async () => {
  if (!chatEnabled) return
  const view = setup()
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, '#gen')
  expect(await view.findByRole('option', { name: /general/ })).toBeTruthy()
})

test('another tab does not keep the rows of the tab that was left while its search loads', async () => {
  const view = setup()
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, 'invite')
  await view.findByRole('option', { name: /Ship the invite flow/ }, { timeout: 2000 })
  heldSection = { section: 'mail', release: () => {} }
  try {
    fireEvent.click(view.getByRole('tab', { name: 'Mail' }))
    await waitFor(() => expect(searches.at(-1)).toEqual({ q: 'invite', section: 'mail' }))
    // the task row is gone, so Enter cannot open it under the Mail tab
    expect(view.queryByRole('option', { name: /Ship the invite flow/ })).toBeNull()
    heldSection.release()
    await view.findByRole('option', { name: /Invite for Acme/ }, { timeout: 2000 })
  } finally {
    heldSection?.release()
    heldSection = null
  }
})

test('a tab word with a colon becomes a chip that searches that tab only', async () => {
  const view = setup()
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, 'mail:invite')
  expect(view.container.ownerDocument.querySelector('[data-scope=mail]')).not.toBeNull()
  expect((input as HTMLInputElement).value).toBe('invite')
  await view.findByRole('option', { name: /Invite for Acme/ }, { timeout: 2000 })
  await waitFor(() => expect(searches.at(-1)).toEqual({ q: 'invite', section: 'mail' }))
  // only mail: no tasks, and no navigation or commands
  expect(view.queryByRole('option', { name: /Ship the invite flow/ })).toBeNull()

  // Backspace at the start gives the words back as text, and they stay text
  fireEvent.keyDown(input, { key: 'ArrowLeft' })
  ;(input as HTMLInputElement).setSelectionRange(0, 0)
  fireEvent.keyDown(input, { key: 'Backspace' })
  expect(view.container.ownerDocument.querySelector('[data-scope]')).toBeNull()
  expect((input as HTMLInputElement).value).toBe('mail:invite')
})

test('the start of a tab name offers the tab, and Tab takes it', async () => {
  const view = setup()
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, 'ma')
  expect(view.container.ownerDocument.querySelector('[data-scope-hint=mail]')).not.toBeNull()
  fireEvent.keyDown(input, { key: 'Tab' })
  expect(view.container.ownerDocument.querySelector('[data-scope=mail]')).not.toBeNull()
  expect((input as HTMLInputElement).value).toBe('')
  // without a hint, Tab moves to the next tab
  fireEvent.keyDown(input, { key: 'Tab' })
  expect(view.container.ownerDocument.querySelector('[data-scope=people]')).not.toBeNull()
})

test('a tab word for a product that is off stays text', async () => {
  const view = setup(() => {}, false, '/tasks', false)
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, 'mail:x')
  expect(view.container.ownerDocument.querySelector('[data-scope]')).toBeNull()
  expect(view.queryByRole('tab', { name: 'Mail' })).toBeNull()
})

test('"#gen" offers its channel, and Tab searches that channel only', async () => {
  if (!chatEnabled) return
  const view = setup()
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, '#gen')
  expect(view.container.ownerDocument.querySelector('[data-scope-hint="in:#general"]')?.textContent).toContain('Search #general')
  fireEvent.keyDown(input, { key: 'Tab' })
  expect(view.container.ownerDocument.querySelector('[data-scope-chip=chat]')?.textContent).toBe('#general')
  expect((input as HTMLInputElement).value).toBe('')
  // with no words yet, the channel's newest messages come
  await waitFor(() => expect(searches.at(-1)).toEqual({ q: 'in:#general', section: 'chat' }))
  await userEvent.type(input, 'deploy')
  await waitFor(() => expect(searches.at(-1)).toEqual({ q: 'in:#general deploy', section: 'chat' }))
  // Backspace gives the words back
  ;(input as HTMLInputElement).setSelectionRange(0, 0)
  fireEvent.keyDown(input, { key: 'Backspace' })
  expect(view.container.ownerDocument.querySelector('[data-scope-chip]')).toBeNull()
  expect((input as HTMLInputElement).value).toBe('#gen deploy')
})

test('a filter the words may mean is offered, and taking it puts the filter word in their place', async () => {
  const view = setup()
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, 'invite from sam')
  const offer = await view.findByRole('option', { name: /From Sam Lee/ }, { timeout: 2000 })
  // nothing is filtered until it is taken
  expect(searches.at(-1)?.q).toBe('invite from sam')
  fireEvent.click(offer)
  expect((input as HTMLInputElement).value).toBe('invite from:sam@acme.test ')
  await waitFor(() => expect(searches.at(-1)?.q).toBe('invite from:sam@acme.test'))
})

test('results found by corrected words say so', async () => {
  const view = setup()
  corrected = 'invite'
  const input = await view.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, 'ivnite')
  const notice = await waitFor(() => {
    const node = view.container.ownerDocument.querySelector('[data-corrected]')
    if (!node) throw new Error('no notice yet')
    return node
  })
  expect(notice.textContent).toBe('Showing results for invite')
})

test('the preview shows the selected result once the selection rests', async () => {
  const shown = setup()
  // the palette reads the choice when it opens, after the page's commands mount
  window.localStorage.setItem('orbit.palette.preview', '1')
  const input = await shown.findByPlaceholderText(PLACEHOLDER)
  await userEvent.type(input, 'onboard')
  await shown.findByRole('option', { name: /Team handbook/ }, { timeout: 2000 })
  const preview = await waitFor(() => {
    const node = shown.container.ownerDocument.querySelector('[data-search-preview]')
    if (!node) throw new Error('no preview yet')
    return node
  })
  await waitFor(() => expect(preview.textContent).toContain('Ship the invite flow'))
})
