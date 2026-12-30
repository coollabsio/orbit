import type { CallStore } from '@orbit/calls/store'

/**
 * Runs `start` at the start of each call. Returns the headless task it starts: it ends with the call, so JavaScript's
 * timers (the call's heartbeat) run as long as the call.
 */
export function keepRunning(store: Pick<CallStore, 'get' | 'subscribe'>, start: () => void): () => Promise<void> {
  const inCall = () => {
    const { active } = store.get()
    return active !== null && active.state !== 'ended'
  }
  let running = false
  store.subscribe(() => {
    if (inCall() === running) return
    running = !running
    if (running) start()
  })
  return () =>
    new Promise((resolve) => {
      // The call ended before the task started.
      if (!inCall()) return resolve()
      const stop = store.subscribe(() => {
        if (inCall()) return
        stop()
        resolve()
      })
    })
}
