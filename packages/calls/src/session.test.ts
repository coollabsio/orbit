import { describe, expect, test } from 'bun:test'

import { CallSession, type CallPlatform } from './session'
import { FakePeerConnection, FakeStream, FakeTrack, settle } from './testing/fakes'
import type { CallApi, CallFlags, CallJoin, CallSignalView, CallView } from './types'

function view(participants: string[]): CallView {
  return {
    id: 'call-1',
    conversation_id: 'conv',
    started_by: 'u-me',
    started_at: 0,
    route: 'p2p',
    participants: participants.map((id, index) => ({
      id,
      user_id: id === 'p-me' ? 'u-me' : `u-${id}`,
      joined_at: index,
      muted: false,
      deafened: false,
      camera: false,
      screen: false,
    })),
    invites: [],
  }
}

function harness(stored: CallSignalView[] = [], options: { cameraFails?: boolean } = {}) {
  const calls: { method: string; args: unknown[] }[] = []
  const peers: FakePeerConnection[] = []
  const mic = new FakeTrack('audio')
  const api: CallApi = {
    async join(): Promise<CallJoin> {
      calls.push({ method: 'join', args: [] })
      return {
        call: view(['p-me']),
        participant_id: 'p-me',
        ice_servers: [],
        limits: { p2p_limit: 4, camera_max_kbps: 2500, screen_max_height: 1440, screen_max_fps: 30 },
      }
    },
    async leave(callId, participantId) {
      calls.push({ method: 'leave', args: [callId, participantId] })
    },
    async patch(callId: string, participantId: string, flags: CallFlags) {
      calls.push({ method: 'patch', args: [callId, participantId, flags] })
    },
    async heartbeat() {},
    async signal(callId, body) {
      calls.push({ method: 'signal', args: [callId, body] })
    },
    async signals(callId, participantId, after) {
      calls.push({ method: 'signals', args: [callId, participantId, after] })
      return stored.filter((signal) => after === undefined || signal.id > after)
    },
  }
  const platform: CallPlatform = {
    createPeerConnection() {
      const pc = new FakePeerConnection(`pc${peers.length}`)
      peers.push(pc)
      return pc as unknown as RTCPeerConnection
    },
    async getMic() {
      return new FakeStream([mic]) as unknown as MediaStream
    },
    async getCamera() {
      if (options.cameraFails) throw new Error('NotAllowedError')
      return new FakeStream([new FakeTrack('video')]) as unknown as MediaStream
    },
  }
  const session = new CallSession(platform, api, { deviceId: 'tab-1', noise: 'standard', timers: false })
  return { session, calls, peers, mic }
}

const offer = (id: string, payload: string | null): CallSignalView => ({ id, from: 'p-zed', kind: 'description', payload })

describe('CallSession', () => {
  test('joining connects to the devices already in the call', async () => {
    const { session, peers } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed']) })
    await settle()
    expect(peers).toHaveLength(1)
    expect(peers[0]!.senders.map((sender) => sender.track?.kind)).toEqual(['audio'])
    expect(session.snapshot().state).toBe('joined')
  })

  test('a long signal comes without its payload: the session reads it', async () => {
    const stored = [offer('s-1', JSON.stringify({ type: 'offer', sdp: 'offer zed 1' }))]
    const { session, calls, peers } = harness(stored)
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed']) })
    session.onWire({ type: 'call.signal', call_id: 'call-1', to: 'p-me', signal: offer('s-1', null) })
    await settle(60)
    expect(calls.find((call) => call.method === 'signals')?.args).toEqual(['call-1', 'p-me', undefined])
    expect(peers[0]!.remoteDescription?.sdp).toBe('offer zed 1')
  })

  test('after a reconnect it reads only the signals after the last one', async () => {
    const stored = [offer('s-1', JSON.stringify({ type: 'offer', sdp: 'offer zed 1' }))]
    const { session, calls, peers } = harness(stored)
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed']) })
    session.onWire({ type: 'call.signal', call_id: 'call-1', to: 'p-me', signal: stored[0]! })
    await settle(60)
    stored.push({ id: 's-2', from: 'p-zed', kind: 'candidate', payload: JSON.stringify({ candidate: 'c2' }) })
    await session.onReconnect()
    await settle(60)
    expect(calls.filter((call) => call.method === 'signals').at(-1)?.args).toEqual(['call-1', 'p-me', 's-1'])
    expect(peers[0]!.candidates).toEqual([{ candidate: 'c2' }])
  })

  test('another device of the user replaces this one: the session ends', async () => {
    const { session, calls } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.replaced', call_id: 'call-1', participant_id: 'p-me' })
    await settle()
    expect(session.snapshot().state).toBe('ended')
    expect(session.snapshot().endedReason).toBe('replaced')
    expect(calls.some((call) => call.method === 'leave')).toBe(false)
  })

  test('mute turns the microphone off and tells the server', async () => {
    const { session, calls, mic } = harness()
    await session.join('conv', { video: false })
    await session.setMuted(true)
    expect(mic.enabled).toBe(false)
    expect(calls.find((call) => call.method === 'patch')?.args).toEqual(['call-1', 'p-me', { muted: true }])
    expect(session.snapshot().local.muted).toBe(true)
  })

  test('the call no longer lists this device: the session ends', async () => {
    const { session } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-zed']) })
    await settle()
    expect(session.snapshot().state).toBe('ended')
    expect(session.snapshot().endedReason).toBe('dropped')
  })

  test('leave tells the server and closes every connection', async () => {
    const { session, calls, peers } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed']) })
    await settle()
    await session.leave()
    expect(calls.find((call) => call.method === 'leave')?.args).toEqual(['call-1', 'p-me'])
    expect(peers[0]!.closed).toBe(true)
    expect(session.snapshot().state).toBe('ended')
  })
})

describe('CallSession edge cases', () => {
  test('leaving while the join is on its way leaves the call the server made', async () => {
    const { session, calls } = harness()
    const joining = session.join('conv', { video: false })
    await session.leave()
    await joining.catch(() => {})
    await settle(20)
    expect(session.snapshot().state).toBe('ended')
    // Every participant the server made is left again: none stays behind in the call.
    expect(calls.filter((call) => call.method === 'leave').length).toBe(calls.filter((call) => call.method === 'join').length)
  })

  test('a refused camera keeps the call, with the camera off', async () => {
    const { session, calls } = harness([], { cameraFails: true })
    await session.join('conv', { video: true })
    expect(session.snapshot().state).toBe('joined')
    expect(session.snapshot().local.camera).toBe(false)
    expect(calls.some((call) => call.method === 'leave')).toBe(false)
  })

  test('a live signal does not hide an earlier lost one: the next read gets it', async () => {
    const stored: CallSignalView[] = [offer('s-1', JSON.stringify({ type: 'offer', sdp: 'offer zed 1' }))]
    const { session, calls, peers } = harness(stored)
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed']) })
    // s-1 never came on the socket; s-2 did.
    stored.push({ id: 's-2', from: 'p-zed', kind: 'candidate', payload: JSON.stringify({ candidate: 'c2' }) })
    session.onWire({ type: 'call.signal', call_id: 'call-1', to: 'p-me', signal: stored[1]! })
    await session.onReconnect()
    await settle(60)
    expect(calls.filter((call) => call.method === 'signals').at(-1)?.args[2]).toBeUndefined()
    expect(peers[0]!.remoteDescription?.sdp).toBe('offer zed 1')
    expect(peers[0]!.candidates).toEqual([{ candidate: 'c2' }])
  })

  test('the join reads the signals that came before it', async () => {
    const stored: CallSignalView[] = [offer('s-1', JSON.stringify({ type: 'offer', sdp: 'offer zed 1' }))]
    const { session, calls } = harness(stored)
    await session.join('conv', { video: false })
    await settle(20)
    expect(calls.some((call) => call.method === 'signals')).toBe(true)
  })
})

describe('CallSession double clicks', () => {
  test('two quick camera clicks open the camera once', async () => {
    let cameras = 0
    const { session } = harness([], {})
    const platform = (session as unknown as { platform: { getCamera: () => Promise<MediaStream> } }).platform
    const original = platform.getCamera
    platform.getCamera = async () => {
      cameras += 1
      return original()
    }
    await session.join('conv', { video: false })
    await Promise.all([session.setCamera(true), session.setCamera(true)])
    expect(cameras).toBe(1)
  })
})
