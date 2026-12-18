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
  /** Empty when this build can get push notifications; otherwise why it cannot. */
  push: string
}

/** The app's own page to choose the server (not a route of this web app). */
export const APP_SERVER_PAGE = '/__orbit/server'

function bridge(): Bridge | null {
  if (typeof window === 'undefined' || typeof navigator === 'undefined') return null
  const mygo = (window as { mygo?: Partial<Bridge> }).mygo
  return /\bOrbitApp\//.test(navigator.userAgent) && typeof mygo?.call === 'function' ? (mygo as Bridge) : null
}

export function inOrbitApp(): boolean {
  return bridge() !== null
}

function call<T>(method: string): Promise<T> {
  const app = bridge()
  return app ? app.call<T>(`OrbitApp.${method}`) : Promise.reject(new Error('Not in the Orbit app'))
}

export function orbitAppInfo(): Promise<OrbitAppInfo> {
  return call<OrbitAppInfo>('Info')
}

/** Asks the system for permission and registers this phone with the Orbit server (APNs or Firebase). */
export function enableAppPush(): Promise<void> {
  return call<void>('EnablePush')
}

/** `https://app.orbit.so` as `app.orbit.so`; an http server keeps its scheme. */
export function serverLabel(server: string): string {
  return server.startsWith('https://') ? server.slice('https://'.length) : server
}
