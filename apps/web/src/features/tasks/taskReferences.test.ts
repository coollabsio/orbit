import { expect, test } from 'bun:test'
import { looksLikeTaskId, rankTaskReferences } from './taskReferences'

test('looksLikeTaskId accepts identifiers, their start and numbers, not words', () => {
  for (const text of ['ENG-12', 'eng-1', 'eng-', '#12', '12', ' ENG-3 ']) expect(looksLikeTaskId(text)).toBe(true)
  for (const text of ['eng', 'login', 'fix-login', '12-3', '', 'ENG 12']) expect(looksLikeTaskId(text)).toBe(false)
})

test('rankTaskReferences puts the exact ID first, then IDs that start with the query, then title hits', () => {
  const refs = [
    { identifier: 'ENG-120', title: 'Other' },
    { identifier: 'OPS-4', title: 'Mentions ENG-12 in text' },
    { identifier: 'ENG-12', title: 'The one' },
  ]
  expect(rankTaskReferences(refs, 'eng-12').map((ref) => ref.identifier)).toEqual(['ENG-12', 'ENG-120', 'OPS-4'])
  expect(rankTaskReferences(refs, '#12')[0]!.identifier).toBe('ENG-12')
})

test('rankTaskReferences prefers titles that start with the query, and keeps the server order otherwise', () => {
  const refs = [
    { identifier: 'A-1', title: 'Description hit' },
    { identifier: 'A-2', title: 'Fix the login' },
    { identifier: 'A-3', title: 'Login redirect' },
  ]
  expect(rankTaskReferences(refs, 'login').map((ref) => ref.identifier)).toEqual(['A-3', 'A-2', 'A-1'])
  expect(rankTaskReferences(refs, '').map((ref) => ref.identifier)).toEqual(['A-1', 'A-2', 'A-3'])
})

test('searchTaskReferences asks the search engine for tasks and keeps its order', async () => {
  const { QueryClient } = await import('@tanstack/react-query')
  const { searchTaskReferences } = await import('./taskReferences')
  const hit = (id: string, number: number, title: string) => ({
    kind: 'task', id, project_id: 'p1', project_key: 'ENG', project_name: 'Engineering', number, title, status_id: 's1',
    title_highlights: [], snippet: '', snippet_highlights: [], updated_at: 0,
  })
  const asked: string[] = []
  const original = globalThis.fetch
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input instanceof Request ? input.url : input))
    if (url.pathname.endsWith('/statuses')) return Response.json({ items: [{ id: 's1', project_id: 'p1', name: 'Todo', description: '', color: '#888', category: 'unstarted', position: 0, version: 1 }], next_cursor: null })
    if (url.pathname.endsWith('/projects')) return Response.json({ items: [{ id: 'p1', key: 'ENG', name: 'Engineering', color: '#888', version: 1 }], next_cursor: null })
    if (url.pathname.endsWith('/search')) {
      asked.push(`${url.searchParams.get('q')}:${url.searchParams.get('section')}`)
      // the engine's order: the exact ID, then a title hit, then a comment hit (not a task row)
      return Response.json({
        top: [],
        sections: [{ kind: 'tasks', total: 3, more: false, items: [hit('t12', 12, 'The one'), hit('t7', 7, 'Mail client'), { kind: 'task_comment', comment_id: 'c1' }] }],
        corrected: null,
        partial: false,
      })
    }
    return new Response('not found', { status: 404 })
  }) as unknown as typeof fetch
  try {
    const references = await searchTaskReferences(new QueryClient(), 'w1', 'ENG-12')
    expect(asked).toEqual(['ENG-12:tasks'])
    expect(references.map((reference) => reference.identifier)).toEqual(['ENG-12', 'ENG-7'])
    expect(references[0]).toMatchObject({ title: 'The one', projectName: 'Engineering', path: '/tasks/ENG-12' })
    expect(references[0]!.status?.name).toBe('Todo')
  } finally {
    globalThis.fetch = original
  }
})
