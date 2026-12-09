import { expect, test } from 'bun:test'
import { ApiProblem } from '@orbit/api/problem'

import { INDEXING_RETRY_MS, refetchWhileIndexing, retryRows, viewProblem } from './errors'

const problem = (status: number, code: string, detail: string) =>
  new ApiProblem({ type: 'about:blank', title: 'Problem', status, code, detail, instance: '/query', request_id: 'r' })

const indexing = problem(503, 'database_indexing', 'This database is being indexed. Try again in a minute.')
const unsupported = problem(422, 'database_query_unsupported', 'Sort by "Today" (it reads the time) is not supported in a database this large.')

test('a refused view query shows the server sentence and is not retried', () => {
  expect(viewProblem(indexing)).toBe('This database is being indexed. Try again in a minute.')
  expect(viewProblem(unsupported)).toContain('Sort by "Today"')
  expect(viewProblem(problem(500, 'internal_error', 'x'))).toBeNull()
  expect(retryRows(0, indexing)).toBe(false)
  expect(retryRows(0, unsupported)).toBe(false)
  expect(retryRows(0, problem(400, 'invalid_cursor', 'x'))).toBe(false)
  expect(retryRows(1, new Error('network'))).toBe(true)
  expect(retryRows(2, new Error('network'))).toBe(false)
})

test('only an indexing answer is asked again later', () => {
  expect(refetchWhileIndexing({ state: { error: indexing } })).toBe(INDEXING_RETRY_MS)
  expect(refetchWhileIndexing({ state: { error: unsupported } })).toBe(false)
  expect(refetchWhileIndexing({ state: { error: null } })).toBe(false)
})
