import { describe, expect, test } from 'bun:test'
import { createCallStore } from '@orbit/calls/store'
import type { CallPlatform } from '@orbit/calls/session'
import { FakePeerConnection, FakeStream, FakeTrack } from '@orbit/calls/testing/fakes'
import type { CallApi, CallView } from '@orbit/calls/types'
import type { CallKitEvent, CallKitNative, RingPayload } from '../../modules/orbit-callkit'
import { createCallKit, type CallKitContext } from './callkit'

const settle = () => new Promise((resolve) => setTimeout(resolve, 10))

function view(id: string, conversation: string): CallView {
  const me = { id: 'me', user_id: 'u-me', joined_at: 0, muted: false, deafened: false, camera: false, screen: false }
  return { id, conversation_id: conversation, started_by: 'u-dana', started_at: 0, route: 'p2p', sfu_epoch: 0, participants: [me], invites: [] }
}

function ring(callId: string, workspaceId = 'w1'): RingPayload {
  return { call_id: callId, workspace_id: workspaceId, conversation_id: `dm-${callId}`, caller: 'Dana', title: 'Dana', video: false }
}

function harness({ open = [] as CallView[], joinFails = false } = {}) {
  const calls: string[] = []
  let listener: (event: CallKitEvent) => void = () => {}
  const native: CallKitNative = {
    listen(next) {
      listener = next
      return () => {}
    },
    voipToken: async () => null,
    startCall: (callId) => void calls.push(`start ${callId}`),
    reportConnected: (callId) => void calls.push(`connected ${callId}`),
    setMuted: (callId, muted) => void calls.push(`muted ${callId} ${muted}`),
    endCall: (callId) => void calls.push(`end ${callId}`),
    keepRunning: () => {},
    playSound: () => {},
    startLoop: () => {},
    stopLoop: () => {},
  }
  const api: CallApi = {
    join: async (conversationId) => {
      if (joinFails) throw new Error('nope')
      // The call that is open in the conversation, else a new one.
      const call = open.find((entry) => entry.conversation_id === conversationId) ?? view(`call-${conversationId}`, conversationId)
      return { call, participant_id: 'me', ice_servers: [], limits: { p2p_limit: 4, camera_max_kbps: 2500, screen_max_height: 1440, screen_max_fps: 30 } }
    },
    leave: async (callId) => void calls.push(`api leave ${callId}`),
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
  const store = createCallStore({ platform, deviceId: () => 'app', noise: () => 'standard', timers: false })
  const control = createCallKit(native, store, { ringGraceMs: 30 })
  const selected: string[] = []
  const context: CallKitContext = {
    workspaceId: 'w1',
    selectWorkspace: (id) => void selected.push(id),
    decline: async (workspaceId, callId) => void calls.push(`decline ${workspaceId} ${callId}`),
    registerToken: async () => 'device-1',
    removeDevice: async (id) => void calls.push(`remove ${id}`),
  }
  return { store, control, calls, selected, context, emit: (event: CallKitEvent) => listener(event), attach: () => store.attachWorkspace('w1', api, async () => open) }
}

describe('CallKit', () => {
  test('an answer on the call screen joins the call and tells CallKit', async () => {
    const { store, control, calls, context, emit, attach } = harness({ open: [view('c1', 'dm-c1')] })
    await attach()
    control.setContext(context)
    emit({ type: 'answer', callId: 'c1', payload: ring('c1') })
    await settle()
    expect(store.get().active?.conversationId).toBe('dm-c1')
    // CallKit has the call already: the app does not start it there again.
    expect(calls.filter((call) => call.startsWith('start'))).toEqual([])
  })

  test('an answer that cannot join ends the call screen', async () => {
    const { control, calls, context, emit, attach } = harness({ open: [] })
    await attach()
    control.setContext(context)
    emit({ type: 'answer', callId: 'c1', payload: ring('c1') })
    await settle()
    expect(calls).toContain('end c1')
  })

  test('hanging up while the answer joins leaves the call once it is in', async () => {
    const { store, control, calls, context, emit, attach } = harness({ open: [view('c1', 'dm-c1')] })
    await attach()
    control.setContext(context)
    emit({ type: 'answer', callId: 'c1', payload: ring('c1') })
    emit({ type: 'end', callId: 'c1', payload: ring('c1') })
    await settle()
    expect(store.get().active).toBeNull()
    expect(calls).not.toContain('decline w1 c1')
  })

  test('an answer before sign-in waits, and one of another workspace shows that workspace first', async () => {
    const { control, calls, context, selected, emit, attach } = harness({ open: [view('c1', 'dm-c1')] })
    emit({ type: 'answer', callId: 'c1', payload: ring('c1', 'w2') })
    await attach()
    control.setContext(context)
    expect(selected).toEqual(['w2'])
    expect(calls).toEqual([])
  })

  test('hanging up a ring declines it; hanging up a call leaves it', async () => {
    const { store, control, calls, context, emit, attach } = harness({ open: [view('c2', 'dm-c2')] })
    await attach()
    control.setContext(context)
    // A ring the app never heard of (it was not running): declined from the push's workspace.
    emit({ type: 'end', callId: 'c1', payload: ring('c1') })
    expect(calls).toContain('decline w1 c1')
    emit({ type: 'answer', callId: 'c2', payload: ring('c2') })
    await settle()
    emit({ type: 'end', callId: 'c2' })
    await settle()
    expect(store.get().active).toBeNull()
    // CallKit ended it already.
    expect(calls).not.toContain('end c2')
  })

  test('a call joined in the app becomes a CallKit call, and leaving ends it there', async () => {
    const { store, control, calls, context, attach } = harness()
    await attach()
    control.setContext(context)
    await store.joinCall('general', { video: false })
    await settle()
    expect(calls).toContain('start call-general')
    await store.leaveCall()
    await settle()
    expect(calls).toContain('end call-general')
  })

  test('mute follows both ways without an echo', async () => {
    const { store, control, calls, context, emit, attach } = harness()
    await attach()
    control.setContext(context)
    await store.joinCall('general', { video: false })
    emit({ type: 'mute', callId: 'call-general', muted: true })
    await settle()
    expect(store.get().active?.local.muted).toBe(true)
    expect(calls.filter((call) => call.startsWith('muted'))).toEqual([])
    store.toggleMute()
    await settle()
    expect(calls).toContain('muted call-general false')
  })

  test('a hold mutes the microphone and gives it back after', async () => {
    const { store, control, context, emit, attach } = harness()
    await attach()
    control.setContext(context)
    await store.joinCall('general', { video: false })
    emit({ type: 'hold', callId: 'call-general', held: true })
    expect(store.get().active?.local.muted).toBe(true)
    emit({ type: 'hold', callId: 'call-general', held: false })
    expect(store.get().active?.local.muted).toBe(false)
  })

  test('the VoIP token registers once signed in', async () => {
    const { control, context, emit } = harness()
    const tokens: string[] = []
    emit({ type: 'token', token: 'ab12' })
    expect(control.registered()).toBe(false)
    control.setContext({ ...context, registerToken: async (token) => (tokens.push(token) > 0 ? 'device-1' : null) })
    await settle()
    expect(tokens).toEqual(['ab12'])
    expect(control.registered()).toBe(true)
  })

  test('a pushed ring stays quiet in the app while the call screen rings, and rings in the app if it never comes', async () => {
    const { control, context, emit } = harness()
    control.setContext(context)
    emit({ type: 'token', token: 'ab12' })
    await settle()
    const shown = { system: true, call: { id: 'c1' } }
    const missing = { system: true, call: { id: 'c2' } }
    emit({ type: 'ring', callId: 'c1' })
    expect(control.ringsInApp(shown)).toBe(false)
    expect(control.ringsInApp(missing)).toBe(false)
    await new Promise((resolve) => setTimeout(resolve, 50))
    expect(control.ringsInApp(shown)).toBe(false)
    // Apple never showed it here (it refused this phone's push): the app rings.
    expect(control.ringsInApp(missing)).toBe(true)
    // A ring the server did not push rings in the app at once.
    expect(control.ringsInApp({ system: false, call: { id: 'c3' } })).toBe(true)
  })

  test('sign-out removes the VoIP device from the server', async () => {
    const { control, calls, context, emit } = harness()
    control.setContext(context)
    emit({ type: 'token', token: 'ab12' })
    await settle()
    await control.signOut()
    expect(calls).toContain('remove device-1')
    expect(control.registered()).toBe(false)
  })
})
