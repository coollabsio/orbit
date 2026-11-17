import { describe, expect, test } from 'bun:test'
import { createCallStore } from './store'
import type { CallPlatform } from './session'
import { FakePeerConnection, FakeStream, FakeTrack } from './testing/fakes'
import type { CallApi, CallView } from './types'

function view(id: string, conversation: string, participants: string[]): CallView {
  return {
    id,
    conversation_id: conversation,
    started_by: 'u1',
    started_at: 0,
    route: 'p2p',
    sfu_epoch: 0,
    participants: participants.map((pid, index) => ({ id: pid, user_id: `u-${pid}`, joined_at: index, muted: false, deafened: false, camera: false, screen: false })),
    invites: [],
  }
}

function harness() {
  const left: string[] = []
  const api: CallApi = {
    join: async (conversationId) => ({
      call: view(`call-${conversationId}`, conversationId, ['me']),
      participant_id: 'me',
      ice_servers: [],
      limits: { p2p_limit: 4, camera_max_kbps: 2500, screen_max_height: 1440, screen_max_fps: 30 },
    }),
    leave: async (callId) => void left.push(callId),
    patch: async () => {},
    heartbeat: async () => {},
    signal: async () => {},
    sfuSignal: async () => {},
    signals: async () => [],
  }
  const platform: CallPlatform = {
    createPeerConnection: () => new FakePeerConnection('pc') as unknown as RTCPeerConnection,
    getMic: async () => new FakeStream([new FakeTrack('audio')]) as unknown as MediaStream,
    getCamera: async () => new FakeStream([new FakeTrack('video')]) as unknown as MediaStream,
  }
  const rings: boolean[] = []
  const store = createCallStore({ platform, deviceId: () => 'tab', noise: () => 'standard', onRinging: (on) => rings.push(on), timers: false, ringMs: 50 })
  return { store, api, left, rings }
}

describe('createCallStore', () => {
  test('rings of another workspace are ignored; rings of this one ring', async () => {
    const { store, api, rings } = harness()
    await store.attachWorkspace('w1', api, async () => [])
    store.handleWire('w1', { type: 'call.ring', workspace_id: 'w2', call: view('c9', 'dm', ['x']), from: 'u2' })
    expect(store.get().calls.ringing).toEqual({})
    store.handleWire('w1', { type: 'call.ring', workspace_id: 'w1', call: view('c1', 'dm', ['x']), from: 'u2' })
    expect(Object.keys(store.get().calls.ringing)).toEqual(['c1'])
    expect(rings.at(-1)).toBe(true)
  })

  test('joining a second conversation leaves the first call', async () => {
    const { store, api, left } = harness()
    await store.attachWorkspace('w1', api, async () => [])
    await store.joinCall('a', { video: false })
    expect(store.get().active?.conversationId).toBe('a')
    await store.joinCall('b', { video: false })
    expect(left).toEqual(['call-a'])
    expect(store.get().active?.conversationId).toBe('b')
  })

  test('accepting a ring stops the ring sound and joins its conversation', async () => {
    const { store, api, rings } = harness()
    await store.attachWorkspace('w1', api, async () => [])
    store.handleWire('w1', { type: 'call.ring', workspace_id: 'w1', call: view('c1', 'dm', ['x']), from: 'u2' })
    await store.acceptRing('c1', { video: false })
    expect(store.get().active?.conversationId).toBe('dm')
    expect(rings.at(-1)).toBe(false)
  })

  test('a call that ends on the server ends the session and clears it', async () => {
    const { store, api } = harness()
    await store.attachWorkspace('w1', api, async () => [])
    await store.joinCall('a', { video: false })
    store.handleWire('w1', { type: 'call.ended', call_id: 'call-a', conversation_id: 'a' })
    await Promise.resolve()
    expect(store.get().active).toBeNull()
    expect(store.get().session).toBeNull()
  })

  test('another workspace attached drops the old calls', async () => {
    const { store, api } = harness()
    await store.attachWorkspace('w1', api, async () => [view('c1', 'a', ['x'])])
    expect(Object.keys(store.get().calls.calls)).toEqual(['a'])
    await store.attachWorkspace('w2', api, async () => [])
    expect(store.get().calls.calls).toEqual({})
  })
})

describe('store upkeep', () => {
  test('a ring that never hears its stop ends by itself', async () => {
    const { store, api } = harness()
    await store.attachWorkspace('w1', api, async () => [])
    store.handleWire('w1', { type: 'call.ring', workspace_id: 'w1', call: view('c1', 'dm', ['x']), from: 'u2' })
    expect(Object.keys(store.get().calls.ringing)).toEqual(['c1'])
    await new Promise((resolve) => setTimeout(resolve, 80))
    expect(store.get().calls.ringing).toEqual({})
  })

  test('answering from outside the app joins an open call even without its ring', async () => {
    const { store, api } = harness()
    let open: CallView[] = []
    await store.attachWorkspace('w1', api, async () => open)
    // The call started after the list was read: answering reads it again.
    open = [view('c1', 'dm', ['x'])]
    await store.answerCall('c1', 'dm', { video: false })
    expect(store.get().active?.conversationId).toBe('dm')
  })

  test('answering a call that ended starts no new call', async () => {
    const { store, api } = harness()
    await store.attachWorkspace('w1', api, async () => [view('c2', 'dm', ['x'])])
    await expect(store.answerCall('c1', 'dm', { video: false })).rejects.toThrow('The call ended.')
    expect(store.get().active).toBeNull()
  })

  test('a ring the system call screen rings for plays no ring in the app', async () => {
    const { api } = harness()
    const rings: boolean[] = []
    const store = createCallStore({
      platform: { createPeerConnection: () => new FakePeerConnection('pc') as unknown as RTCPeerConnection, getMic: async () => new FakeStream([]) as unknown as MediaStream, getCamera: async () => new FakeStream([]) as unknown as MediaStream },
      deviceId: () => 'app',
      noise: () => 'standard',
      onRinging: (on) => rings.push(on),
      ringsHere: (ring) => !ring.system,
      timers: false,
    })
    await store.attachWorkspace('w1', api, async () => [])
    store.handleWire('w1', { type: 'call.ring', workspace_id: 'w1', call: view('c1', 'dm', ['x']), from: 'u2', system: true })
    expect(Object.keys(store.get().calls.ringing)).toEqual(['c1'])
    expect(rings).toEqual([])
    store.handleWire('w1', { type: 'call.ring', workspace_id: 'w1', call: view('c2', 'dm2', ['x']), from: 'u3', system: false })
    expect(rings).toEqual([true])
  })

  test('refresh reads the open calls again', async () => {
    const { store, api } = harness()
    let open = [view('c1', 'a', ['x'])]
    await store.attachWorkspace('w1', api, async () => open)
    open = []
    await store.refresh()
    expect(store.get().calls.calls).toEqual({})
  })
})
