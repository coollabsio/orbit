import { expect, test } from 'bun:test'
import { nativeCallSounds } from './sounds'

function harness(withModule: boolean) {
  const calls: string[] = []
  const player = nativeCallSounds({
    module: withModule
      ? {
          playSound: (name) => void calls.push(`play ${name}`),
          startLoop: (name, ring) => void calls.push(`loop ${name}${ring ? ' ring' : ''}`),
          stopLoop: () => void calls.push('stop'),
        }
      : null,
    vibrate: (on) => void calls.push(on ? 'vibrate' : 'still'),
    systemRing: (on) => void calls.push(on ? 'system ring' : 'system ring off'),
  })
  return { player, calls }
}

test('the sounds play from the call module, and the ring vibrates too', () => {
  const { player, calls } = harness(true)
  player.play('peerJoin')
  player.loop('ring')
  player.loop('ringback')
  player.loop(null)
  expect(calls).toEqual(['play call_peer_join', 'loop call_ring ring', 'vibrate', 'still', 'loop call_ringback', 'stop'])
})

test('without the call module the phone rings with its own ringtone and plays nothing else', () => {
  const { player, calls } = harness(false)
  player.play('join')
  player.loop('ringback')
  player.loop('ring')
  player.loop(null)
  expect(calls).toEqual(['system ring', 'system ring off'])
})
