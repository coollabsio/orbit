import { afterEach, beforeAll, expect, test } from 'bun:test'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, fireEvent, render, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Route, Routes, useLocation } from 'react-router'
import { Toaster } from 'sonner'
import type { DatabaseQueryBody, DatabaseRow, Page, PageSummary, Teamspace, WorkspaceRole } from '@orbit/api/generated/types.gen'
import { queryKeys } from '@/api/queryKeys'
import { ConfirmationModalHost } from '@/components/common/ConfirmationModal'
import { WorkspaceProvider } from '@/features/workspaces/WorkspaceProvider'
import { toSummary } from '@/features/docs/api/pages'
import type { CollabTarget } from '@orbit/editor/collab/target'
import { CollabConnectContext } from '@/features/docs/collab/connection'
import { DocsPage } from './DocsPage'
import { PRINT_ATTR } from '@/features/docs/pageExport'
import { answerDetail, answerQuery, answerRow, type TestDatabase } from '@/test/databaseServer'
import { fakeCollab, fragmentText, type FakeCollab } from '@/test/fakeCollab'
import { waitForAbsence } from '@/test/waitForAbsence'
import { testWorkspace } from '@/test/workspace'

beforeAll(() => {
  // BlockNote warns about mobile keyboards without this viewport flag (index.html sets it in the app).
  const meta = document.createElement('meta')
  meta.name = 'viewport'
  meta.content = 'width=device-width, initial-scale=1, interactive-widget=resizes-content'
  document.head.append(meta)
})

const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
})

const summary = (id: string, parent_id: string | null, position: number, title = id): PageSummary => ({
  id, parent_id, teamspace_id: 'teamspace-1', private: false, kind: 'page', position, title, icon: null, version: 1,
  updated_at: '2026-09-25T10:00:00Z',
})

const teamspace = (id: string, name: string, position: number, is_default = position === 0): Teamspace => ({
  id, workspace_id: 'workspace-1', project_id: null, name, icon: null, position, version: 1, is_default,
  created_at: '2026-09-25T10:00:00Z', updated_at: '2026-09-25T10:00:00Z',
})

const defaultTeamspaces = [teamspace('teamspace-1', 'General', 0)]

const fullPage = (id: string, patch: Partial<Page> = {}): Page => ({
  ...summary(id, null, 0), database_id: null, workspace_id: 'workspace-1', cover_url: null, cover_position: null, content: [],
  creator_id: 'user-1', updated_by: 'user-1', created_at: '2026-09-25T10:00:00Z', deleted_at: null, collab_epoch: 'epoch-1',
  full_width: false, locked_at: null, locked_by: null, updated_by_user: { id: 'user-1', display_name: 'Ada' },
  ...patch,
})

const problem = (status: number, code: string, extra: Record<string, unknown> = {}) =>
  Response.json(
    { type: 'about:blank', title: 'Problem', status, code, detail: code, instance: '/pages', request_id: 'request-1', ...extra },
    { status, headers: { 'content-type': 'application/problem+json' } },
  )

type Call = { method: string; path: string; search: string; body: Record<string, unknown> | undefined }
type Handler = (call: Call) => Response | Promise<Response> | undefined

function Location() {
  const location = useLocation()
  return (
    <>
      <output data-testid="location">{location.pathname}</output>
      <output data-testid="location-search">{location.search}</output>
    </>
  )
}

interface SetupOptions {
  /** What the collab server holds per page (default: an empty page). */
  content?: (target: CollabTarget) => unknown[]
  collab?: FakeCollab
  /** Renders the toasts, for tests that read them. */
  toasts?: boolean
}

function setup(path: string, handler: Handler, role: WorkspaceRole = 'owner', options: SetupOptions = {}) {
  const collab = options.collab ?? fakeCollab({ content: options.content })
  window.localStorage.clear()
  const calls: Call[] = []
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const request = input as Request
    const url = new URL(request.url)
    const text = await request.text()
    const call: Call = { method: request.method, path: url.pathname.replace('/api/v1/workspaces/workspace-1', ''), search: url.search, body: text ? JSON.parse(text) : undefined }
    calls.push(call)
    const response = handler(call)
    if (response) return response
    if (call.method === 'GET' && call.path === '/teamspaces') return Response.json({ items: defaultTeamspaces })
    return problem(404, 'not_found')
  }) as unknown as typeof fetch
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity }, mutations: { retry: false } } })
  client.setQueryData(queryKeys.workspaces, [testWorkspace(role, { name: 'Alpha' })])
  const view = render(
    <QueryClientProvider client={client}>
      <CollabConnectContext value={collab.connect}>
        <MemoryRouter initialEntries={[`${path}${path.includes('?') ? '&' : '?'}workspace=workspace-1`]}>
          <ConfirmationModalHost />
          <WorkspaceProvider>
            <Routes>
              <Route path="docs/trash" element={<DocsPage view="trash" />} />
              <Route path="docs/:pageId?" element={<DocsPage />} />
            </Routes>
          </WorkspaceProvider>
          <Location />
          {options.toasts ? <Toaster /> : null}
        </MemoryRouter>
      </CollabConnectContext>
    </QueryClientProvider>,
  )
  return { view, calls, client, collab }
}

const location = (view: ReturnType<typeof render>) => view.getByTestId('location').textContent
const search = (view: ReturnType<typeof render>) => view.getByTestId('location-search').textContent

/** The editor mounts after the collaborative document's first sync. */
/** Empties the title through its real onChange (this needs the DOM registered before react-dom loads, see `test/dom.ts`). */
function clearTitle(title: HTMLInputElement) {
  fireEvent.change(title, { target: { value: '' } })
}

async function editorMounted(view: ReturnType<typeof render>) {
  await waitFor(() => {
    // The read-only preview before the first sync does not count.
    if (!view.container.querySelector('.bn-editor') || view.queryByTestId('editor-preview')) throw new Error('editor not mounted yet')
  }, { timeout: 4000 })
}

test('/docs without pages shows "Create your first page" and creating opens the new page', async () => {
  const { view, calls } = setup('/docs', (call) => {
    if (call.method === 'GET' && call.path === '/pages') return Response.json({ items: [] })
    if (call.method === 'POST' && call.path === '/pages') return Response.json(fullPage('fresh'), { status: 201 })
    if (call.path === '/pages/fresh') return Response.json(fullPage('fresh'))
  })
  expect(await view.findByText('Create your first page')).toBeTruthy()
  fireEvent.click(view.getByRole('button', { name: 'Create page' }))
  await waitFor(() => expect(location(view)).toBe('/docs/fresh'))
  expect(calls.find((call) => call.method === 'POST')?.body).toEqual({})
})

test('/docs opens the first root page, whose tree renders untitled pages as "Untitled"', async () => {
  const { view } = setup('/docs', (call) => {
    if (call.path === '/pages') return Response.json({ items: [summary('second', null, 1, 'Second'), summary('first', null, 0, '')] })
    if (call.path === '/pages/first') return Response.json(fullPage('first', { title: '' }))
  })
  await waitFor(() => expect(location(view)).toBe('/docs/first'))
  const title = (await view.findByLabelText('Page title')) as HTMLInputElement
  expect(title.value).toBe('')
  expect(title.placeholder).toBe('Untitled')
  const tree = view.getByRole('tree', { name: 'Pages' })
  expect(tree.textContent).toContain('Untitled')
  expect(tree.textContent).toContain('Second')
})

test('a missing or trashed page shows a message with a way back', async () => {
  const { view } = setup('/docs/gone', (call) => {
    if (call.path === '/pages') return Response.json({ items: [summary('first', null, 0)] })
    if (call.path === '/pages/gone') return problem(404, 'page_not_found')
  })
  expect(await view.findByText('Page not found')).toBeTruthy()
  fireEvent.click(view.getByRole('link', { name: 'Back to Docs' }))
  await waitFor(() => expect(location(view)).not.toBe('/docs/gone'))
})

test('title edits autosave after the debounce with expected_version, and the tree follows the title', async () => {
  let version = 1
  const { view, calls } = setup('/docs/first', (call) => {
    if (call.path === '/pages') return Response.json({ items: [summary('first', null, 0, 'Draft')] })
    if (call.path === '/pages/first' && call.method === 'GET') return Response.json(fullPage('first', { title: 'Draft' }))
    if (call.path === '/pages/first' && call.method === 'PATCH') {
      version += 1
      return Response.json(fullPage('first', { title: String(call.body?.title), version }))
    }
  })
  const title = (await view.findByLabelText('Page title')) as HTMLInputElement
  await editorMounted(view)
  clearTitle(title)
  await userEvent.type(title, 'Roadmap Q4')
  await waitFor(() => expect(view.getByRole('tree').textContent).toContain('Roadmap Q4'))
  expect(calls.filter((call) => call.method === 'PATCH')).toHaveLength(0)

  await waitFor(() => expect(view.container.querySelector('[data-save-status="saved"]')).toBeTruthy(), { timeout: 3000 })
  const patches = calls.filter((call) => call.method === 'PATCH')
  expect(patches).toHaveLength(1)
  expect(patches[0].body).toEqual({ title: 'Roadmap Q4', expected_version: 1 })

  // Blur flushes the next edit without waiting for the debounce, on top of the returned version.
  await userEvent.type(title, ' final')
  fireEvent.blur(title)
  await waitFor(() => expect(calls.filter((call) => call.method === 'PATCH')).toHaveLength(2))
  expect(calls.filter((call) => call.method === 'PATCH')[1].body).toEqual({ title: 'Roadmap Q4 final', expected_version: 2 })
})

test('a 409 shows the conflict banner; Overwrite re-sends the local page on the current version', async () => {
  const { view, calls } = setup('/docs/first', (call) => {
    if (call.path === '/pages') return Response.json({ items: [summary('first', null, 0, 'Draft')] })
    if (call.path === '/pages/first' && call.method === 'GET') return Response.json(fullPage('first', { title: 'Draft' }))
    if (call.path === '/pages/first' && call.method === 'PATCH') {
      if (call.body?.expected_version === 1) {
        return problem(409, 'conflict', { conflict: { current_version: 4, refresh: '/pages/first', current: fullPage('first', { title: 'Theirs', version: 4 }) } })
      }
      return Response.json(fullPage('first', { title: String(call.body?.title), version: 5 }))
    }
  })
  const title = (await view.findByLabelText('Page title')) as HTMLInputElement
  await editorMounted(view)
  clearTitle(title)
  await userEvent.type(title, 'Mine')
  fireEvent.blur(title)

  const banner = await view.findByRole('alert')
  expect(banner.textContent).toContain('changed somewhere else')
  expect(view.container.querySelector('[data-save-status="conflict"]')?.textContent).toContain('Conflict')

  await act(async () => {
    fireEvent.click(view.getByRole('button', { name: 'Overwrite' }))
  })
  await waitFor(() => expect(view.container.querySelector('[data-save-status="saved"]')).toBeTruthy())
  const last = calls.filter((call) => call.method === 'PATCH').at(-1)!
  expect(last.body).toMatchObject({ title: 'Mine', expected_version: 4, icon: null, cover_url: null, cover_position: null })
  expect(view.queryByRole('alert')).toBeNull()
})

test('a 409 then Reload page discards local edits and shows the server page', async () => {
  let reads = 0
  const { view } = setup('/docs/first', (call) => {
    if (call.path === '/pages') return Response.json({ items: [summary('first', null, 0, 'Draft')] })
    if (call.path === '/pages/first' && call.method === 'GET') {
      reads += 1
      return Response.json(reads === 1 ? fullPage('first', { title: 'Draft', version: 4 }) : fullPage('first', { title: 'Theirs', version: 5 }))
    }
    // Another tab saved first: our save is stale even though we loaded version 4.
    if (call.path === '/pages/first' && call.method === 'PATCH') return problem(409, 'conflict', { conflict: { current_version: 5 } })
  })
  const title = (await view.findByLabelText('Page title')) as HTMLInputElement
  expect(title.value).toBe('Draft')
  clearTitle(title)
  await userEvent.type(title, 'Mine')
  fireEvent.blur(title)
  await view.findByRole('alert')
  await act(async () => {
    fireEvent.click(view.getByRole('button', { name: 'Reload page' }))
  })
  await waitFor(() => expect(title.value).toBe('Theirs'))
  expect(view.queryByRole('alert')).toBeNull()
})

test('the trash view lists trashed pages and restores them', async () => {
  const { view, calls } = setup('/docs/trash', (call) => {
    if (call.path === '/pages') return Response.json({ items: [] })
    if (call.path === '/pages/trash') {
      return Response.json({ items: [{ ...summary('old', null, 0, 'Old notes'), version: 3, can_purge: true, deleted_at: '2026-09-25T09:00:00Z' }] })
    }
    if (call.path === '/pages/old/restore') return Response.json(fullPage('old', { title: 'Old notes', version: 4 }))
  })
  expect(await view.findByText('Old notes')).toBeTruthy()
  // Each row names the space the page will come back to.
  await waitFor(() => expect(view.container.querySelector('[data-space-label]')?.textContent).toBe('General'))
  fireEvent.click(view.getByRole('button', { name: 'Restore' }))
  await waitFor(() => expect(calls.some((call) => call.path === '/pages/old/restore')).toBeTrue())
  expect(calls.find((call) => call.path === '/pages/old/restore')?.body).toEqual({ expected_version: 3 })
})

const ROW_LIMIT_TOAST = 'This database has the most rows it can hold (50,000).'

test('restoring a row into a database at its 5,000-row cap says so', async () => {
  const { view } = setup(
    '/docs/trash',
    (call) => {
      if (call.path === '/pages') return Response.json({ items: [] })
      if (call.path === '/pages/trash') {
        return Response.json({ items: [{ ...summary('row', 'db', 0, 'Paper'), version: 3, can_purge: true, deleted_at: '2026-09-25T09:00:00Z' }] })
      }
      if (call.path === '/pages/row/restore') return problem(409, 'database_row_limit')
    },
    'owner',
    { toasts: true },
  )
  const shown = () => view.queryAllByText(ROW_LIMIT_TOAST).length
  const before = shown()
  fireEvent.click(await view.findByRole('button', { name: 'Restore' }))
  await waitFor(() => expect(shown()).toBe(before + 1))
})

const privatePage = (id: string, position: number, title = id): PageSummary => ({ ...summary(id, null, position, title), teamspace_id: null, private: true })

test('/docs lands on the default teamspace first, then private pages, then other teamspaces', async () => {
  const both = setup('/docs', (call) => {
    if (call.path === '/pages') return Response.json({ items: [privatePage('mine', 0), summary('team', null, 0)] })
    if (call.path === '/teamspaces') return Response.json({ items: [teamspace('teamspace-0', 'Design', 0, false), teamspace('teamspace-1', 'General', 1, true)] })
    if (call.path === '/pages/team') return Response.json(fullPage('team'))
  })
  await waitFor(() => expect(location(both.view)).toBe('/docs/team'))
  both.view.unmount()

  const privateFirst = setup('/docs', (call) => {
    if (call.path === '/pages') return Response.json({ items: [{ ...summary('other', null, 0), teamspace_id: 'teamspace-2' }, privatePage('mine', 0)] })
    if (call.path === '/teamspaces') return Response.json({ items: [teamspace('teamspace-1', 'General', 0), teamspace('teamspace-2', 'Ops', 1)] })
    if (call.path === '/pages/mine') return Response.json(fullPage('mine', { teamspace_id: null, private: true }))
  })
  await waitFor(() => expect(location(privateFirst.view)).toBe('/docs/mine'))
})

test('without any page the sidebar still offers the sections, and the empty state creates in the default teamspace', async () => {
  const { view } = setup('/docs', (call) => {
    if (call.method === 'GET' && call.path === '/pages') return Response.json({ items: [] })
  })
  expect(await view.findByText('Create your first page')).toBeTruthy()
  expect(view.getByRole('group', { name: 'General' }).textContent).toContain('No pages inside')
  expect(view.getByRole('group', { name: 'Private' }).textContent).toContain('No pages inside')
  expect(view.getByRole('button', { name: 'Add private page' })).toBeTruthy()
})

test('the page header shows the space and "Move to" moves the page to the end of another space', async () => {
  let moved = false
  const movedPage = fullPage('team', { title: 'Plan', teamspace_id: null, private: true, position: 1, version: 2 })
  const { view, calls } = setup('/docs/team', (call) => {
    if (call.path === '/pages') return Response.json({ items: [moved ? toSummary(movedPage) : summary('team', null, 0, 'Plan'), privatePage('mine', 0)] })
    if (call.path === '/pages/team' && call.method === 'GET') return Response.json(moved ? movedPage : fullPage('team', { title: 'Plan' }))
    if (call.path === '/pages/team/move') {
      moved = true
      return Response.json(movedPage)
    }
  }, 'member')
  const path = await view.findByRole('navigation', { name: 'Page path' })
  await waitFor(() => expect(path.textContent).toContain('General'))
  fireEvent.click(within(view.container.querySelector('section:last-of-type') as HTMLElement).getAllByRole('button', { name: 'Page options' }).at(-1)!)
  const current = await view.findByRole('menuitem', { name: /General/ })
  expect(current.getAttribute('aria-disabled') ?? current.getAttribute('data-disabled')).not.toBeNull()
  await userEvent.click(await view.findByRole('menuitem', { name: /Private/ }))
  await waitFor(() => expect(calls.some((call) => call.path === '/pages/team/move')).toBeTrue())
  expect(calls.find((call) => call.path === '/pages/team/move')?.body).toEqual({ expected_version: 1, parent_id: null, position: 1, private: true })
  await waitFor(() => expect(path.textContent).toContain('Private'))
})

const favoriteEntry = (page_id: string, position: number, title: string, database?: { id: string; title: string }) => ({
  page_id, position, title, icon: null, kind: 'page', database_id: database?.id ?? null, database_title: database?.title ?? null,
})

test('the header star and the page menu add and remove the page from favorites', async () => {
  let favorites: string[] = []
  const { view, calls } = setup('/docs/first', (call) => {
    if (call.path === '/pages') return Response.json({ items: [summary('first', null, 0, 'Plan')] })
    if (call.path === '/pages/first' && call.method === 'GET') return Response.json(fullPage('first', { title: 'Plan' }))
    if (call.path === '/pages/favorites') return Response.json({ items: favorites.map((page_id, position) => favoriteEntry(page_id, position, 'Plan')) })
    if (call.path === '/pages/first/favorite' && call.method === 'PUT') {
      favorites = ['first']
      return Response.json(favoriteEntry('first', 0, 'Plan'))
    }
    if (call.path === '/pages/first/favorite' && call.method === 'DELETE') {
      favorites = []
      return new Response(null, { status: 204 })
    }
  })
  const star = await view.findByRole('button', { name: 'Add to favorites' })
  await waitFor(() => expect(star.hasAttribute('disabled')).toBeFalse())
  expect(star.getAttribute('aria-pressed')).toBe('false')
  expect(view.queryByRole('group', { name: 'Favorites' })).toBeNull()

  fireEvent.click(star)
  await waitFor(() => expect(calls.some((call) => call.method === 'PUT' && call.path === '/pages/first/favorite')).toBeTrue())
  const pressed = await view.findByRole('button', { name: 'Remove from favorites' })
  expect(pressed.getAttribute('aria-pressed')).toBe('true')
  const section = await view.findByRole('group', { name: 'Favorites' })
  expect(section.textContent).toContain('Plan')

  fireEvent.click(within(view.container.querySelector('section:last-of-type') as HTMLElement).getAllByRole('button', { name: 'Page options' }).at(-1)!)
  await userEvent.click(await view.findByRole('menuitem', { name: 'Remove from favorites' }))
  await waitFor(() => expect(calls.some((call) => call.method === 'DELETE' && call.path === '/pages/first/favorite')).toBeTrue())
  expect((await view.findByRole('button', { name: 'Add to favorites' })).getAttribute('aria-pressed')).toBe('false')
  await waitForAbsence(() => view.queryByRole('group', { name: 'Favorites' }))
})

/** `canPurge` is the server's answer for the caller. */
const trashed = (page: PageSummary, canPurge: boolean, version = 3) => ({ ...page, version, can_purge: canPurge, deleted_at: '2026-09-25T09:00:00Z' })

test('pages the caller may purge offer "Delete forever"; the others offer only Restore', async () => {
  let purged = false
  const { view, calls } = setup('/docs/trash', (call) => {
    if (call.path === '/pages') return Response.json({ items: [] })
    if (call.path === '/pages/trash') {
      return Response.json({
        items: [trashed(summary('old', null, 0, 'Old notes'), false), ...(purged ? [] : [trashed(privatePage('diary', 0, 'Diary'), true)])],
      })
    }
    if (call.method === 'DELETE' && call.path === '/pages/diary/permanent') {
      purged = true
      return new Response(null, { status: 204 })
    }
  }, 'member')
  expect(await view.findByText('Old notes')).toBeTruthy()
  expect(view.queryByRole('button', { name: 'Delete “Old notes” forever' })).toBeNull()
  fireEvent.click(await view.findByRole('button', { name: 'Delete “Diary” forever' }))
  const dialog = await view.findByRole('dialog')
  expect(dialog.textContent).toContain('Delete “Diary” forever?')
  fireEvent.click(within(dialog).getByRole('button', { name: 'Delete forever' }))
  await waitFor(() => expect(calls.some((call) => call.method === 'DELETE')).toBeTrue())
  expect(calls.find((call) => call.method === 'DELETE')).toMatchObject({ path: '/pages/diary/permanent', search: '?expected_version=3' })
  await waitForAbsence(() => view.queryByText('Diary'))
  // Nothing left that a member may purge: no "Empty trash".
  await waitForAbsence(() => view.queryByRole('button', { name: 'Empty trash' }))
})

test('"Empty trash" confirms with the purgeable count and posts once', async () => {
  let emptied = false
  const { view, calls } = setup('/docs/trash', (call) => {
    if (call.path === '/pages') return Response.json({ items: [] })
    if (call.path === '/pages/trash') {
      return Response.json({ items: emptied ? [] : [trashed(summary('old', null, 0, 'Old notes'), true), trashed(privatePage('diary', 0, 'Diary'), true)] })
    }
    if (call.method === 'POST' && call.path === '/pages/trash/empty') {
      emptied = true
      return Response.json({ purged: 2 })
    }
  })
  expect(await view.findByRole('button', { name: 'Delete “Old notes” forever' })).toBeTruthy()
  fireEvent.click(view.getByRole('button', { name: 'Empty trash' }))
  const dialog = await view.findByRole('dialog')
  expect(dialog.textContent).toContain('2 pages and the sub-pages trashed with them will be deleted forever')
  fireEvent.click(within(dialog).getByRole('button', { name: 'Empty trash' }))
  await waitFor(() => expect(calls.filter((call) => call.path === '/pages/trash/empty')).toHaveLength(1))
  expect(await view.findByText('Trash is empty')).toBeTruthy()
})

test('"Duplicate with sub-pages" in the page menu copies the subtree and opens the copy', async () => {
  const { view, calls } = setup('/docs/first', (call) => {
    if (call.path === '/pages') return Response.json({ items: [summary('first', null, 0, 'Plan'), summary('child', 'first', 0, 'Child')] })
    if (call.path === '/pages/first' && call.method === 'GET') return Response.json(fullPage('first', { title: 'Plan' }))
    if (call.path === '/pages/first/duplicate') return Response.json(fullPage('copy', { title: 'Plan (copy)', position: 1 }), { status: 201 })
    if (call.path === '/pages/copy') return Response.json(fullPage('copy', { title: 'Plan (copy)', position: 1 }))
  })
  await view.findByLabelText('Page title')
  fireEvent.click(within(view.container.querySelector('section:last-of-type') as HTMLElement).getAllByRole('button', { name: 'Page options' }).at(-1)!)
  expect(await view.findByRole('menuitem', { name: 'Duplicate' })).toBeTruthy()
  await userEvent.click(await view.findByRole('menuitem', { name: 'Duplicate with sub-pages' }))
  await waitFor(() => expect(location(view)).toBe('/docs/copy'))
  expect(calls.find((call) => call.path === '/pages/first/duplicate')?.body).toEqual({ include_children: true })
})

test('the row menu duplicates a page without sub-pages; leaf rows offer no sub-page copy', async () => {
  const { view, calls } = setup('/docs/first', (call) => {
    if (call.path === '/pages') return Response.json({ items: [summary('first', null, 0, 'Plan'), summary('leaf', null, 1, 'Leaf')] })
    if (call.path === '/pages/first' && call.method === 'GET') return Response.json(fullPage('first', { title: 'Plan' }))
    if (call.path === '/pages/leaf/duplicate') return Response.json(fullPage('leaf-copy', { title: 'Leaf (copy)', position: 2 }), { status: 201 })
    if (call.path === '/pages/leaf-copy') return Response.json(fullPage('leaf-copy', { title: 'Leaf (copy)' }))
  })
  const tree = await view.findByRole('tree', { name: 'Pages' })
  const row = await within(tree).findByText('Leaf')
  fireEvent.click(within(row.closest('[data-page-id]') as HTMLElement).getByRole('button', { name: 'Page options' }))
  expect(await view.findByRole('menuitem', { name: 'Duplicate' })).toBeTruthy()
  expect(view.queryByRole('menuitem', { name: 'Duplicate with sub-pages' })).toBeNull()
  await userEvent.click(view.getByRole('menuitem', { name: 'Duplicate' }))
  await waitFor(() => expect(location(view)).toBe('/docs/leaf-copy'))
  expect(calls.find((call) => call.path === '/pages/leaf/duplicate')?.body).toEqual({ include_children: false })
})

test('"Version history" restores a version: metadata from the response, content live through the document', async () => {
  const body = (text: string) => [{ id: `block-${text}`, type: 'paragraph', props: {}, content: [{ type: 'text', text, styles: {} }], children: [] }]
  const stored = {
    id: 'v1', page_id: 'first', kind: 'auto', title: 'Old plan', icon: null, created_at: '2026-09-24T09:30:00Z',
    created_by: { id: 'user-1', display_name: 'Ada' },
  }
  const collab = fakeCollab({ content: () => body('Current text') })
  const { view, calls } = setup('/docs/first', (call) => {
    if (call.path === '/pages') return Response.json({ items: [summary('first', null, 0, 'Plan')] })
    if (call.path === '/pages/first' && call.method === 'GET')
      return Response.json(fullPage('first', { title: 'Plan', content: body('Current text'), version: 3 }))
    if (call.path === '/pages/first/versions') return Response.json({ items: [stored], next_cursor: null })
    if (call.path === '/pages/first/versions/v1') return Response.json({ ...stored, content: body('Old text') })
    if (call.path === '/pages/first/versions/v1/restore') {
      // The server replaces the collaborative document; every open editor gets it over the socket.
      collab.last().provider.replace(body('Old text'))
      return Response.json(fullPage('first', { title: 'Old plan', content: body('Old text'), version: 4 }))
    }
  }, 'owner', { collab })
  const title = (await view.findByLabelText('Page title')) as HTMLInputElement
  const editorSection = view.container.querySelector('section:last-of-type') as HTMLElement
  await waitFor(() => expect(editorSection.textContent).toContain('Current text'), { timeout: 4000 })

  fireEvent.click(within(editorSection).getAllByRole('button', { name: 'Page options' }).at(-1)!)
  fireEvent.click(await view.findByRole('menuitem', { name: 'Version history' }))
  const pane = await view.findByRole('complementary', { name: 'Version history' })
  const preview = within(pane).getByRole('region', { name: 'Version preview' })
  await waitFor(() => expect(preview.textContent).toContain('Old text'), { timeout: 4000 })

  const restore = within(pane).getByRole('button', { name: 'Restore this version' })
  await waitFor(() => expect(restore.hasAttribute('disabled')).toBeFalse())
  fireEvent.click(restore)
  const dialog = await view.findByRole('dialog')
  expect(dialog.textContent).toContain('Restore this version?')
  fireEvent.click(within(dialog).getByRole('button', { name: 'Restore' }))

  await waitFor(() => expect(title.value).toBe('Old plan'))
  expect(calls.find((call) => call.path === '/pages/first/versions/v1/restore')?.body).toEqual({ expected_version: 3 })
  await waitFor(() => expect(editorSection.textContent).toContain('Old text'))
  expect(editorSection.textContent).not.toContain('Current text')
  await waitForAbsence(() => view.queryByRole('complementary', { name: 'Version history' }))
  // The restored page is the new base: nothing is saved back.
  expect(calls.some((call) => call.method === 'PATCH')).toBeFalse()
})

// Real-time co-editing (the collab socket is a fake provider; see src/test/fakeCollab.ts).

const text = (value: string) => [{ id: `block-${value}`, type: 'paragraph', props: {}, content: [{ type: 'text', text: value, styles: {} }], children: [] }]
const collabStatus = (view: ReturnType<typeof render>) => view.container.querySelector('[data-collab-status]') as HTMLElement

/** Types through the editor the way a user would (focus via Enter in the title, then paste). */
async function pasteIntoEditor(view: ReturnType<typeof render>, value: string) {
  fireEvent.keyDown(view.getByLabelText('Page title'), { key: 'Enter' })
  const editorEl = view.container.querySelector('.bn-editor') as HTMLElement
  const data: Record<string, string> = { 'text/plain': value }
  await act(async () => {
    fireEvent.paste(editorEl, { clipboardData: { types: Object.keys(data), getData: (type: string) => data[type] ?? '' } })
  })
}

function beforeUnloadBlocked(): boolean {
  const event = new Event('beforeunload', { cancelable: true })
  window.dispatchEvent(event)
  return event.defaultPrevented
}

const pageRoutes = (extra: Handler = () => undefined): Handler => (call) =>
  extra(call) ??
  (call.path === '/pages' ? Response.json({ items: [summary('first', null, 0, 'Plan'), summary('second', null, 1, 'Second')] }) : undefined) ??
  (call.path === '/pages/first' && call.method === 'GET' ? Response.json(fullPage('first', { title: 'Plan' })) : undefined) ??
  (call.path === '/pages/second' && call.method === 'GET' ? Response.json(fullPage('second', { title: 'Second' })) : undefined)

test('content is live: a read-only preview until the first sync, then the live editor shows remote edits and typing sends no PATCH', async () => {
  const collab = fakeCollab({ content: () => text('Shared text'), autoSync: false })
  const saved = (call: { path: string; method: string }) =>
    call.path === '/pages/first' && call.method === 'GET' ? Response.json(fullPage('first', { title: 'Plan', content: text('Saved text') })) : undefined
  const { view, calls } = setup('/docs/first', pageRoutes(saved), 'owner', { collab })
  await view.findByLabelText('Page title')
  await waitFor(() => expect(collab.connections).toHaveLength(1))
  expect(collab.last().target).toEqual({ workspaceId: 'workspace-1', kind: 'pages', id: 'first', epoch: 'epoch-1' })
  // Never bound to an unsynced (empty) document: the saved content shows read-only until the first sync.
  const preview = await view.findByTestId('editor-preview')
  await waitFor(() => expect(preview.textContent).toContain('Saved text'))
  expect(preview.querySelector('.bn-editor')?.getAttribute('contenteditable')).toBe('false')
  expect(collabStatus(view).dataset.collabStatus).toBe('connecting')
  expect(collabStatus(view).textContent).toBe('Connecting…')

  act(() => collab.last().provider.connectAndSync())
  await editorMounted(view)
  const editorSection = view.container.querySelector('section:last-of-type') as HTMLElement
  await waitFor(() => expect(editorSection.textContent).toContain('Shared text'))
  expect(collabStatus(view).dataset.collabStatus).toBe('live')
  expect(collabStatus(view).hidden).toBe(true)

  act(() => collab.last().provider.replace(text('Edited elsewhere')))
  await waitFor(() => expect(editorSection.textContent).toContain('Edited elsewhere'))

  await pasteIntoEditor(view, 'typed here')
  await waitFor(() => expect(fragmentText(collab.last().fragment)).toContain('typed here'))
  await new Promise((resolve) => setTimeout(resolve, 900))
  expect(calls.filter((call) => call.method === 'PATCH')).toHaveLength(0)
  expect(beforeUnloadBlocked()).toBeFalse()
})

test('offline: "Connecting…" then "Offline", beforeunload warns only with unsynced edits, reconnect is live again', async () => {
  const { view, collab } = setup('/docs/first', pageRoutes(), 'owner', { content: () => text('Body') })
  await editorMounted(view)
  await waitFor(() => expect(collabStatus(view).dataset.collabStatus).toBe('live'))
  expect(collabStatus(view).hidden).toBe(true)
  const provider = collab.last().provider

  act(() => provider.drop(1006))
  expect(collabStatus(view).textContent).toBe('Connecting…')
  await waitFor(() => expect(collabStatus(view).textContent).toBe('Offline — changes will sync'), { timeout: 3500 })
  // Nothing typed since long before the drop: leaving is safe.
  expect(beforeUnloadBlocked()).toBeFalse()

  await pasteIntoEditor(view, 'offline words')
  expect(fragmentText(collab.last().fragment)).toContain('offline words')
  expect(beforeUnloadBlocked()).toBeTrue()

  act(() => provider.connectAndSync())
  await waitFor(() => expect(collabStatus(view).dataset.collabStatus).toBe('live'))
  expect(collabStatus(view).hidden).toBe(true)
  expect(beforeUnloadBlocked()).toBeFalse()
})

test('4404 (someone else trashed the page) makes it read-only, drops it from the tree and leaves for /docs', async () => {
  let trashed = false
  const { view, collab, calls } = setup(
    '/docs/first',
    pageRoutes((call) => (trashed && call.path === '/pages' ? Response.json({ items: [summary('second', null, 1, 'Second')] }) : undefined)),
  )
  await editorMounted(view)
  trashed = true
  const before = calls.length
  act(() => collab.last().provider.drop(4404))
  await waitFor(() => expect(location(view)).toBe('/docs/second'))
  // Leaving stops observing the page: nothing refetches it (it would only 404).
  expect(calls.slice(before).filter((call) => call.path === '/pages/first')).toHaveLength(0)
  const tree = view.getByRole('tree', { name: 'Pages' })
  expect(tree.textContent).not.toContain('Plan')
  expect(collab.connections[0].provider.destroyed).toBeTrue()
})

test('refused handshakes are checked over REST: a 404 page is left like a trashed one', async () => {
  let gone = false
  const { view, collab } = setup(
    '/docs/first',
    pageRoutes((call) => {
      if (!gone) return undefined
      if (call.path === '/pages/first') return problem(404, 'page_not_found')
      if (call.path === '/pages') return Response.json({ items: [summary('second', null, 1, 'Second')] })
    }),
  )
  await editorMounted(view)
  gone = true
  const provider = collab.last().provider
  act(() => provider.drop(1006))
  act(() => provider.refuse())
  act(() => provider.refuse())
  await waitFor(() => expect(location(view)).toBe('/docs/second'))
  expect(provider.destroyed).toBeTrue()
})

test('4409 (document reset) refetches the page and reconnects with the new epoch', async () => {
  let reads = 0
  const { view, collab } = setup(
    '/docs/first',
    pageRoutes((call) => {
      if (call.path !== '/pages/first' || call.method !== 'GET') return undefined
      reads += 1
      return Response.json(fullPage('first', { title: 'Plan', collab_epoch: reads === 1 ? 'epoch-1' : 'epoch-2' }))
    }),
    'owner',
    { content: (target) => text(target.epoch === 'epoch-2' ? 'After reset' : 'Before reset') },
  )
  await editorMounted(view)
  const editorSection = view.container.querySelector('section:last-of-type') as HTMLElement
  await waitFor(() => expect(editorSection.textContent).toContain('Before reset'))
  act(() => collab.last().provider.drop(4409))
  await waitFor(() => expect(collab.connections).toHaveLength(2))
  expect(collab.last().target.epoch).toBe('epoch-2')
  expect(collab.connections[0].provider.destroyed).toBeTrue()
  await waitFor(() => expect(editorSection.textContent).toContain('After reset'))
  expect(collabStatus(view).dataset.collabStatus).toBe('live')
  expect(collabStatus(view).hidden).toBe(true)
  expect(location(view)).toBe('/docs/first')
})

test('4401 goes through the app-wide unauthorized flow', async () => {
  const { view, collab } = setup('/docs/first', pageRoutes())
  await editorMounted(view)
  let unauthorized = 0
  const listener = () => {
    unauthorized += 1
  }
  window.addEventListener('orbit:unauthorized', listener)
  try {
    act(() => collab.last().provider.drop(4401))
    await waitFor(() => expect(unauthorized).toBe(1))
    expect(collabStatus(view).textContent).toBe('Access lost')
  } finally {
    window.removeEventListener('orbit:unauthorized', listener)
  }
})

test('4413 shows a sync notice, stops editing, and "Reload page" opens a fresh document', async () => {
  const { view, collab } = setup('/docs/first', pageRoutes(), 'owner', { content: () => text('Body') })
  await editorMounted(view)
  act(() => collab.last().provider.drop(4413))
  const notice = await view.findByRole('alert')
  expect(notice.getAttribute('data-sync-notice')).toBe('too-large')
  expect(collabStatus(view).textContent).toBe('Not syncing')
  await waitFor(() => expect(view.container.querySelector('.bn-editor')?.getAttribute('contenteditable')).toBe('false'))
  fireEvent.click(within(notice).getByRole('button', { name: 'Reload page' }))
  await waitFor(() => expect(collab.connections).toHaveLength(2))
  await waitFor(() => expect(collabStatus(view).dataset.collabStatus).toBe('live'))
  expect(collabStatus(view).hidden).toBe(true)
  await waitForAbsence(() => view.queryByRole('alert'))
})

test('presence: other people show in the header once each, never the current user', async () => {
  const { view, collab } = setup(
    '/docs/first',
    pageRoutes((call) => (call.path === '/api/v1/auth/me' ? Response.json({ id: 'user-1', display_name: 'Test User', email: 'test@example.com' }) : undefined)),
  )
  await editorMounted(view)
  const provider = collab.last().provider
  act(() => {
    provider.addPeer({ id: 'user-2', name: 'Ada Lovelace', color: '#e11d48' })
    provider.addPeer({ id: 'user-2', name: 'Ada Lovelace', color: '#e11d48' })
    provider.addPeer({ id: 'user-3', name: 'Bob', color: '#2563eb' })
  })
  await waitFor(() => expect(view.getByTestId('presence').querySelectorAll('[data-presence-user]')).toHaveLength(2))
  // Our own other tab: same user id, hidden (once /me is known).
  act(() => void provider.addPeer({ id: 'user-1', name: 'Test User', color: '#9333ea' }))
  await waitFor(() => expect(view.getByTestId('presence').getAttribute('aria-label')).toBe('Also here: Ada Lovelace, Bob'))
  // The local awareness state carries our name for the server (which stamps id/name/color anyway).
  const local = provider.awareness.getLocalState() as { user: { name: string } }
  expect(local.user.name).toBe('Test User')
})

test('the page menu exports Markdown (with sub-pages only when there are some) and prints PDF with the print class', async () => {
  const { view, calls } = setup('/docs/first', (call) => {
    if (call.path === '/pages') return Response.json({ items: [summary('first', null, 0, 'Plan'), summary('child', 'first', 0, 'Child')] })
    if (call.path === '/pages/first' && call.method === 'GET') return Response.json(fullPage('first', { title: 'Plan' }))
    if (call.path === '/pages/child' && call.method === 'GET') return Response.json(fullPage('child', { title: 'Child', parent_id: 'first' }))
    if (call.path.endsWith('/export')) {
      return new Response(new Uint8Array([80, 75, 5, 6]), {
        headers: { 'content-type': 'application/zip', 'content-disposition': `attachment; filename="Plan.zip"; filename*=UTF-8''Plan.zip` },
      })
    }
  })
  const downloads: string[] = []
  const originalClick = HTMLAnchorElement.prototype.click
  const { createObjectURL, revokeObjectURL } = URL
  const originalPrint = window.print
  HTMLAnchorElement.prototype.click = function (this: HTMLAnchorElement) {
    downloads.push(this.download)
  }
  URL.createObjectURL = () => 'blob:export'
  URL.revokeObjectURL = () => {}
  const printed: Array<{ printing: boolean; title: string }> = []
  window.print = () => {
    printed.push({ printing: document.documentElement.hasAttribute(PRINT_ATTR), title: document.title })
  }
  try {
    await view.findByLabelText('Page title')
    const openExport = async () => {
      fireEvent.click(within(view.container.querySelector('section:last-of-type') as HTMLElement).getAllByRole('button', { name: 'Page options' }).at(-1)!)
      fireEvent.click(await view.findByRole('menuitem', { name: 'Export' }))
      await view.findByRole('menuitem', { name: 'PDF' })
    }
    await openExport()
    expect(view.getByRole('menuitem', { name: 'Markdown' })).toBeTruthy()
    await userEvent.click(view.getByRole('menuitem', { name: 'Markdown with sub-pages' }))
    await waitFor(() => expect(downloads).toEqual(['Plan.zip']))
    expect(calls.find((call) => call.path === '/pages/first/export')?.search).toBe('?format=markdown&children=true')

    await openExport()
    await userEvent.click(view.getByRole('menuitem', { name: 'PDF' }))
    expect(printed).toEqual([{ printing: true, title: 'Plan' }])
    window.dispatchEvent(new Event('afterprint'))
    expect(document.documentElement.hasAttribute(PRINT_ATTR)).toBe(false)
    // The print stylesheet keeps only this subtree: the title and the editor are inside it.
    const printRoot = view.container.querySelector('[data-print-root]') as HTMLElement
    expect(within(printRoot).getByLabelText('Page title')).toBeTruthy()

  } finally {
    HTMLAnchorElement.prototype.click = originalClick
    URL.createObjectURL = createObjectURL
    URL.revokeObjectURL = revokeObjectURL
    window.print = originalPrint
  }
})

test('a page without sub-pages offers Markdown and PDF export only', async () => {
  const { view } = setup('/docs/solo', (call) => {
    if (call.path === '/pages') return Response.json({ items: [summary('solo', null, 0, 'Solo')] })
    if (call.path === '/pages/solo' && call.method === 'GET') return Response.json(fullPage('solo', { title: 'Solo' }))
  })
  await view.findByLabelText('Page title')
  fireEvent.click(within(view.container.querySelector('section:last-of-type') as HTMLElement).getAllByRole('button', { name: 'Page options' }).at(-1)!)
  fireEvent.click(await view.findByRole('menuitem', { name: 'Export' }))
  expect(await view.findByRole('menuitem', { name: 'PDF' })).toBeTruthy()
  expect(view.getByRole('menuitem', { name: 'Markdown' })).toBeTruthy()
  expect(view.queryByRole('menuitem', { name: 'Markdown with sub-pages' })).toBeNull()
})

const databaseRow = (id: string, title: string, values: DatabaseRow['values'] = {}): DatabaseRow => ({
  id, title, icon: null, position: 0, version: 1, has_content: false, created_at: '2026-11-09T10:00:00Z', created_by: 'user-1',
  updated_at: '2026-11-09T10:00:00Z', updated_by: 'user-1', values,
})

/** The database "db": a title, a checkbox "Done" and a text "Notes"; one table view. */
const databaseDetail = (rows: DatabaseRow[]): TestDatabase => ({
  database: { id: 'db', title: 'Research', icon: null, locked: false, row_count: rows.length },
  properties: [
    { id: 'p-title', name: 'Name', type: 'title', config: {}, position: 0 },
    { id: 'p-done', name: 'Done', type: 'checkbox', config: {}, position: 1 },
    { id: 'p-notes', name: 'Notes', type: 'text', config: {}, position: 2 },
  ],
  views: [{ id: 'v1', name: 'Table', type: 'table', config: {}, position: 0 }],
  rows,
})

/** `GET /databases/db`, `GET /databases/db/rows/{row}` and `POST /databases/db/query` of `detail`; other calls pass on. */
function serveDatabase(call: Call, detail: TestDatabase): Response | undefined {
  if (call.method === 'GET' && call.path === '/databases/db') return Response.json(answerDetail(detail))
  const row = call.method === 'GET' ? /^\/databases\/db\/rows\/([^/]+)$/.exec(call.path)?.[1] : undefined
  if (row) {
    const found = answerRow(detail, row)
    return found ? Response.json(found) : problem(404, 'page_not_found')
  }
  if (call.method === 'POST' && call.path === '/databases/db/query') return Response.json(answerQuery(detail, call.body as DatabaseQueryBody))
  return undefined
}

const databaseSummary: PageSummary = { ...summary('db', null, 0, 'Research'), kind: 'database' }
const rowPage = (id: string, title: string) => fullPage(id, { title, parent_id: 'db', database_id: 'db' })

/** Rows are not in the tree; the open page itself is the target of its own menu. */
test('the page menu of a row opened as a full page duplicates the row and opens the copy with its properties', async () => {
  let duplicated = false
  const rows = () => [databaseRow('r1', 'Paper A'), ...(duplicated ? [databaseRow('r1-copy', 'Paper A (copy)')] : [])]
  const { view, calls } = setup('/docs/r1', (call) => {
    if (call.path === '/pages') return Response.json({ items: [databaseSummary] })
    {
      const answer = serveDatabase(call, databaseDetail(rows()))
      if (answer) return answer
    }
    if (call.path === '/pages/r1' && call.method === 'GET') return Response.json(rowPage('r1', 'Paper A'))
    if (call.path === '/pages/r1/duplicate') {
      duplicated = true
      return Response.json(rowPage('r1-copy', 'Paper A (copy)'), { status: 201 })
    }
    if (call.path === '/pages/r1-copy') return Response.json(rowPage('r1-copy', 'Paper A (copy)'))
  })
  await view.findByLabelText('Page title')
  fireEvent.click(within(view.container.querySelector('section:last-of-type') as HTMLElement).getAllByRole('button', { name: 'Page options' }).at(-1)!)
  await userEvent.click(await view.findByRole('menuitem', { name: 'Duplicate' }))
  await waitFor(() => expect(location(view)).toBe('/docs/r1-copy'))
  expect(calls.find((call) => call.path === '/pages/r1/duplicate')?.body).toEqual({ include_children: false })
  // The copy is a new row of the database: its page shows the property list once the database is read again.
  await waitFor(() => expect((view.getByLabelText('Page title') as HTMLInputElement).value).toBe('Paper A (copy)'))
  const properties = await view.findByRole('group', { name: 'Properties' })
  expect(within(properties).getAllByText('Empty')).toHaveLength(1)
})

test('duplicating a row of a database at its 5,000-row cap says so', async () => {
  const { view } = setup(
    '/docs/r1',
    (call) => {
      if (call.path === '/pages') return Response.json({ items: [databaseSummary] })
      {
      const answer = serveDatabase(call, databaseDetail([databaseRow('r1', 'Paper A')]))
      if (answer) return answer
    }
      if (call.path === '/pages/r1' && call.method === 'GET') return Response.json(rowPage('r1', 'Paper A'))
      if (call.path === '/pages/r1/duplicate') return problem(409, 'database_row_limit')
    },
    'owner',
    { toasts: true },
  )
  await view.findByLabelText('Page title')
  fireEvent.click(within(view.container.querySelector('section:last-of-type') as HTMLElement).getAllByRole('button', { name: 'Page options' }).at(-1)!)
  // Sonner keeps toasts of earlier tests: count the new one.
  const shown = () => view.queryAllByText(ROW_LIMIT_TOAST).length
  const before = shown()
  await userEvent.click(await view.findByRole('menuitem', { name: 'Duplicate' }))
  await waitFor(() => expect(shown()).toBe(before + 1))
  expect(location(view)).toBe('/docs/r1')
})

test('the star on a row opened as a full page lists the row in the sidebar Favorites', async () => {
  let favorited = false
  const { view } = setup('/docs/r1', (call) => {
    if (call.path === '/pages') return Response.json({ items: [databaseSummary] })
    {
      const answer = serveDatabase(call, databaseDetail([databaseRow('r1', 'Paper A')]))
      if (answer) return answer
    }
    if (call.path === '/pages/r1' && call.method === 'GET') return Response.json(rowPage('r1', 'Paper A'))
    const entry = favoriteEntry('r1', 0, 'Paper A', { id: 'db', title: 'Research' })
    if (call.path === '/pages/favorites') return Response.json({ items: favorited ? [entry] : [] })
    if (call.path === '/pages/r1/favorite' && call.method === 'PUT') {
      favorited = true
      return Response.json(entry)
    }
  })
  const star = await view.findByRole('button', { name: 'Add to favorites' })
  await waitFor(() => expect(star.hasAttribute('disabled')).toBeFalse())
  fireEvent.click(star)
  const section = await view.findByRole('group', { name: 'Favorites' })
  await waitFor(() => expect(section.querySelector('[data-page-id="r1"]')?.textContent).toBe('Paper AResearch'))
})

test('"Move to trash" on a favorite row (not in the tree, not open) reads the row and trashes it', async () => {
  const { view, calls } = setup('/docs/first', (call) => {
    if (call.path === '/pages') return Response.json({ items: [summary('first', null, 0, 'Plan'), databaseSummary] })
    if (call.path === '/pages/first' && call.method === 'GET') return Response.json(fullPage('first', { title: 'Plan' }))
    if (call.path === '/pages/favorites') return Response.json({ items: [favoriteEntry('r1', 0, 'Paper A', { id: 'db', title: 'Research' })] })
    if (call.path === '/pages/r1' && call.method === 'GET') return Response.json(rowPage('r1', 'Paper A'))
    if (call.path === '/pages/r1' && call.method === 'DELETE') return new Response(null, { status: 204 })
    if (call.path === '/pages/r1/descendants') return Response.json({ items: [] })
  })
  const section = await view.findByRole('group', { name: 'Favorites' })
  const favorite = await waitFor(() => section.querySelector('[data-page-id="r1"]') as HTMLElement)
  fireEvent.click(within(favorite).getByRole('button', { name: 'Page options' }))
  await userEvent.click(await view.findByRole('menuitem', { name: 'Move to trash' }))
  await userEvent.click(await view.findByRole('button', { name: 'Move to trash' }))
  await waitFor(() => expect(calls.some((call) => call.method === 'DELETE' && call.path === '/pages/r1')).toBeTrue())
  expect(calls.find((call) => call.method === 'DELETE' && call.path === '/pages/r1')?.search).toBe('?expected_version=1')
})

test('"Move to trash" on a row opened as a full page trashes it and goes back to its database', async () => {
  const { view, calls } = setup('/docs/r1', (call) => {
    if (call.path === '/pages') return Response.json({ items: [databaseSummary] })
    {
      const answer = serveDatabase(call, databaseDetail([databaseRow('r1', 'Paper A')]))
      if (answer) return answer
    }
    if (call.path === '/pages/r1' && call.method === 'GET') return Response.json(rowPage('r1', 'Paper A'))
    if (call.path === '/pages/r1' && call.method === 'DELETE') return new Response(null, { status: 204 })
    if (call.path === '/pages/r1/descendants') return Response.json({ items: [] })
    if (call.path === '/pages/db') return Response.json(fullPage('db', { title: 'Research', kind: 'database' }))
  })
  await view.findByLabelText('Page title')
  fireEvent.click(within(view.container.querySelector('section:last-of-type') as HTMLElement).getAllByRole('button', { name: 'Page options' }).at(-1)!)
  await userEvent.click(await view.findByRole('menuitem', { name: 'Move to trash' }))
  const dialog = await view.findByRole('dialog')
  expect(dialog.textContent).toContain('Move “Paper A” to the trash?')
  fireEvent.click(within(dialog).getByRole('button', { name: 'Move to trash' }))
  await waitFor(() => expect(location(view)).toBe('/docs/db'))
  const trash = calls.find((call) => call.method === 'DELETE' && call.path === '/pages/r1')
  expect(trash?.search).toBe('?expected_version=1')
})

test('a row with sub-pages (not in the tree) offers the sub-page copy and export', async () => {
  const { view, calls } = setup('/docs/r1', (call) => {
    if (call.path === '/pages') return Response.json({ items: [databaseSummary] })
    {
      const answer = serveDatabase(call, databaseDetail([databaseRow('r1', 'Paper A')]))
      if (answer) return answer
    }
    if (call.path === '/pages/r1' && call.method === 'GET') return Response.json(rowPage('r1', 'Paper A'))
    if (call.path === '/pages/r1/descendants') return Response.json({ items: [summary('notes', 'r1', 0, 'Notes'), summary('deep', 'notes', 0, 'Deep')] })
    if (call.path === '/pages/r1/duplicate') return Response.json(rowPage('r1-copy', 'Paper A (copy)'), { status: 201 })
    if (call.path === '/pages/r1-copy') return Response.json(rowPage('r1-copy', 'Paper A (copy)'))
  })
  await view.findByLabelText('Page title')
  fireEvent.click(within(view.container.querySelector('section:last-of-type') as HTMLElement).getAllByRole('button', { name: 'Page options' }).at(-1)!)
  fireEvent.click(await view.findByRole('menuitem', { name: 'Export' }))
  expect(await view.findByRole('menuitem', { name: 'Markdown with sub-pages' })).toBeTruthy()
  await userEvent.click(view.getByRole('menuitem', { name: 'Duplicate with sub-pages' }))
  await waitFor(() => expect(location(view)).toBe('/docs/r1-copy'))
  expect(calls.find((call) => call.path === '/pages/r1/duplicate')?.body).toEqual({ include_children: true })
})

test('trashing a row opened as a full page counts its sub-pages', async () => {
  const { view } = setup('/docs/r1', (call) => {
    if (call.path === '/pages') return Response.json({ items: [databaseSummary] })
    {
      const answer = serveDatabase(call, databaseDetail([databaseRow('r1', 'Paper A')]))
      if (answer) return answer
    }
    if (call.path === '/pages/r1' && call.method === 'GET') return Response.json(rowPage('r1', 'Paper A'))
    if (call.path === '/pages/r1/descendants') return Response.json({ items: [summary('notes', 'r1', 0, 'Notes'), summary('deep', 'notes', 0, 'Deep')] })
  })
  await view.findByLabelText('Page title')
  fireEvent.click(within(view.container.querySelector('section:last-of-type') as HTMLElement).getAllByRole('button', { name: 'Page options' }).at(-1)!)
  await userEvent.click(await view.findByRole('menuitem', { name: 'Move to trash' }))
  const dialog = await view.findByRole('dialog')
  expect(dialog.textContent).toContain('Its 2 sub-pages move with it.')
})

test('a thread link for a row opens the comments of the row in the peek, not on the database page', async () => {
  const { view } = setup('/docs/db?row=r1&thread=t1', (call) => {
    if (call.path === '/pages') return Response.json({ items: [databaseSummary] })
    if (call.path === '/pages/db') return Response.json(fullPage('db', { title: 'Research', kind: 'database' }))
    {
      const answer = serveDatabase(call, databaseDetail([databaseRow('r1', 'Paper A')]))
      if (answer) return answer
    }
    if (call.path === '/pages/r1') return Response.json(rowPage('r1', 'Paper A'))
    if (call.path === '/pages/r1/threads') return Response.json({ items: [] })
  })
  const peek = await view.findByRole('complementary', { name: 'Row' })
  await within(peek).findByRole('complementary', { name: 'Comments' })
  expect(view.getAllByRole('complementary', { name: 'Comments' })).toHaveLength(1)
  await waitFor(() => expect(search(view)).not.toContain('thread='))
  expect(search(view)).toContain('row=r1')
})

test('"Open" on a row puts ?row= in the URL and shows the peek; its property list has one line per property, "Empty" for a missing value, and a checkbox toggle is one PATCH; closing drops ?row=', async () => {
  let done = false
  const { view, calls } = setup('/docs/db', (call) => {
    if (call.path === '/pages') return Response.json({ items: [databaseSummary] })
    if (call.path === '/pages/db') return Response.json(fullPage('db', { title: 'Research', kind: 'database' }))
    {
      const answer = serveDatabase(call, databaseDetail([databaseRow('r1', 'Paper A', done ? { 'p-done': true } : {})]))
      if (answer) return answer
    }
    if (call.path === '/databases/db/query') return Response.json(answerQuery(databaseDetail([databaseRow('r1', 'Paper A', done ? { 'p-done': true } : {})]), call.body as DatabaseQueryBody))
    if (call.path === '/pages/r1') return Response.json(rowPage('r1', 'Paper A'))
    if (call.method === 'PATCH' && call.path === '/databases/db/rows/r1/values') {
      done = true
      return Response.json(databaseRow('r1', 'Paper A', { 'p-done': true }))
    }
  })
  fireEvent.click(await view.findByRole('button', { name: 'Open' }))
  await waitFor(() => expect(search(view)).toContain('row=r1'))
  const peek = await view.findByRole('complementary', { name: 'Row' })
  const properties = await within(peek).findByRole('group', { name: 'Properties' })
  expect(within(properties).getByText('Done')).toBeTruthy()
  expect(within(properties).getByText('Notes')).toBeTruthy()
  expect(within(properties).getAllByText('Empty')).toHaveLength(1)
  const checkbox = within(properties).getByRole('checkbox', { name: 'Done' })
  expect(checkbox.getAttribute('aria-checked')).toBe('false')
  await userEvent.click(checkbox)
  await waitFor(() => expect(calls.filter((call) => call.method === 'PATCH' && call.path === '/databases/db/rows/r1/values')).toHaveLength(1))
  expect(calls.find((call) => call.method === 'PATCH' && call.path === '/databases/db/rows/r1/values')?.body).toEqual({ 'p-done': true })
  await waitFor(() => expect(within(properties).getByRole('checkbox', { name: 'Done' }).getAttribute('aria-checked')).toBe('true'))
  fireEvent.click(within(peek).getByRole('button', { name: 'Close row' }))
  await waitFor(() => expect(search(view)).not.toContain('row='))
})

test('"Move to" on a row asks before it deletes the row\'s values, then moves it to the space', async () => {
  const { view, calls } = setup('/docs/r1', (call) => {
    if (call.path === '/pages') return Response.json({ items: [databaseSummary] })
    {
      const answer = serveDatabase(call, databaseDetail([databaseRow('r1', 'Paper A')]))
      if (answer) return answer
    }
    if (call.path === '/pages/r1' && call.method === 'GET') return Response.json(rowPage('r1', 'Paper A'))
    if (call.path === '/pages/r1/move') {
      const dryRun = (call.body as { dry_run?: boolean }).dry_run === true
      return Response.json({ ...fullPage('r1', { title: 'Paper A', version: dryRun ? 1 : 2 }), dropped_values: 2 })
    }
  })
  await view.findByLabelText('Page title')
  fireEvent.click(within(view.container.querySelector('section:last-of-type') as HTMLElement).getAllByRole('button', { name: 'Page options' }).at(-1)!)
  await userEvent.click(await view.findByRole('menuitem', { name: /General/ }))
  const dialog = await view.findByRole('dialog')
  expect(dialog.textContent).toContain('2 property values will be removed.')
  expect(calls.filter((call) => call.path === '/pages/r1/move').map((call) => call.body)).toEqual([
    { expected_version: 1, parent_id: null, position: 1, teamspace_id: 'teamspace-1', dry_run: true },
  ])
  fireEvent.click(within(dialog).getByRole('button', { name: 'Move' }))
  await waitFor(() => expect(calls.filter((call) => call.path === '/pages/r1/move').length).toBe(2))
  expect(calls.filter((call) => call.path === '/pages/r1/move')[1]?.body).toEqual({
    expected_version: 1, parent_id: null, position: 1, teamspace_id: 'teamspace-1',
  })
})

test('"Move to → Page or database…" lists databases and makes the page a row without a dry run', async () => {
  const { view, calls } = setup('/docs/plan', (call) => {
    if (call.path === '/pages') return Response.json({ items: [databaseSummary, summary('plan', null, 1, 'Plan')] })
    if (call.path === '/pages/plan' && call.method === 'GET') return Response.json(fullPage('plan', { title: 'Plan', position: 1 }))
    if (call.path === '/pages/plan/move') return Response.json({ ...rowPage('plan', 'Plan'), version: 2, dropped_values: 0 })
  })
  await view.findByLabelText('Page title')
  fireEvent.click(within(view.container.querySelector('section:last-of-type') as HTMLElement).getAllByRole('button', { name: 'Page options' }).at(-1)!)
  await userEvent.click(await view.findByRole('menuitem', { name: 'Page or database…' }))
  const dialog = await view.findByRole('dialog', { name: 'Move to' })
  expect(within(dialog).queryByRole('option', { name: /Plan/ })).toBeNull()
  await userEvent.click(within(dialog).getByRole('option', { name: /Research/ }))
  await waitFor(() => expect(calls.some((call) => call.path === '/pages/plan/move')).toBeTrue())
  expect(calls.filter((call) => call.path === '/pages/plan/move').map((call) => call.body)).toEqual([
    { expected_version: 1, parent_id: 'db', position: 0 },
  ])
})
