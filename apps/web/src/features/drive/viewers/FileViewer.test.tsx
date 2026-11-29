import { afterEach, expect, test } from 'bun:test'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router'
import type { DriveItem, WorkspaceRecord } from '@orbit/api/generated/types.gen'
import { WorkspaceContext } from '@/features/workspaces/workspaceContext'
import { FileViewer } from './FileViewer'
import { fetchTextPreview } from './TextViewer'

const originalFetch = globalThis.fetch
afterEach(() => {
  cleanup()
  globalThis.fetch = originalFetch
})

const file = (id: string, name: string, media_type: string | null, over: Partial<DriveItem> = {}): DriveItem => ({
  id, drive_id: 'd1', parent_id: null, kind: 'file', name, media_type, byte_size: 10, status: 'ready', version: 1,
  created_at: '2026-11-01T00:00:00Z', updated_at: '2026-11-02T00:00:00Z', created_by: 'u1', updated_by: 'u1', trashed_at: null, role: 'owner', ...over,
}) as DriveItem

function mount(item: DriveItem, siblings: DriveItem[] = [item], fetcher?: (request: Request) => Response | Promise<Response>, extra: { onNavigate?: (item: DriveItem) => void; onClose?: () => void } = {}) {
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const request = input instanceof Request ? input : new Request(new URL(String(input), 'http://localhost'), init)
    return fetcher ? fetcher(request) : new Response('hello', { status: 206, headers: { 'content-range': 'bytes 0-4/5' } })
  }) as unknown as typeof fetch
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const workspace = { id: 'w1' } as WorkspaceRecord
  return render(
    <QueryClientProvider client={client}>
      <WorkspaceContext value={{ workspace, workspaces: [workspace], selectWorkspace: () => {} }}>
        <MemoryRouter>
          <FileViewer open item={item} siblings={siblings} ownerName="Ada" driveName="My Drive" onNavigate={extra.onNavigate ?? (() => {})} onClose={extra.onClose ?? (() => {})} onShare={() => {}} />
        </MemoryRouter>
      </WorkspaceContext>
    </QueryClientProvider>,
  )
}

test('routes each kind to its viewer', async () => {
  const kinds: [DriveItem, string][] = [
    [file('a', 'cat.png', 'image/png'), 'image'],
    [file('b', 'clip.mp4', 'video/mp4'), 'video'],
    [file('c', 'song.mp3', 'audio/mpeg'), 'audio'],
    [file('d', 'doc.pdf', 'application/pdf'), 'pdf'],
    [file('e', 'main.rs', 'text/x-rust'), 'text'],
    [file('f', 'README.md', 'text/markdown'), 'markdown'],
    [file('g', 'logo.svg', 'image/svg+xml'), 'none'],
  ]
  for (const [item, kind] of kinds) {
    const screen = mount(item)
    expect(document.querySelector('[data-viewer]')!.getAttribute('data-viewer')).toBe(kind)
    if (kind === 'image') expect(screen.getByRole('img').getAttribute('src')).toBe('/api/v1/workspaces/w1/drive/items/a/download')
    if (kind === 'video') expect(screen.baseElement.querySelector('video')?.getAttribute('src')).toBe('/api/v1/workspaces/w1/drive/items/b/download')
    if (kind === 'audio') expect(screen.baseElement.querySelector('audio')).not.toBeNull()
    if (kind === 'none') expect(screen.getByText(/no preview/i)).toBeTruthy()
    if (kind === 'text') await waitFor(() => expect(screen.getByText('hello')).toBeTruthy())
    cleanup()
  }
})

test('text over 2 MB shows truncated note and drops the partial last line', async () => {
  const screen = mount(file('t', 'big.txt', 'text/plain', { byte_size: 5_000_000 }), undefined, () =>
    new Response('line one\nline two\npartial li', { status: 206, headers: { 'content-range': 'bytes 0-1999999/5000000' } }),
  )
  await waitFor(() => expect(screen.getByText(/Preview shows the first 2 MB/)).toBeTruthy())
  expect(screen.baseElement.textContent).toContain('line two')
  expect(screen.baseElement.textContent).not.toContain('partial')
})

test('the text preview asks for a range, replaces bad bytes and accepts 200, 206 and an empty file', async () => {
  let range: string | null = null
  globalThis.fetch = (async (_input: RequestInfo | URL, init?: RequestInit) => {
    range = new Headers(init?.headers).get('range')
    return new Response(new Uint8Array([104, 105, 0xff]), { status: 200 })
  }) as unknown as typeof fetch
  expect(await fetchTextPreview('/x', 3)).toEqual({ text: 'hi�', truncated: false })
  expect(range as string | null).toBe('bytes=0-1999999')
  globalThis.fetch = (async () => new Response(null, { status: 416 })) as unknown as typeof fetch
  expect(await fetchTextPreview('/x', 0)).toEqual({ text: '', truncated: false })
  globalThis.fetch = (async () => new Response('no', { status: 500 })) as unknown as typeof fetch
  await expect(fetchTextPreview('/x', 2)).rejects.toThrow()
})

test('markdown toggles raw view', async () => {
  const screen = mount(file('m', 'README.md', 'text/markdown'), undefined, () => new Response('# Title\n\n[a](javascript:alert(1)) <script>x</script>', { status: 200 }))
  await waitFor(() => expect(screen.getByTestId('markdown-rendered')).toBeTruthy())
  expect(screen.baseElement.querySelector('script')).toBeNull()
  for (const link of screen.baseElement.querySelectorAll('a')) expect(link.getAttribute('href')).not.toMatch(/^javascript:/i)
  await userEvent.click(screen.getByRole('button', { name: 'Raw' }))
  expect(screen.queryByTestId('markdown-rendered')).toBeNull()
  expect(screen.baseElement.textContent).toContain('# Title')
  await userEvent.click(screen.getByRole('button', { name: 'Rendered' }))
  expect(screen.getByTestId('markdown-rendered')).toBeTruthy()
})

test('unplayable video falls back to download', () => {
  const screen = mount(file('v', 'clip.mov', 'video/quicktime'))
  fireEvent.error(screen.baseElement.querySelector('video')!)
  expect(screen.getByRole('alert').textContent).toMatch(/cannot be played/)
  expect(screen.baseElement.querySelectorAll('a[href$="/download"][download]').length).toBe(2)
})

test('arrow keys and buttons go through the siblings', async () => {
  const a = file('a', 'a.png', 'image/png')
  const b = file('b', 'b.png', 'image/png')
  const c = file('c', 'c.png', 'image/png')
  const went: string[] = []
  let closed = 0
  const screen = mount(b, [a, b, c], undefined, { onNavigate: (item) => went.push(item.id), onClose: () => (closed += 1) })
  await waitFor(() => expect(document.activeElement?.tagName).toBe('MAIN'))
  await userEvent.keyboard('{ArrowLeft}{ArrowRight}')
  await userEvent.click(screen.getByRole('button', { name: 'Next file' }))
  expect(went).toEqual(['a', 'c', 'c'])
  expect(closed).toBe(0)
})

test('escape closes the details panel first, then the viewer', async () => {
  let closed = 0
  const a = file('a', 'a.png', 'image/png')
  const screen = mount(a, undefined, () => Response.json({ item: a, path: [], role: 'owner', starred: false }), { onClose: () => (closed += 1) })
  await userEvent.click(screen.getByRole('button', { name: 'Details' }))
  await waitFor(() => expect(document.querySelector('aside[aria-label="Details"]')).not.toBeNull())
  await userEvent.keyboard('{Escape}')
  await waitFor(() => expect(document.querySelector('aside[aria-label="Details"]')).toBeNull())
  expect(closed).toBe(0)
  await userEvent.keyboard('{Escape}')
  await waitFor(() => expect(closed).toBe(1))
})

test('a broken image falls back to download', () => {
  mount(file('a', 'a.png', 'image/png'))
  fireEvent.error(document.querySelector('img')!)
  expect(document.body.textContent).toMatch(/no preview/i)
})

test('a truncated file without a line break keeps its text, and a markdown image loads through the image proxy', async () => {
  globalThis.fetch = (async () => new Response(new Uint8Array([97, 98, 99, 100, 101, 102, 0xe2]), { status: 206, headers: { 'content-range': 'bytes 0-6/9000000' } })) as unknown as typeof fetch
  expect((await fetchTextPreview('/x', 9_000_000)).text).toBe('abcdefâ'.slice(0, 6) + 'â'.slice(0, 0) + '')
  const screen = mount(file('m', 'README.md', 'text/markdown'), undefined, () => new Response('![pixel](https://evil.example/p.gif)', { status: 200 }))
  await waitFor(() => expect(screen.getByTestId('markdown-rendered')).toBeTruthy())
  expect(document.querySelector('img')!.getAttribute('src')).toStartWith('/api/v1/')
})

test('a click on the backdrop closes the viewer, a click on the file or a selection that leaves it does not', async () => {
  let closed = 0
  const screen = mount(file('e', 'main.rs', 'text/x-rust'), undefined, undefined, { onClose: () => (closed += 1) })
  const text = await screen.findByText('hello')
  const stage = document.querySelector('[data-viewer] main')!
  await userEvent.click(text)
  fireEvent.pointerDown(text)
  fireEvent.click(stage)
  expect(closed).toBe(0)
  await userEvent.click(stage)
  expect(closed).toBe(1)
})
