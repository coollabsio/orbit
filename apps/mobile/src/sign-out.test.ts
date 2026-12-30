import { expect, test } from 'bun:test'
import { beforeSignOut, runBeforeSignOut } from './sign-out'

test('runs every hook, and one that fails or hangs does not stop the sign-out', async () => {
  const ran: string[] = []
  const stops = [
    beforeSignOut(async () => {
      throw new Error('no network')
    }),
    beforeSignOut(async () => void ran.push('call')),
    beforeSignOut(() => new Promise(() => {})),
  ]
  await runBeforeSignOut(10)
  expect(ran).toEqual(['call'])
  for (const stop of stops) stop()
  await runBeforeSignOut(10)
  expect(ran).toEqual(['call'])
})
