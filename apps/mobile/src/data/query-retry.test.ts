import { expect, test } from 'bun:test'
import { ApiProblem } from '@orbit/api/problem'

import { retryQuery } from './query-retry'

const problem = (status: number) => new ApiProblem({ type: 'about:blank', title: 'x', status, code: 'x', detail: 'x', instance: '/' } as ConstructorParameters<typeof ApiProblem>[0])

test('a 4xx answer is not tried again', () => {
  expect(retryQuery(0, problem(404))).toBe(false)
  expect(retryQuery(0, problem(403))).toBe(false)
})

test('a timeout, a rate limit, a 5xx or a network error retries up to three times', () => {
  for (const error of [problem(408), problem(429), problem(503), new TypeError('Network request failed')]) {
    expect(retryQuery(0, error)).toBe(true)
    expect(retryQuery(2, error)).toBe(true)
    expect(retryQuery(3, error)).toBe(false)
  }
})
