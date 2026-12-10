import { ApiProblem } from '@orbit/api/problem'

/** The message for a failed database write: the lock, the row cap and a conflict have their own words. */
export function databaseErrorMessage(error: unknown, fallback: string): string {
  if (error instanceof ApiProblem) {
    if (error.code === 'page_locked') return 'This database is locked. Unlock it to change its properties and views.'
    if (error.code === 'database_row_limit') return 'This database has the most rows it can hold (50,000).'
    if (error.code === 'database_last_view') return 'A database needs at least one view.'
    if (error.code === 'database_button_rate_limit') return 'Too many button presses. Try again in a moment.'
    if (error.code === 'conflict') return 'This row changed somewhere else. The table now shows the latest version.'
    if (error.code === 'validation_failed') return validationMessage(error.detail, fallback)
    if (error.status === 422) return error.detail
  }
  return fallback
}

/** A `validation_failed` detail is the path of the field the server refused (`actions[1].values.<id>`), not a sentence. */
function validationMessage(field: string, fallback: string): string {
  const action = /^actions\[(\d+)\]/.exec(field)
  if (action) {
    const reason = field.includes('.values.') ? ': one of its values does not fit its property' : ''
    return `Action ${Number(action[1]) + 1} of this button cannot run${reason}. Edit the button.`
  }
  if (field.endsWith('.too_many_links')) return 'This cell links more than 100 pages. Edit the links from the other database.'
  return fallback
}

/** How long a view query that the server answered `503 database_indexing` waits before it asks again, when the answer has no Retry-After. */
export const INDEXING_RETRY_MS = 30_000

/**
 * Why the server refuses a view's query of a database over 5,000 rows, as a sentence for the view: it is being
 * indexed (`503 database_indexing`), or a term needs every row (`422 database_query_unsupported`). Else null.
 */
export function viewProblem(error: unknown): string | null {
  return error instanceof ApiProblem && (error.code === 'database_indexing' || error.code === 'database_query_unsupported') ? error.detail : null
}

/** A rows query's `retry`: not after a refused cursor or a `viewProblem`, else twice. */
export function retryRows(count: number, error: unknown): boolean {
  return !(error instanceof ApiProblem && error.code === 'invalid_cursor') && viewProblem(error) === null && count < 2
}

/**
 * A rows query's `refetchInterval`: an indexing answer is asked again after its Retry-After (a few seconds when only
 * edited rows wait, 30 during a full pass), or `INDEXING_RETRY_MS` without one, as it ends by itself.
 */
export function refetchWhileIndexing(query: { state: { error: unknown } }): number | false {
  const error = query.state.error
  if (!(error instanceof ApiProblem) || error.code !== 'database_indexing') return false
  return error.retryAfter === null ? INDEXING_RETRY_MS : Math.max(1, error.retryAfter) * 1000
}
