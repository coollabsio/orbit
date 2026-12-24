/**
 * Orbit's iOS, Android and desktop app (apps/mygo) shows this web app in a web view. It serves the page itself,
 * forwards /api to the server the user chose and adds `window.mygo`, through which the page calls the app's
 * `OrbitApp` service (apps/mygo/main.go). Outside the app, `inOrbitApp()` is false and nothing here runs.
 */
type Bridge = { call: <T>(method: string, ...args: unknown[]) => Promise<T> }

export type OrbitAppInfo = {
  /** The Orbit server the app is connected to, e.g. `https://app.orbit.so`. */
  server: string
  version: string
  /** The Orbit version of the web app the app embeds, e.g. `0.6.0`; empty when unknown. */
  web: string
  /** Empty when this build can get push notifications; otherwise why it cannot. */
  push: string
}

/** The app's own page to choose the server (not a route of this web app). */
export const APP_SERVER_PAGE = '/__orbit/server'

/**
 * Where the system's browser sends a provider or passkey sign-in back to the app (the server allows it for native
 * clients). The app opens it as `/login/callback#handoff=…`, which trades the handoff with this tab's verifier.
 */
export const APP_REDIRECT = 'orbit://auth/callback'

function bridge(): Bridge | null {
  if (typeof window === 'undefined' || typeof navigator === 'undefined') return null
  const mygo = (window as { mygo?: Partial<Bridge> }).mygo
  return /\bOrbitApp\//.test(navigator.userAgent) && typeof mygo?.call === 'function' ? (mygo as Bridge) : null
}

export function inOrbitApp(): boolean {
  return bridge() !== null
}

function call<T>(method: string, ...args: unknown[]): Promise<T> {
  const app = bridge()
  return app ? app.call<T>(`OrbitApp.${method}`, ...args) : Promise.reject(new Error('Not in the Orbit app'))
}

export function orbitAppInfo(): Promise<OrbitAppInfo> {
  return call<OrbitAppInfo>('Info')
}

/** Asks the system for permission and registers this phone with the Orbit server (APNs or Firebase). */
export function enableAppPush(): Promise<void> {
  return call<void>('EnablePush')
}

/** Opens an http(s) page in the system's browser. */
export function openInBrowser(url: string): Promise<void> {
  return call<void>('OpenBrowser', url)
}

/**
 * The origin of links that leave this page: copied, shared or saved in content. In the app the page's own origin is
 * the app's loopback address, so links use the server's (the `orbit-app-server` meta tag the app adds to index.html).
 */
export function linkOrigin(): string {
  if (inOrbitApp()) {
    const server = document.querySelector<HTMLMetaElement>('meta[name="orbit-app-server"]')?.content
    if (server && URL.canParse(server)) return new URL(server).origin
  }
  return window.location.origin
}

/** `https://app.orbit.so` as `app.orbit.so`; an http server keeps its scheme. */
export function serverLabel(server: string): string {
  return server.startsWith('https://') ? server.slice('https://'.length) : server
}

function parseVersion(value: string): { core: number[]; pre: boolean } | null {
  const match = /^v?(\d+)\.(\d+)\.(\d+)(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$/.exec(value.trim())
  return match ? { core: [Number(match[1]), Number(match[2]), Number(match[3])], pre: match[4] !== undefined } : null
}

/**
 * Whether the server runs an older Orbit than the web app the app embeds. A server without a version (before 0.4.0)
 * is older; a version that is not `x.y.z` (a development build) is not compared.
 */
export function serverIsOlder(server: string | null | undefined, web: string): boolean {
  const ours = parseVersion(web)
  if (!ours) return false
  if (!server) return true
  const theirs = parseVersion(server)
  if (!theirs) return false
  for (let i = 0; i < 3; i++) {
    if (theirs.core[i] !== ours.core[i]) return theirs.core[i] < ours.core[i]
  }
  return theirs.pre && !ours.pre
}
