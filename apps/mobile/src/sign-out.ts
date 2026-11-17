/** Work that needs the session before sign-out ends it (an iPhone removes its VoIP token, so calls stop ringing it). */
const hooks = new Set<() => Promise<void>>()

/** Runs `hook` before each sign-out; returns the function that stops it. */
export function beforeSignOut(hook: () => Promise<void>): () => void {
  hooks.add(hook)
  return () => hooks.delete(hook)
}

/** Runs the hooks; one that fails does not stop the sign-out. */
export async function runBeforeSignOut(): Promise<void> {
  await Promise.all([...hooks].map((hook) => hook().catch((error: unknown) => console.warn('[sign-out]', error))))
}
