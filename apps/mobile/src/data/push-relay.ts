/**
 * The push relay holds the APNs key for every Orbit server. It turns this device's APNs token into an opaque `device`
 * blob and a `device_key`; the Orbit server stores those and sends notifications through the relay.
 */

/** `sandbox` for a development build, `production` for TestFlight and the App Store. */
export type ApnsEnvironment = 'production' | 'sandbox'

export interface RelayDevice {
  device: string
  device_key: string
}

/** `bad_request` and `rate_limited` come from the relay; `unreachable` and `bad_response` from this client. */
export type PushRelayErrorCode = 'bad_request' | 'rate_limited' | 'unreachable' | 'bad_response'

const MESSAGES: Record<PushRelayErrorCode, string> = {
  bad_request: 'The push relay refused this device.',
  rate_limited: 'The push relay is busy. Try again in a minute.',
  unreachable: 'The push relay could not be reached.',
  bad_response: 'The push relay sent an answer the app does not understand.',
}

export class PushRelayError extends Error {
  constructor(readonly code: PushRelayErrorCode) {
    super(MESSAGES[code])
    this.name = 'PushRelayError'
  }
}

const TIMEOUT_MS = 10_000

const relayCode = (body: unknown, status: number): PushRelayErrorCode => {
  const error = typeof body === 'object' && body !== null ? (body as { error?: unknown }).error : undefined
  if (error === 'bad_request' || error === 'rate_limited') return error
  if (status === 429) return 'rate_limited'
  if (status >= 400 && status < 500) return 'bad_request'
  return 'unreachable'
}

const isRelayDevice = (body: unknown): body is RelayDevice => {
  if (typeof body !== 'object' || body === null) return false
  const { device, device_key } = body as Record<string, unknown>
  return typeof device === 'string' && device !== '' && typeof device_key === 'string' && /^[0-9a-f]{64}$/i.test(device_key)
}

/** `POST <relayUrl>/push/v1/devices`. Throws a `PushRelayError`. */
export async function registerWithRelay(relayUrl: string, body: { token: string; environment: ApnsEnvironment }): Promise<RelayDevice> {
  const abort = new AbortController()
  const timer = setTimeout(() => abort.abort(), TIMEOUT_MS)
  let response: Response
  let json: unknown
  try {
    response = await fetch(`${relayUrl.replace(/\/+$/, '')}/push/v1/devices`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
      signal: abort.signal,
    })
    json = await response.json().catch(() => null)
  } catch {
    throw new PushRelayError('unreachable')
  } finally {
    clearTimeout(timer)
  }
  if (!response.ok) throw new PushRelayError(relayCode(json, response.status))
  if (!isRelayDevice(json)) throw new PushRelayError('bad_response')
  return { device: json.device, device_key: json.device_key }
}
