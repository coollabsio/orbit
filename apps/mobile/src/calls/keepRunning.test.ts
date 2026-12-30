import { expect, test } from 'bun:test'
import { keepRunning } from './keepRunning'

function fakeStore() {
  const listeners = new Set<() => void>()
  let active: { state: string } | null = null
  return {
    store: {
      get: () => ({ active }),
      subscribe: (listener: () => void) => {
        listeners.add(listener)
        return () => listeners.delete(listener)
      },
    } as unknown as Parameters<typeof keepRunning>[0],
    set(state: string | null) {
      active = state === null ? null : { state }
      for (const listener of [...listeners]) listener()
    },
  }
}

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

test('each call starts the task once, and the task ends with the call', async () => {
  const { store, set } = fakeStore()
  let starts = 0
  const task = keepRunning(store, () => starts++)
  set('joining')
  set('joined')
  expect(starts).toBe(1)
  let ended = false
  void task().then(() => (ended = true))
  set('reconnecting')
  await settle()
  expect(ended).toBe(false)
  set(null)
  await settle()
  expect(ended).toBe(true)
  set('joining')
  expect(starts).toBe(2)
})

test('a task that starts after the call ended ends at once', async () => {
  const { store, set } = fakeStore()
  const task = keepRunning(store, () => {})
  set('joined')
  set('ended')
  await task()
})
