import { createClient } from './generated/client/index'
import { CONTRACT_ID } from './generated/contract'
import { ApiProblem, isPaymentRequired, parseProblem } from './problem'

export interface OrbitClientOptions {
  baseUrl: string
  credentials?: RequestCredentials
  /** Sent on every request, as a proxy in front of the server needs them (a Cloudflare Access service token). */
  headers?: Record<string, string>
  /** Read on every request, so a token that changes after sign-in is picked up. */
  token?: () => string | null | undefined
  fetch?: (request: Request) => Promise<Response>
  onUnauthorized?: () => void
  /** Orbit Cloud refused a write: the workspace is read-only or at a trial limit. */
  onPaymentRequired?: (detail: string) => void
}

export function createOrbitClient(options: OrbitClientOptions) {
  const client = createClient({
    baseUrl: options.baseUrl,
    credentials: options.credentials,
    fetch: options.fetch as typeof globalThis.fetch,
    headers: { ...options.headers, 'X-Orbit-Contract': CONTRACT_ID },
  })

  const { token } = options
  if (token) {
    client.interceptors.request.use((request) => {
      const value = token()
      if (value) request.headers.set('Authorization', `Bearer ${value}`)
      return request
    })
  }

  client.interceptors.response.use(async (response, request) => {
    if (leftTheServer(request, response)) throw proxyProblem(request)
    if (response.ok) return response
    const problem = await parseProblem(response)
    if (problem.status === 401 && problem.code === 'authentication_required') {
      options.onUnauthorized?.()
    }
    if (isPaymentRequired(problem)) options.onPaymentRequired?.(problem.detail)
    throw problem
  })
  return client
}

/**
 * Orbit never redirects an API call to another origin. When the answer comes from one, a proxy in front of the server
 * (such as Cloudflare Access) sent the request to its own sign-in page, and the body is that page, not Orbit's JSON.
 */
function leftTheServer(request: Request, response: Response): boolean {
  if (!response.url) return false
  return new URL(response.url).origin !== new URL(request.url).origin
}

function proxyProblem(request: Request): ApiProblem {
  return new ApiProblem({
    type: 'about:blank',
    title: 'Blocked by a proxy',
    status: 502,
    code: 'proxy_redirect',
    detail:
      'A proxy in front of this server (for example Cloudflare Access) sent the request to its own sign-in page. Add a Cloudflare Access service token for this server, or let /api/ through without the proxy sign-in.',
    instance: new URL(request.url).pathname,
    request_id: 'unknown',
  })
}
