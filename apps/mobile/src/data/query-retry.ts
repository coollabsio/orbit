import { ApiProblem } from '@orbit/api/problem'

/**
 * The retry rule of every query. A 4xx answer stays the same on a new try, so the query fails at once and not after
 * three retries (1 + 2 + 4 s): a server older than the app answers 404 for a newer route, and a launch that waited on
 * such a route stayed blank for 7 s. A timeout (408), a rate limit (429), a 5xx or no answer still retry.
 */
export function retryQuery(failureCount: number, error: unknown): boolean {
  if (error instanceof ApiProblem && error.status >= 400 && error.status < 500 && error.status !== 408 && error.status !== 429) return false
  return failureCount < 3
}
