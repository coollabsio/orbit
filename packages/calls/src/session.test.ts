import { describe, expect, test } from 'bun:test'

import { CallSession, type CallPlatform } from './session'
import { FakePeerConnection, FakeStream, FakeTrack, settle } from './testing/fakes'
import type { CallApi, CallFlags, CallJoin, CallSignalView, CallView } from './types'

function view(participants: string[], route = 'p2p', epoch = 0): CallView {
  return {
    id: 'call-1',
    conversation_id: 'conv',
    started_by: 'u-me',
    started_at: 0,
    route,
    sfu_epoch: epoch,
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

type HarnessOptions = {
  cameraFails?: boolean
  /** What a rejoin (`call_id`) gets. */
  rejoin?: Omit<CallJoin, 'ice_servers'> | Error
  heartbeat?: () => Promise<void>
  signalFails?: () => boolean
  patchFails?: () => boolean
  /** Holds the screen picker open. */
  picker?: Promise<void>
}

const refused = (status: number) => Object.assign(new Error(`refused ${status}`), { status })
const later = (ms = 30) => new Promise((resolve) => setTimeout(resolve, ms))
const LIMITS = { p2p_limit: 4, camera_max_kbps: 2500, screen_max_height: 1440, screen_max_fps: 30 }

function harness(stored: CallSignalView[] = [], options: HarnessOptions = {}) {
  const calls: { method: string; args: unknown[] }[] = []
  const peers: FakePeerConnection[] = []
  const mic = new FakeTrack('audio')
  const screens: FakeStream[] = []
  const api: CallApi = {
    async join(conversationId, body): Promise<CallJoin> {
      calls.push({ method: 'join', args: [conversationId, body] })
      if (body.call_id) {
        if (options.rejoin instanceof Error) throw options.rejoin
        return { ...options.rejoin!, ice_servers: [] }
      }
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
      if (options.patchFails?.()) throw new TypeError('Failed to fetch')
      calls.push({ method: 'patch', args: [callId, participantId, flags] })
    },
    async heartbeat() {
      if (options.heartbeat) await options.heartbeat()
    },
    async list() {
      return []
    },
    async signal(callId, body) {
      if (options.signalFails?.()) throw new TypeError('Failed to fetch')
      calls.push({ method: 'signal', args: [callId, body] })
    },
    async sfuSignal(callId, body) {
      calls.push({ method: 'sfuSignal', args: [callId, body] })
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
    async getScreen() {
      await options.picker
      const screen = new FakeStream([new FakeTrack('video')])
      screens.push(screen)
      return screen as unknown as MediaStream
    },
  }
  const session = new CallSession(platform, api, { deviceId: 'tab-1', noise: 'standard', timers: false, retryMs: 1 })
  return { session, calls, peers, mic, screens }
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
    expect(calls.filter((call) => call.method === 'signals').some((call) => call.args[2] === 's-1')).toBe(true)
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

  test('an update from before this device joined comes late: the call goes on', async () => {
    const { session } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-zed']) })
    await settle(40)
    expect(session.snapshot().state).toBe('joined')
    expect(session.snapshot().call?.participants.map((participant) => participant.id)).toEqual(['p-me'])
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
    const { session, peers } = harness(stored)
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed']) })
    // s-1 never came on the socket; s-2 did.
    stored.push({ id: 's-2', from: 'p-zed', kind: 'candidate', payload: JSON.stringify({ candidate: 'c2' }) })
    session.onWire({ type: 'call.signal', call_id: 'call-1', to: 'p-me', signal: stored[1]! })
    await session.onReconnect()
    await settle(60)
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

describe('CallSession on the SFU', () => {
  test('a call on the SFU closes the mesh and sends to the SFU on one connection', async () => {
    const { session, peers, calls } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed']) })
    await settle()
    expect(peers).toHaveLength(1)
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed', 'p-amy'], 'sfu', 1) })
    await settle(40)
    expect(peers[0]!.closed).toBe(true)
    expect(peers).toHaveLength(2)
    expect(peers[1]!.channels.map((channel) => channel.label)).toEqual(['orbit'])
    const sent = calls.filter((call) => call.method === 'sfuSignal')
    expect(sent.length).toBeGreaterThan(0)
    expect((sent[0]!.args[1] as { from: string; kind: string }).from).toBe('p-me')
    expect(JSON.parse((sent[0]!.args[1] as { payload: string }).payload).type).toBe('offer')
  })

  test('the camera on the SFU sends three simulcast layers', async () => {
    const { session, peers } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed'], 'sfu', 1) })
    await settle()
    await session.setCamera(true)
    const video = peers[0]!.transceivers.find((transceiver) => transceiver.sender.track?.kind === 'video')
    expect(video?.init.sendEncodings?.map((encoding) => encoding.rid)).toEqual(['l', 'm', 'h'])
  })

  test('remote streams from the SFU belong to their participants', async () => {
    const { session, peers } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed'], 'sfu', 1) })
    await settle()
    const camera = new FakeStream([new FakeTrack('video')])
    const screen = new FakeStream([new FakeTrack('video')])
    Object.defineProperty(camera, 'id', { value: 'p-zed' })
    Object.defineProperty(screen, 'id', { value: 'p-zed.screen' })
    const pc = peers[0]! as unknown as { ontrack: (event: unknown) => void }
    pc.ontrack({ streams: [camera], track: camera.tracks[0] })
    pc.ontrack({ streams: [screen], track: screen.tracks[0] })
    expect(session.snapshot().remote['p-zed']?.main).toBe(camera as unknown as MediaStream)
    expect(session.snapshot().remote['p-zed']?.screen).toBe(screen as unknown as MediaStream)
  })

  test('a failed SFU connection makes a new connection, not an ICE restart', async () => {
    const { session, peers } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed'], 'sfu', 1) })
    await settle()
    peers[0]!.iceConnectionState = 'failed'
    peers[0]!.oniceconnectionstatechange?.()
    await settle()
    expect(peers[0]!.restarts).toBe(0)
    expect(peers[0]!.closed).toBe(true)
    expect(peers).toHaveLength(2)
  })

  test('through the SFU, the audio level of a received track marks its participant as speaking', async () => {
    const { session, peers } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed', 'p-amy'], 'sfu', 1) })
    await settle()
    const zed = new FakeStream([new FakeTrack('audio')])
    const amy = new FakeStream([new FakeTrack('audio')])
    Object.defineProperty(zed, 'id', { value: 'p-zed' })
    Object.defineProperty(amy, 'id', { value: 'p-amy' })
    const pc = peers[0]! as unknown as { ontrack: (event: unknown) => void }
    pc.ontrack({ streams: [zed], track: zed.tracks[0] })
    pc.ontrack({ streams: [amy], track: amy.tracks[0] })
    peers[0]!.stats = [
      { type: 'inbound-rtp', kind: 'audio', trackIdentifier: zed.tracks[0]!.id, audioLevel: 0.4 },
      { type: 'inbound-rtp', kind: 'audio', trackIdentifier: amy.tracks[0]!.id, audioLevel: 0 },
    ]
    await (session as unknown as { sample(): Promise<void> }).sample()
    expect(session.snapshot().speaking).toEqual(['p-zed'])
  })

  test('a smooth screen share stays smooth when the call moves to the SFU', async () => {
    const { session, peers } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed']) })
    await settle()
    await session.startScreen({ smooth: true })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed', 'p-amy'], 'sfu', 1) })
    await settle(40)
    const screen = peers[1]!.senders.find((sender) => sender.track?.kind === 'video')
    expect(screen?.parameters.degradationPreference).toBe('maintain-framerate')
  })

  test('a new SFU epoch reconnects', async () => {
    const { session, peers } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed'], 'sfu', 1) })
    await settle()
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed'], 'sfu', 1) })
    await settle()
    expect(peers).toHaveLength(1)
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed'], 'sfu', 2) })
    await settle()
    expect(peers[0]!.closed).toBe(true)
    expect(peers).toHaveLength(2)
  })

  test('layer wishes go to the SFU when its channel opens', async () => {
    const { session, peers } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed'], 'sfu', 1) })
    await settle()
    session.setWants({ 'p-zed': 'h' })
    const channel = peers[0]!.channels[0]!
    expect(channel.sent).toEqual([])
    channel.open()
    expect(JSON.parse(channel.sent.at(-1)!)).toEqual({ want: { 'p-zed': 'h' } })
    session.setWants({ 'p-zed': 'l' })
    expect(JSON.parse(channel.sent.at(-1)!)).toEqual({ want: { 'p-zed': 'l' } })
  })

  test('signals from the SFU reach its connection', async () => {
    const { session, peers } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed'], 'sfu', 1) })
    await settle(40)
    session.onWire({
      type: 'call.signal',
      call_id: 'call-1',
      to: 'p-me',
      signal: { id: 's-9', from: 'sfu', kind: 'description', payload: JSON.stringify({ type: 'answer', sdp: 'answer sfu' }) },
    })
    await settle(40)
    expect(peers[0]!.remoteDescription?.sdp).toBe('answer sfu')
  })
})

describe('CallSession comes back after it was dropped', () => {
  const gone = async () => {
    throw refused(404)
  }

  test('as a new participant, with its microphone, camera and screen share', async () => {
    let dropped = false
    const { session, calls, peers } = harness([], {
      heartbeat: async () => {
        if (dropped) throw refused(404)
      },
      rejoin: { call: view(['p-zed', 'p-new']), participant_id: 'p-new', limits: LIMITS },
    })
    await session.join('conv', { video: false })
    await session.setMuted(true)
    await session.setCamera(true)
    await session.startScreen({ smooth: false })
    dropped = true
    session.onWire({ type: 'call.updated', call: view(['p-zed']) })
    await settle(80)
    const snapshot = session.snapshot()
    expect(snapshot.state).toBe('joined')
    expect(snapshot.participantId).toBe('p-new')
    expect(calls.filter((call) => call.method === 'join').at(-1)?.args).toEqual(['conv', { device_id: 'tab-1', video: false, call_id: 'call-1' }])
    // Everyone learns of its state again, and the new connection carries its media.
    expect(calls.filter((call) => call.method === 'patch').at(-1)?.args).toEqual(['call-1', 'p-new', { muted: true, deafened: false, camera: true, screen: true }])
    expect(peers.at(-1)!.senders.map((sender) => sender.track?.kind)).toEqual(['audio', 'video', 'video'])
    expect(snapshot.local.screenStream).not.toBeNull()
  })

  test('not when the call ended meanwhile', async () => {
    const { session, screens } = harness([], { heartbeat: gone, rejoin: refused(404) })
    await session.join('conv', { video: false })
    await session.startScreen({ smooth: false })
    await session.onReconnect()
    await settle(40)
    expect(session.snapshot().endedReason).toBe('ended')
    expect(screens[0]!.tracks[0]!.readyState).toBe('ended')
  })

  test('not when the user is in a call on another device now', async () => {
    const { session } = harness([], { heartbeat: gone, rejoin: refused(409) })
    await session.join('conv', { video: false })
    await session.onReconnect()
    await settle(40)
    expect(session.snapshot().endedReason).toBe('replaced')
  })

  test('not after it was away for long: the microphone does not go live in a forgotten call', async () => {
    const { session, calls, mic } = harness([], { heartbeat: gone, rejoin: { call: view(['p-new']), participant_id: 'p-new', limits: LIMITS } })
    await session.join('conv', { video: false })
    ;(session as unknown as { heardAt: number }).heardAt = Date.now() - 6 * 60_000
    await session.onReconnect()
    await settle(40)
    expect(session.snapshot().endedReason).toBe('dropped')
    expect(calls.filter((call) => call.method === 'join')).toHaveLength(1)
    expect(mic.readyState).toBe('ended')
  })

  test('not after a sign-out', async () => {
    const { session, mic } = harness([], {
      heartbeat: async () => {
        throw refused(401)
      },
    })
    await session.join('conv', { video: false })
    await session.onReconnect()
    expect(session.snapshot().endedReason).toBe('dropped')
    expect(mic.readyState).toBe('ended')
  })
})

describe('CallSession signals on a bad network', () => {
  const descriptions = (calls: { method: string; args: unknown[] }[]) => calls.filter((call) => call.method === 'signal' && (call.args[1] as { kind: string }).kind === 'description')

  test('a signal that does not go out is tried again', async () => {
    let fails = 2
    const { session, calls } = harness([], { signalFails: () => fails-- > 0 })
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed']) })
    await later()
    expect(descriptions(calls)).toHaveLength(1)
  })

  test('descriptions keep their order: the answer before the next offer', async () => {
    let first = true
    const { session, calls, peers } = harness([], {
      signalFails: () => {
        const fails = first
        first = false
        return fails
      },
    })
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed']) })
    await settle()
    // The offer of the microphone did not go out yet; the camera asks for another one.
    await peers[0]!.setRemoteDescription({ type: 'answer', sdp: 'answer zed' })
    await session.setCamera(true)
    await later()
    expect(descriptions(calls).map((call) => JSON.parse((call.args[1] as { payload: string }).payload).sdp)).toEqual(['offer pc0 1', 'offer pc0 2'])
  })

  test('an offer without an answer is sent again', async () => {
    const { session, calls } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed']) })
    await settle(40)
    const peer = [...(session as unknown as { peers: Map<string, { link: { resendStale(ms: number): void } }> }).peers.values()][0]!
    peer.link.resendStale(60_000)
    await settle(40)
    expect(descriptions(calls)).toHaveLength(1)
    peer.link.resendStale(0)
    await settle(40)
    expect(descriptions(calls)).toHaveLength(2)
  })

  test('a change that did not go out is saved with the next heartbeat', async () => {
    let down = true
    const { session, calls } = harness([], { patchFails: () => down })
    await session.join('conv', { video: false })
    await session.setMuted(true)
    expect(calls.filter((call) => call.method === 'patch')).toHaveLength(0)
    down = false
    await session.onReconnect()
    await settle(40)
    expect(calls.filter((call) => call.method === 'patch').at(-1)?.args[2]).toEqual({ muted: true, deafened: false, camera: false, screen: false })
  })

  test('state the others did not get is saved again when the server answers', async () => {
    const { session, calls } = harness()
    await session.join('conv', { video: false })
    await session.setMuted(true)
    session.reconcile([view(['p-me'])])
    await settle()
    expect(calls.filter((call) => call.method === 'patch').at(-1)?.args[2]).toEqual({ muted: true, deafened: false, camera: false, screen: false })
  })
})

describe('CallSession media', () => {
  test('camera and screen turned on and off keep their places, so descriptions do not grow', async () => {
    const { session, peers } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed']) })
    await settle()
    for (let round = 0; round < 5; round++) {
      await session.setCamera(true)
      await session.startScreen({ smooth: false })
      await session.setCamera(false)
      await session.stopScreen()
    }
    expect(peers[0]!.transceivers).toHaveLength(2)
    expect(peers[0]!.transceivers.map((transceiver) => transceiver.direction)).toEqual(['inactive', 'inactive'])
    await session.startScreen({ smooth: false })
    expect(peers[0]!.transceivers.map((transceiver) => transceiver.direction)).toEqual(['inactive', 'sendonly'])
  })

  test('through the SFU everything goes out on its own send-only transceiver', async () => {
    const { session, peers } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed'], 'sfu', 1) })
    await settle()
    await session.setCamera(true)
    await session.startScreen({ smooth: false })
    expect(peers[0]!.transceivers.map((transceiver) => transceiver.direction)).toEqual(['sendonly', 'sendonly', 'sendonly'])
  })

  test('a description says which mids are the screen share', async () => {
    const { session, calls } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed'], 'sfu', 1) })
    await settle(40)
    // The answer to the first offer lets the next one go.
    session.onWire({ type: 'call.signal', call_id: 'call-1', to: 'p-me', signal: { id: 's-1', from: 'sfu', kind: 'description', payload: JSON.stringify({ type: 'answer', sdp: 'answer' }) } })
    await settle(80)
    await session.startScreen({ smooth: false })
    await settle(80)
    const sent = calls.filter((call) => call.method === 'sfuSignal').map((call) => JSON.parse((call.args[1] as { payload: string }).payload))
    expect(sent.at(-1).screens).toEqual(['1'])
    expect(typeof sent.at(-1).connection).toBe('string')
  })

  test('what the SFU sent to an earlier connection is ignored', async () => {
    const { session, peers } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed'], 'sfu', 1) })
    await settle(40)
    const payload = (connection: string) => JSON.stringify({ type: 'answer', sdp: `answer ${connection}`, connection })
    session.onWire({ type: 'call.signal', call_id: 'call-1', to: 'p-me', signal: { id: 's-1', from: 'sfu', kind: 'description', payload: payload('other') } })
    await settle(40)
    expect(peers[0]!.remoteDescription).toBeNull()
    session.onWire({ type: 'call.signal', call_id: 'call-1', to: 'p-me', signal: { id: 's-2', from: 'sfu', kind: 'description', payload: payload('tab-1.1') } })
    await settle(40)
    expect(peers[0]!.remoteDescription?.sdp).toBe('answer tab-1.1')
  })

  test('a screen picked after the call ended is not captured', async () => {
    let pick = () => {}
    const { session, screens } = harness([], { picker: new Promise<void>((resolve) => (pick = resolve)) })
    await session.join('conv', { video: false })
    const sharing = session.startScreen({ smooth: false })
    await session.leave()
    pick()
    await sharing
    expect(screens[0]!.tracks[0]!.readyState).toBe('ended')
    expect(session.snapshot().local.screen).toBe(false)
  })

  test('the quality of someone who left no longer counts', async () => {
    const { session } = harness()
    await session.join('conv', { video: false })
    session.onWire({ type: 'call.updated', call: view(['p-me', 'p-zed'], 'sfu', 1) })
    ;(session as unknown as { levels: Record<string, string> }).levels['p-zed'] = 'bad'
    session.onWire({ type: 'call.updated', call: view(['p-me'], 'sfu', 1) })
    expect(session.snapshot().level).toBe('good')
  })
})
