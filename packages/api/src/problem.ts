import type { Problem } from './generated/types.gen'

export type ProblemDocument = Problem

export interface FieldError {
  path: string[]
  message: string
}

export class ApiProblem extends Error {
  readonly problem: ProblemDocument
  /** The response's `Retry-After` in seconds, when it sent one. */
  readonly retryAfter: number | null

  constructor(problem: ProblemDocument, retryAfter: number | null = null) {
    super(problem.detail)
    this.name = 'ApiProblem'
    this.problem = problem
    this.retryAfter = retryAfter
  }

  get status() {
    return this.problem.status
  }

  get code() {
    return this.problem.code
  }

  get detail() {
    return this.problem.detail
  }
}

/** Orbit Cloud refused a write because of billing: the workspace is read-only or at a trial limit. */
export function isPaymentRequired(error: unknown): error is ApiProblem {
  return error instanceof ApiProblem && error.status === 402 && (error.code === 'workspace_read_only' || error.code === 'trial_limit_reached')
}

export function fieldErrors(error: ApiProblem): FieldError[] {
  return Object.entries(error.problem.errors ?? {})
    .sort(([left], [right]) => left.localeCompare(right))
    .flatMap(([field, messages]) =>
      messages.map((message) => ({
        path: field.replaceAll('[', '.').replaceAll(']', '').split('.').filter(Boolean),
        message,
      })),
    )
}

export async function parseProblem(response: Response): Promise<ApiProblem> {
  const contentType = response.headers.get('content-type') ?? ''
  if (contentType.includes('json')) {
    try {
      const value: unknown = await response.clone().json()
      if (isProblem(value)) return new ApiProblem(value, retryAfterSeconds(response.headers.get('retry-after')))
    } catch {
      // Fall through to a safe generic error.
    }
  }

  return new ApiProblem({
    type: 'about:blank',
    title: 'Request failed',
    status: response.status,
    code: 'http_error',
    detail: 'The server could not complete the request.',
    instance: new URL(response.url || 'http://localhost/').pathname,
    request_id: response.headers.get('x-request-id') ?? 'unknown',
  })
}

/** A `Retry-After` of seconds; an HTTP date or anything else is null. */
function retryAfterSeconds(header: string | null): number | null {
  if (header === null || !/^\d+$/.test(header.trim())) return null
  return Number(header.trim())
}

function isProblem(value: unknown): value is ProblemDocument {
  if (!value || typeof value !== 'object') return false
  const problem = value as Record<string, unknown>
  return (
    typeof problem.type === 'string' &&
    typeof problem.title === 'string' &&
    typeof problem.status === 'number' &&
    typeof problem.code === 'string' &&
    typeof problem.detail === 'string' &&
    typeof problem.instance === 'string' &&
    typeof problem.request_id === 'string'
  )
}

/**
 * The server's reason when a file did not fit in the workspace's storage quota (`storage_quota_exceeded`), else
 * `null`. Looks through one `cause`, as an upload queue wraps the error of the file that failed.
 */
export function storageQuotaDetail(error: unknown): string | null {
  const problem = error instanceof ApiProblem ? error : error instanceof Error ? error.cause : null
  return problem instanceof ApiProblem && problem.code === 'storage_quota_exceeded' ? problem.detail : null
}
