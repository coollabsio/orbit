/**
 * One device in one call: its microphone, camera and screen, and a peer-to-peer connection to every other device
 * of the call (a mesh). The same code runs in the browser and in the app; `CallPlatform` gives it the platform's
 * WebRTC and media.
 */

import { createPeerLink, type PeerLink } from './peer'
import { LADDER, budgetKbps, nextRung, sampleFromStats, signalLevel, type RungState, type Sample, type SignalLevel } from './quality'
import { preferCodecs, tuneOpus, type OpusOptions } from './sdp'
import type { CallApi, CallFlags, CallJoin, CallLimits, CallSignalView, CallView, CallWire, IceServer, LayerWish, NoiseMode } from './types'

export interface CallPlatform {
  createPeerConnection(config: RTCConfiguration): RTCPeerConnection
  getMic(mode: NoiseMode): Promise<MediaStream>
  getCamera(limits: CallLimits): Promise<MediaStream>
  /** Not on mobile: it watches screen shares but does not share. */
  getScreen?(limits: CallLimits, smooth: boolean): Promise<MediaStream>
  /** `RTCRtpReceiver.getCapabilities(kind).codecs`, for codec preferences. */
  codecs?(kind: 'audio' | 'video'): RTCRtpCodec[]
}

export type RemoteMedia = {
  /** Microphone and camera. */
  main?: MediaStream
  screen?: MediaStream
}

export type EndReason = 'left' | 'ended' | 'replaced' | 'dropped' | 'error'

export type SessionSnapshot = {
  /** `reconnecting`: the server does not answer, or dropped this device, and it tries to come back. */
  state: 'idle' | 'joining' | 'joined' | 'reconnecting' | 'ended'
  conversationId: string
  callId: string | null
  participantId: string | null
  call: CallView | null
  remote: Record<string, RemoteMedia>
  levels: Record<string, SignalLevel>
  stats: Record<string, Sample>
  /** Participant ids that speak now, this device's own included. */
  speaking: string[]
  local: {
    muted: boolean
    deafened: boolean
    camera: boolean
    screen: boolean
    cameraStream: MediaStream | null
    screenStream: MediaStream | null
  }
  /** The worst level of the connections (the panel's bars). */
  level: SignalLevel
  endedReason?: EndReason
  error?: string
}

export type SessionOptions = {
  deviceId: string
  noise: NoiseMode
  /** Heartbeats and stats; off in tests. */
  timers?: boolean
  /** The first wait before a failed request is tried again. Default 500 ms; it doubles up to ten times this. */
  retryMs?: number
}

const HEARTBEAT_MS = 10_000
const STATS_MS = 2_000
/** A call of another workspace than the one the app shows gets no live events: it is read this often. */
const POLL_MS = 3_000
/** Every third heartbeat also reads the call, for live events that were lost. */
const READ_EVERY_HEARTBEATS = 3
/** A request that hangs for this long (a dead network) failed. */
const REQUEST_MS = 10_000
/** A signal is tried this long; an offer that still got lost is sent again by the watchdog. */
const SIGNAL_TRIES_MS = 60_000
/** The server was not reached for this long: the call shows that it reconnects. */
const LOST_MS = 15_000
/**
 * A dropped device comes back by itself only this long after the server last heard of it. After a longer sleep the
 * microphone must not go live in a call that the user forgot.
 */
const REJOIN_MS = 5 * 60_000
/** An offer with no answer for this long is sent again. */
const ANSWER_MS = 8_000
/** A connection that does not connect within this time starts again. */
const CONNECT_MS = 15_000
const SPEAKING_LEVEL = 0.02
const SPEAKING_HOLD_MS = 600
const VOICE: OpusOptions = { stereo: false, maxKbps: 32 }
const SCREEN_AUDIO: OpusOptions = { stereo: true, maxKbps: 96 }
const SCREEN_CODECS = ['video/AV1', 'video/VP9', 'video/VP8', 'video/H264']
/** The peer id of Orbit's SFU, as its signals name it. */
const SFU = 'sfu'
/** The end of the SFU's stream id for a screen share (`<participant>.screen`). */
const SCREEN_SUFFIX = '.screen'
/** The low and medium layers of a camera through the SFU (the high one is the admin's camera limit). */
const LOW_KBPS = 150
const MEDIUM_MIN_KBPS = 300
const DEFAULT_LIMITS: CallLimits = { p2p_limit: 4, camera_max_kbps: 2500, screen_max_height: 1440, screen_max_fps: 30 }

/**
 * A place in the connection for one kind of track. It stays for the life of the connection: off, it sends nothing and
 * is `inactive`; on again, it sends the new track. A new place for each time would make the descriptions grow until
 * they no longer fit in a signal.
 */
type Slot = { transceiver: RTCRtpTransceiver; on: boolean }

/** Signals of one peer wait for the ones before them: a description for all, a candidate for the last description. */
type Outbox = { description: Promise<void>; all: Promise<unknown> }

type Peer = {
  id: string
  pc: RTCPeerConnection
  link: PeerLink
  rung: RungState
  /** The remote side's screen stream id, from its descriptions. */
  remoteScreen: string | null
  media: RemoteMedia
  camera: Slot | null
  screen: { audio: Slot | null; video: Slot | null }
  /** When it was last seen connected, or made. */
  connectedAt: number
  /** The SFU connection's name: descriptions of an earlier connection carry another one. */
  connection: string | null
  remoteScreenMids: Set<string>
  /** Signals are applied in order. */
  queue: Promise<void>
  /** The SFU's data channel, for layer wishes. */
  channel?: RTCDataChannel
}

export class CallSession {
  private status: SessionSnapshot['state'] = 'idle'
  private conversationId = ''
  private callId: string | null = null
  private participantId: string | null = null
  private call: CallView | null = null
  private iceServers: IceServer[] = []
  private limits = DEFAULT_LIMITS
  private mic: MediaStream | null = null
  private camera: MediaStream | null = null
  private screen: MediaStream | null = null
  private local = { muted: false, deafened: false, camera: false, screen: false }
  private mutedBeforeDeafen = false
  private readonly peers = new Map<string, Peer>()
  private readonly seen = new Set<string>()
  /** Every signal up to this id was applied; a fetch reads the ones after it. */
  private cursor: string | undefined
  private fetching: Promise<void> | null = null
  private fetchAgain = false
  private cameraBusy = false
  /** Through the SFU: its epoch, the media of each participant, and the layers this device wants. */
  private sfuEpoch: number | null = null
  private sfuMedia: Record<string, RemoteMedia> = {}
  private wants: Record<string, LayerWish> = {}
  private screenBusy = false
  /** The stream that names the screen share in the descriptions: the first one, so a later share keeps the name. */
  private screenName: MediaStream | null = null
  private outboxes = new Map<string, Outbox>()
  /** When the server last answered. */
  private heardAt = 0
  private lost = false
  private heartbeats = 0
  private heartbeating = false
  /** The app shows another workspace: no live events of this call come. */
  private polling = false
  /** A change of mute, camera or screen did not reach the server. */
  private unsaved = false
  /** Changes go out one after the other: the last one must win. */
  private patches: Promise<void> = Promise.resolve()
  private connections = 0
  private levels: Record<string, SignalLevel> = {}
  private stats: Record<string, Sample> = {}
  private speakingUntil: Record<string, number> = {}
  private timers: ReturnType<typeof setInterval>[] = []
  private endedReason: EndReason | undefined
  private error: string | undefined
  private readonly listeners = new Set<() => void>()
  private cached: SessionSnapshot

  private readonly platform: CallPlatform
  private readonly api: CallApi
  private readonly options: SessionOptions

  constructor(platform: CallPlatform, api: CallApi, options: SessionOptions) {
    this.platform = platform
    this.api = api
    this.options = options
    this.cached = this.build()
  }

  subscribe(listener: () => void): () => void {
    this.listeners.add(listener)
    return () => this.listeners.delete(listener)
  }

  /** The same object until something changes (for `useSyncExternalStore`). */
  snapshot(): SessionSnapshot {
    return this.cached
  }

  /** `answer`: the call whose ring the user answers; the join fails when it ended, and never starts a new call. */
  async join(conversationId: string, { video, answer }: { video: boolean; answer?: string }): Promise<void> {
    this.status = 'joining'
    this.conversationId = conversationId
    this.emit()
    try {
      const mic = await this.platform.getMic(this.options.noise)
      // Left while the microphone was asked for: nothing on the server yet.
      if (this.status !== 'joining') {
        for (const track of mic.getTracks()) track.stop()
        return
      }
      this.mic = mic
      const joined = await this.api.join(conversationId, { device_id: this.options.deviceId, video, ...(answer ? { call_id: answer, answer: true } : {}) })
      // Left while the server made the participant: it leaves again, so nobody waits for it.
      if (this.status !== 'joining') {
        await this.api.leave(joined.call.id, joined.participant_id).catch(() => {})
        return
      }
      this.adopt(joined)
      if (this.options.timers !== false) {
        this.timers.push(setInterval(() => void this.heartbeat(), HEARTBEAT_MS))
        this.timers.push(setInterval(() => void this.sample(), STATS_MS))
        this.timers.push(setInterval(() => void this.poll(), POLL_MS))
      }
      // Offers that came before this device listened.
      void this.fetchSignals()
      if (video) {
        // A refused or busy camera keeps the call, with the camera off.
        await this.setCamera(true).catch((error) => {
          console.warn('[calls] camera not available', error)
        })
      }
      this.emit()
    } catch (error) {
      this.error = error instanceof Error ? error.message : String(error)
      await this.end('error', this.participantId !== null)
      throw error
    }
  }

  async leave(): Promise<void> {
    await this.end('left', true)
  }

  private adopt(joined: CallJoin) {
    this.callId = joined.call.id
    this.participantId = joined.participant_id
    this.iceServers = joined.ice_servers
    this.limits = joined.limits
    this.status = 'joined'
    this.heard()
    this.sync(joined.call)
  }

  /** The server has this device in the call. */
  private heard() {
    this.heardAt = Date.now()
    if (!this.lost) return
    this.lost = false
    this.emit()
  }

  /** A frame of the live socket: chat call events and `call` signals. */
  onWire(wire: CallWire): void {
    if (this.status !== 'joined') return
    switch (wire.type) {
      case 'call.updated':
        if (wire.call.id === this.callId) this.sync(wire.call)
        return
      case 'call.ended':
        if (wire.call_id === this.callId) void this.end('ended', false)
        return
      case 'call.replaced':
        if (wire.call_id === this.callId && wire.participant_id === this.participantId) void this.end('replaced', false)
        return
      case 'call.signal':
        if (wire.call_id === this.callId && wire.to === this.participantId) this.receive(wire.signal)
        return
      default:
    }
  }

  /** The live socket connected again, the network is back, or the page woke: look at once whether the call goes on. */
  async onReconnect(): Promise<void> {
    if (this.status !== 'joined') return
    await Promise.all([this.heartbeat(), this.fetchSignals()])
  }

  /** The app shows another workspace (`true`), so the call is polled instead of following the live socket. */
  setPolling(polling: boolean) {
    this.polling = polling
  }

  /** The open calls as the server lists them now: the socket may have lost what led there. */
  reconcile(calls: CallView[]) {
    if (this.status !== 'joined') return
    const call = calls.find((entry) => entry.id === this.callId)
    if (!call) {
      // It ended, or this device can no longer read it: the heartbeat says which.
      void this.heartbeat()
      return
    }
    this.sync(call)
    this.repairFlags()
  }

  /** Mute, camera and screen as this device has them, when a lost request left the others with something else. */
  private repairFlags() {
    const me = this.call?.participants.find((participant) => participant.id === this.participantId)
    if (!me || this.status !== 'joined') return
    const flags = this.flags()
    if ((Object.keys(flags) as (keyof typeof flags)[]).some((flag) => me[flag] !== flags[flag])) void this.patch(flags)
  }

  private flags() {
    const { muted, deafened, camera, screen } = this.local
    return { muted, deafened, camera, screen }
  }

  async setMuted(muted: boolean): Promise<void> {
    this.local.muted = muted
    for (const track of this.mic?.getAudioTracks() ?? []) track.enabled = !muted
    this.emit()
    await this.patch({ muted })
  }

  /** Deafen also mutes, as in Discord; undeafen puts the mute back as it was. */
  async setDeafened(deafened: boolean): Promise<void> {
    if (deafened) this.mutedBeforeDeafen = this.local.muted
    this.local.deafened = deafened
    const muted = deafened ? true : this.mutedBeforeDeafen
    this.local.muted = muted
    for (const track of this.mic?.getAudioTracks() ?? []) track.enabled = !muted
    for (const peer of this.peers.values()) this.applyDeafen(peer)
    this.emit()
    await this.patch({ deafened, muted })
  }

  async setCamera(on: boolean): Promise<void> {
    // A second click while the camera opens or closes does nothing: no second capture.
    if (on === this.local.camera || this.cameraBusy) return
    this.cameraBusy = true
    try {
      await this.switchCamera(on)
    } finally {
      this.cameraBusy = false
    }
    if (this.local.camera === on) await this.patch({ camera: on })
  }

  private async switchCamera(on: boolean): Promise<void> {
    if (on) {
      const camera = await this.platform.getCamera(this.limits)
      // The call ended while the camera opened: nothing captures on.
      if (this.over()) {
        stop(camera)
        return
      }
      this.camera = camera
      for (const track of camera.getVideoTracks()) {
        // The camera was unplugged, or the system took it away.
        track.addEventListener?.('ended', () => {
          if (this.camera === camera) void this.setCamera(false)
        })
      }
      for (const peer of this.peers.values()) this.addCamera(peer)
    } else {
      for (const peer of this.peers.values()) this.pause(peer, peer.camera)
      for (const track of this.camera?.getTracks() ?? []) track.stop()
      this.camera = null
    }
    this.local.camera = on
    this.emit()
  }

  async startScreen({ smooth }: { smooth: boolean }): Promise<void> {
    if (this.local.screen || this.screenBusy || !this.platform.getScreen) return
    this.screenBusy = true
    let screen: MediaStream
    try {
      screen = await this.platform.getScreen(this.limits, smooth)
    } finally {
      this.screenBusy = false
    }
    // The call ended while the picker was open: nothing captures on.
    if (this.over()) {
      stop(screen)
      return
    }
    for (const track of screen.getVideoTracks()) {
      track.contentHint = smooth ? 'motion' : 'detail'
      track.addEventListener?.('ended', () => {
        if (this.screen === screen) void this.stopScreen()
      })
    }
    for (const track of screen.getAudioTracks()) track.contentHint = 'music'
    this.screen = screen
    this.screenName ??= screen
    for (const peer of this.peers.values()) this.addScreen(peer)
    this.local.screen = true
    this.emit()
    await this.patch({ screen: true })
  }

  async stopScreen(): Promise<void> {
    if (!this.local.screen) return
    for (const peer of this.peers.values()) {
      this.pause(peer, peer.screen.audio)
      this.pause(peer, peer.screen.video)
    }
    for (const track of this.screen?.getTracks() ?? []) track.stop()
    this.screen = null
    this.local.screen = false
    this.emit()
    await this.patch({ screen: false })
  }

  /**
   * The camera layers this device wants of each participant, through the SFU: high for a large tile, low for a
   * small one, off for one not shown. The SFU picks within the connection's bandwidth.
   */
  setWants(wants: Record<string, LayerWish>): void {
    this.wants = { ...wants }
    this.sendWants()
  }

  private sendWants() {
    const channel = this.peers.get(SFU)?.channel
    if (channel?.readyState === 'open') channel.send(JSON.stringify({ want: this.wants }))
  }

  // The devices of the call.

  private sync(call: CallView) {
    const others = new Set(call.participants.map((participant) => participant.id))
    if (!others.has(this.participantId ?? '')) {
      // Dropped, or an update from before this device joined that came late: the server says which.
      void this.heartbeat()
      return
    }
    this.call = call
    // What is kept about a device that left must not count for the call any more.
    for (const kept of [this.levels, this.stats, this.speakingUntil]) {
      for (const id of Object.keys(kept)) if (!others.has(id)) delete kept[id]
    }
    others.delete(this.participantId ?? '')
    if (call.route === 'sfu') {
      this.useSfu(call)
      for (const id of Object.keys(this.sfuMedia)) if (!others.has(id)) delete this.sfuMedia[id]
      this.emit()
      return
    }
    const newcomers = [...others].some((id) => !this.peers.has(id))
    for (const id of others) this.peer(id)
    // A newcomer's offer may have come before this update listed it.
    if (newcomers) void this.fetchSignals()
    for (const [id, peer] of this.peers) {
      if (!others.has(id)) {
        peer.link.close()
        this.peers.delete(id)
        delete this.levels[id]
        delete this.stats[id]
      }
    }
    this.emit()
  }

  private closePeers() {
    for (const peer of this.peers.values()) peer.link.close()
    this.peers.clear()
    this.outboxes.clear()
    this.sfuMedia = {}
    this.sfuEpoch = null
    this.levels = {}
    this.stats = {}
    this.speakingUntil = {}
  }

  /** One connection to the SFU: the mesh closes, and a new epoch (the call moved) makes a new connection. */
  private useSfu(call: CallView) {
    for (const [id, peer] of this.peers) {
      if (id !== SFU) {
        peer.link.close()
        this.peers.delete(id)
        delete this.levels[id]
        delete this.stats[id]
      }
    }
    const existing = this.peers.get(SFU)
    if (existing && this.sfuEpoch === call.sfu_epoch) return
    if (existing) this.dropSfu()
    this.sfuEpoch = call.sfu_epoch
    this.peer(SFU)
  }

  private dropSfu() {
    this.peers.get(SFU)?.link.close()
    this.peers.delete(SFU)
    this.sfuMedia = {}
  }

  /**
   * The SFU link failed: a new connection, not an ICE restart. After an SFU restart the SFU no longer knows this
   * device, and only a new offer makes it a peer again.
   */
  private reconnectSfu(peer: Peer) {
    if (this.peers.get(SFU) !== peer || this.call?.route !== 'sfu') return
    this.dropSfu()
    this.peer(SFU)
    this.emit()
  }

  private peer(id: string): Peer {
    const existing = this.peers.get(id)
    if (existing) return existing
    const pc = this.platform.createPeerConnection({
      iceServers: this.iceServers.map((server) => ({
        urls: server.urls,
        username: server.username ?? undefined,
        credential: server.credential ?? undefined,
      })),
    })
    const peer: Peer = {
      id,
      pc,
      link: undefined as unknown as PeerLink,
      rung: { rung: 0, good: 0, bad: 0 },
      remoteScreen: null,
      remoteScreenMids: new Set(),
      media: {},
      camera: null,
      screen: { audio: null, video: null },
      connectedAt: Date.now(),
      connection: id === SFU ? `${this.options.deviceId}.${++this.connections}` : null,
      queue: Promise.resolve(),
    }
    peer.link = createPeerLink({
      pc,
      // The SFU is the impolite side: the device gives way.
      polite: id === SFU || (this.participantId ?? '') < id,
      send: (kind, payload) => this.send(peer, kind, payload),
      tune: (sdp) => tuneOpus(sdp, (mid) => (this.isScreenAudio(peer, mid) ? SCREEN_AUDIO : VOICE)),
      describe: () => ({
        screen: this.screen ? (this.screenName?.id ?? null) : null,
        screens: [peer.screen.audio, peer.screen.video].map((slot) => slot?.transceiver.mid).filter((mid) => typeof mid === 'string'),
        ...(peer.connection === null ? {} : { connection: peer.connection }),
      }),
      onDescribed: (fields) => {
        peer.remoteScreen = typeof fields.screen === 'string' ? fields.screen : null
        peer.remoteScreenMids = new Set(Array.isArray(fields.screens) ? (fields.screens as string[]) : [])
      },
      needsOffer: () =>
        [peer.camera, peer.screen.audio, peer.screen.video].some((slot) => {
          const now = slot?.transceiver.currentDirection
          // Not negotiated yet: `negotiationneeded` speaks for a new one.
          if (!slot || now === null || now === undefined) return false
          return slot.on !== (now === 'sendonly' || now === 'sendrecv')
        }),
      onFailed: id === SFU ? () => this.reconnectSfu(peer) : undefined,
    })
    pc.ontrack = (event) => this.onTrack(peer, event)
    this.peers.set(id, peer)
    if (id === SFU) {
      const channel = pc.createDataChannel('orbit')
      channel.onopen = () => this.sendWants()
      peer.channel = channel
    }
    for (const track of this.mic?.getAudioTracks() ?? []) {
      // The SFU sends each person's audio on its own transceiver, so this one only sends: otherwise the SFU's side of
      // it would look like a person who is not there.
      const sender = id === SFU ? pc.addTransceiver(track, { direction: 'sendonly', streams: [this.mic!] }).sender : pc.addTrack(track, this.mic!)
      this.prefer(pc, sender, 'audio', ['audio/red', 'audio/opus'])
    }
    if (this.camera) this.addCamera(peer)
    if (this.screen) this.addScreen(peer)
    return peer
  }

  private addCamera(peer: Peer) {
    const track = this.camera?.getVideoTracks()[0]
    if (!track) return
    // It starts at full quality again.
    peer.rung = { rung: 0, good: 0, bad: 0 }
    const high = this.limits.camera_max_kbps
    peer.camera = this.resume(peer, peer.camera, track, this.mic ?? this.camera!, {
      // Through the SFU, three layers: it sends each receiver the one that fits its connection and tile.
      sendEncodings:
        peer.id === SFU
          ? [
              { rid: 'l', scaleResolutionDownBy: 4, maxBitrate: LOW_KBPS * 1000 },
              { rid: 'm', scaleResolutionDownBy: 2, maxBitrate: Math.max(MEDIUM_MIN_KBPS, Math.round(high / 3)) * 1000 },
              { rid: 'h', scaleResolutionDownBy: 1, maxBitrate: high * 1000 },
            ]
          : undefined,
    })
    if (peer.id !== SFU) void this.applyRung(peer, high)
  }

  private addScreen(peer: Peer) {
    const screen = this.screen
    if (!screen) return
    // The share's choice (smooth motion or sharp text) lives on its track, so a new connection (the SFU) keeps it.
    const smooth = screen.getVideoTracks()[0]?.contentHint === 'motion'
    const name = this.screenName ?? screen
    const audio = screen.getAudioTracks()[0]
    if (audio) peer.screen.audio = this.resume(peer, peer.screen.audio, audio, name)
    const video = screen.getVideoTracks()[0]
    if (!video) return
    const made = peer.screen.video === null
    peer.screen.video = this.resume(peer, peer.screen.video, video, name)
    const sender = peer.screen.video.transceiver.sender
    if (made) this.prefer(peer.pc, sender, 'video', SCREEN_CODECS)
    const parameters = sender.getParameters()
    parameters.degradationPreference = smooth ? 'maintain-framerate' : 'maintain-resolution'
    for (const encoding of parameters.encodings ?? []) encoding.maxFramerate = this.limits.screen_max_fps
    void sender.setParameters(parameters).catch(() => {})
  }

  /**
   * Sends `track` in its slot, which is made the first time. Always its own transceiver: `addTrack` would take one that
   * receives from the SFU, and the SFU does not read what comes there.
   */
  private resume(peer: Peer, slot: Slot | null, track: MediaStreamTrack, stream: MediaStream, init: RTCRtpTransceiverInit = {}): Slot {
    if (!slot) {
      return { transceiver: peer.pc.addTransceiver(track, { direction: 'sendonly', streams: [stream], ...init }), on: true }
    }
    void slot.transceiver.sender.replaceTrack(track).catch((error) => console.warn('[calls] track not replaced', error))
    slot.transceiver.direction = 'sendonly'
    slot.on = true
    peer.link.negotiate()
    return slot
  }

  private pause(peer: Peer, slot: Slot | null) {
    if (!slot?.on) return
    void slot.transceiver.sender.replaceTrack(null).catch(() => {})
    slot.transceiver.direction = 'inactive'
    slot.on = false
    peer.link.negotiate()
  }

  /** Codec order on the sender's transceiver, where the platform supports it. */
  private prefer(pc: RTCPeerConnection, sender: RTCRtpSender, kind: 'audio' | 'video', order: string[]) {
    const codecs = this.platform.codecs?.(kind)
    if (!codecs?.length) return
    const transceiver = pc.getTransceivers().find((entry) => entry.sender === sender)
    try {
      transceiver?.setCodecPreferences?.(preferCodecs(codecs, order))
    } catch {
      // A codec list the platform refuses keeps its default order.
    }
  }

  private isScreenAudio(peer: Peer, mid: string | null): boolean {
    return mid !== null && peer.screen.audio?.transceiver.mid === mid
  }

  private onTrack(peer: Peer, event: RTCTrackEvent) {
    const stream = event.streams[0]
    if (!stream) return
    if (event.track.kind === 'audio' && this.local.deafened) event.track.enabled = false
    if (peer.id === SFU) {
      // The SFU names each stream by its participant: `<id>` for microphone and camera, `<id>.screen` for the screen
      // share (SDP stream ids allow no `:`).
      const screen = stream.id.endsWith(SCREEN_SUFFIX)
      const participant = screen ? stream.id.slice(0, -SCREEN_SUFFIX.length) : stream.id
      if (!participant) return
      const media = this.sfuMedia[participant] ?? {}
      this.sfuMedia[participant] = screen ? { ...media, screen: stream } : { ...media, main: stream }
      this.emit()
      return
    }
    const mid = event.transceiver?.mid
    if (stream.id === peer.remoteScreen || (mid && peer.remoteScreenMids.has(mid))) peer.media = { ...peer.media, screen: stream }
    else peer.media = { ...peer.media, main: stream }
    if (event.track.kind === 'audio' && this.local.deafened) event.track.enabled = false
    this.emit()
  }

  private applyDeafen(peer: Peer) {
    const media = peer.id === SFU ? Object.values(this.sfuMedia) : [peer.media]
    for (const stream of media.flatMap((entry) => [entry.main, entry.screen])) {
      for (const track of stream?.getAudioTracks() ?? []) track.enabled = !this.local.deafened
    }
  }

  // Signals.

  /**
   * Sends a signal of one connection. Order matters (an offer that overtakes the answer before it breaks the
   * negotiation), so a description waits for everything before it, and a candidate for the description before it. A
   * request that fails is tried again.
   */
  private send(peer: Peer, kind: CallSignalView['kind'], payload: string) {
    // ICE-lite: the SFU learns this device's address from its checks.
    if (peer.id === SFU && kind === 'candidate') return
    const callId = this.callId
    const from = this.participantId
    if (!callId || !from) return
    const until = Date.now() + SIGNAL_TRIES_MS
    const current = () => this.status === 'joined' && this.participantId === from && this.peers.get(peer.id) === peer
    const post = async () => {
      for (let attempt = 0; current() && Date.now() < until; attempt++) {
        try {
          if (peer.id === SFU) await within(this.api.sfuSignal(callId, { from, kind, payload }))
          else await within(this.api.signal(callId, { from, to: peer.id, kind, payload }))
          this.heard()
          return
        } catch (error) {
          if (final(error)) {
            console.warn('[calls] signal refused', error)
            // The other device left, or this one was dropped: the heartbeat says which.
            if (statusOf(error) === 404) void this.heartbeat()
            return
          }
          await this.wait(attempt)
        }
      }
    }
    const outbox = this.outboxes.get(peer.id) ?? { description: Promise.resolve(), all: Promise.resolve() }
    const sent = (kind === 'description' ? outbox.all : outbox.description).then(post)
    this.outboxes.set(peer.id, {
      description: kind === 'description' ? sent : outbox.description,
      all: kind === 'description' ? sent : Promise.all([outbox.all, sent]),
    })
  }

  /** The wait before the next try of a request. */
  private wait(attempt: number): Promise<void> {
    const first = this.options.retryMs ?? 500
    return new Promise((resolve) => setTimeout(resolve, Math.min(first * 2 ** attempt, first * 10)))
  }

  /**
   * A live signal is applied at once, but only a read moves the cursor: a signal lost on the way (a cluster message, a
   * reconnect) is older than the next live one, and the next read still gets it. While a read runs, it brings the
   * signals in their order: a live one must not overtake them.
   */
  private receive(signal: CallSignalView) {
    if (this.seen.has(signal.id)) return
    if (signal.payload === null || this.fetching) {
      void this.fetchSignals()
      return
    }
    this.apply(signal)
  }

  /** False when the signal waits: its sender is not in the call (yet), so a later read must get it again. */
  private apply(signal: CallSignalView): boolean {
    if (this.seen.has(signal.id)) return true
    if (signal.payload === null) return false
    // From a device the call does not list (yet, or any more): a read after the next call update gets it.
    if (signal.from === SFU ? this.call?.route !== 'sfu' : this.call && !this.call.participants.some((participant) => participant.id === signal.from)) {
      return false
    }
    this.seen.add(signal.id)
    const peer = this.peer(signal.from)
    const payload = signal.payload
    // From the SFU to an earlier connection of this device.
    if (peer.connection !== null && signal.kind === 'description') {
      const { connection } = JSON.parse(payload) as { connection?: string | null }
      if (connection && connection !== peer.connection) return true
    }
    peer.queue = peer.queue
      .then(() => peer.link.receive(signal.kind, payload))
      .catch((error) => console.warn('[calls] signal not applied', error))
    return true
  }

  /** Reads the signals after the cursor. A read asked for while one runs runs again after it. */
  private fetchSignals(): Promise<void> {
    if (this.fetching) {
      this.fetchAgain = true
      return this.fetching
    }
    const callId = this.callId
    const participantId = this.participantId
    if (!callId || !participantId) return Promise.resolve()
    this.fetching = within(this.api.signals(callId, participantId, this.cursor))
      .then((signals) => {
        // Read for a device that this one no longer is.
        if (this.participantId !== participantId || this.status !== 'joined') return
        // The cursor stops before the first signal that waits, so the next read gets it again.
        let waiting = false
        for (const signal of [...signals].sort((a, b) => (a.id < b.id ? -1 : 1))) {
          if (!this.apply(signal)) waiting = true
          if (!waiting && (this.cursor === undefined || signal.id > this.cursor)) this.cursor = signal.id
        }
      })
      .catch((error) => console.warn('[calls] signals not read', error))
      .finally(() => {
        this.fetching = null
        if (this.fetchAgain) {
          this.fetchAgain = false
          void this.fetchSignals()
        }
      })
    return this.fetching
  }

  // Timers.

  private async heartbeat() {
    const callId = this.callId
    const participantId = this.participantId
    if (!callId || !participantId || this.status !== 'joined' || this.heartbeating) return
    this.heartbeating = true
    const current = () => this.status === 'joined' && this.participantId === participantId
    try {
      await within(this.api.heartbeat(callId, participantId))
      if (!current()) return
      this.heard()
      if (this.unsaved) void this.patch(this.flags())
      // Picks up any signal that the live socket lost.
      void this.fetchSignals()
      if (this.heartbeats++ % READ_EVERY_HEARTBEATS === READ_EVERY_HEARTBEATS - 1) void this.read()
    } catch (error) {
      if (!current()) return
      const status = statusOf(error)
      if (status === 404) void this.rejoin()
      // Signed out, or removed from the workspace.
      else if (status === 401 || status === 403) void this.end('dropped', false)
      else if (!this.lost && Date.now() - this.heardAt > LOST_MS) {
        this.lost = true
        this.emit()
      }
    } finally {
      this.heartbeating = false
    }
  }

  private async poll() {
    if (!this.polling || this.status !== 'joined') return
    void this.fetchSignals()
    await this.read()
  }

  private async read() {
    const calls = await within(this.api.list()).catch(() => null)
    if (calls) this.reconcile(calls)
  }

  /**
   * The server dropped this device (it slept, or had no network for a while) but the call may go on: it comes back as
   * a new participant, with its microphone, camera and screen share as they are.
   */
  private async rejoin() {
    const callId = this.callId
    if (this.status !== 'joined' || !callId) return
    this.status = 'reconnecting'
    this.closePeers()
    this.emit()
    for (let attempt = 0; this.status === 'reconnecting'; attempt++) {
      if (Date.now() - this.heardAt > REJOIN_MS) return void this.end('dropped', false)
      try {
        const joined = await within(this.api.join(this.conversationId, { device_id: this.options.deviceId, video: false, call_id: callId }))
        if (this.status !== 'reconnecting') {
          // Left meanwhile.
          await this.api.leave(joined.call.id, joined.participant_id).catch(() => {})
          return
        }
        this.seen.clear()
        this.cursor = undefined
        this.adopt(joined)
        this.repairFlags()
        void this.fetchSignals()
        return
      } catch (error) {
        if (this.status !== 'reconnecting') return
        if (final(error)) {
          const status = statusOf(error)
          this.error = error instanceof Error ? error.message : String(error)
          return void this.end(status === 404 ? 'ended' : status === 409 ? 'replaced' : 'dropped', false)
        }
        await this.wait(attempt)
      }
    }
  }

  /** Connections that got stuck: a lost offer or answer, or one that does not connect. */
  private watch(peer: Peer) {
    const now = Date.now()
    const state = peer.pc.connectionState
    peer.link.resendStale(ANSWER_MS)
    // While the server does not answer, nothing can be negotiated.
    if (state === 'connected' || state === undefined || this.lost) {
      peer.connectedAt = now
      return
    }
    if (now - peer.connectedAt < CONNECT_MS) return
    peer.connectedAt = now
    if (peer.id === SFU) this.reconnectSfu(peer)
    else peer.pc.restartIce()
  }

  private async sample() {
    const now = Date.now()
    const peers = this.peers.size
    for (const peer of [...this.peers.values()]) {
      this.watch(peer)
      if (this.peers.get(peer.id) !== peer) continue
      let report: Iterable<Record<string, unknown> & { type: string }>
      try {
        const stats = (await peer.pc.getStats()) as unknown as { values?: () => Iterable<never> } & Iterable<never>
        report = typeof stats.values === 'function' ? stats.values() : stats
      } catch {
        continue
      }
      const rows = [...report]
      const sample = sampleFromStats(rows)
      if (peer.id === SFU) {
        // One connection for everyone: its quality is each participant's, and the audio level comes per receiver.
        for (const id of Object.keys(this.sfuMedia)) {
          this.stats[id] = sample
          this.levels[id] = signalLevel(sample)
        }
        this.sfuSpeaking(rows, now)
      } else {
        this.stats[peer.id] = sample
        this.levels[peer.id] = signalLevel(sample)
        if (sample.audioLevel > SPEAKING_LEVEL) this.speakingUntil[peer.id] = now + SPEAKING_HOLD_MS
      }
      const own = rows.find((row) => row.type === 'media-source' && row.kind === 'audio')?.audioLevel
      if (typeof own === 'number' && own > SPEAKING_LEVEL && !this.local.muted && this.participantId) {
        this.speakingUntil[this.participantId] = now + SPEAKING_HOLD_MS
      }
      // Through the SFU the camera sends its three layers; the SFU picks for each receiver.
      if (peer.camera?.on && peer.id !== SFU) {
        peer.rung = nextRung(peer.rung, sample, { peers, capKbps: this.limits.camera_max_kbps })
        await this.applyRung(peer, budgetKbps(sample.availableKbps, peers, this.limits.camera_max_kbps))
      }
    }
    this.emit()
  }

  /**
   * Who speaks through the SFU: the audio level of each incoming audio track (its `inbound-rtp` stats, which mobile
   * has too), matched to the participant whose stream holds the track.
   */
  private sfuSpeaking(rows: Array<Record<string, unknown> & { type: string }>, now: number) {
    for (const row of rows) {
      if (row.type !== 'inbound-rtp' || row.kind !== 'audio') continue
      if (typeof row.audioLevel !== 'number' || row.audioLevel <= SPEAKING_LEVEL) continue
      const owner = Object.entries(this.sfuMedia).find(([, media]) =>
        media.main?.getAudioTracks().some((track) => track.id === row.trackIdentifier),
      )?.[0]
      if (owner) this.speakingUntil[owner] = now + SPEAKING_HOLD_MS
    }
  }

  private async applyRung(peer: Peer, budget: number) {
    const sender = peer.camera?.transceiver.sender
    if (!sender) return
    const rung = LADDER[peer.rung.rung] ?? LADDER[0]!
    const parameters = sender.getParameters()
    const encoding = parameters.encodings?.[0]
    if (!encoding) return
    if ('video' in rung) {
      encoding.active = false
    } else {
      const height = (sender.track?.getSettings().height as number | undefined) ?? 720
      encoding.active = true
      encoding.maxBitrate = budget * 1000
      encoding.maxFramerate = rung.fps
      encoding.scaleResolutionDownBy = Math.max(1, height / rung.height)
    }
    await sender.setParameters(parameters).catch(() => {})
  }

  // State.

  private patch(flags: CallFlags): Promise<void> {
    const callId = this.callId
    const participantId = this.participantId
    if (!callId || !participantId || this.status !== 'joined') return Promise.resolve()
    const patched = this.patches.then(async () => {
      if (this.participantId !== participantId || this.status !== 'joined') return
      try {
        await within(this.api.patch(callId, participantId, flags))
        this.unsaved = false
      } catch (error) {
        console.warn('[calls] state not saved', error)
        // Saved when the server is there again.
        this.unsaved = !final(error)
      }
    })
    this.patches = patched
    return patched
  }

  private async end(reason: EndReason, tellServer: boolean) {
    if (this.status === 'ended') return
    const callId = this.callId
    const participantId = this.participantId
    this.status = 'ended'
    this.endedReason = reason
    for (const timer of this.timers) clearInterval(timer)
    this.timers = []
    this.closePeers()
    for (const stream of [this.mic, this.camera, this.screen]) stop(stream)
    this.emit()
    if (tellServer && callId && participantId) await this.api.leave(callId, participantId).catch(() => {})
  }

  /** The call ended here. A method, so an `await` before it does not narrow the status. */
  private over(): boolean {
    return this.status === 'ended'
  }

  private emit() {
    this.cached = this.build()
    for (const listener of this.listeners) listener()
  }

  private build(): SessionSnapshot {
    const now = Date.now()
    const levels = Object.values(this.levels)
    const remote: Record<string, RemoteMedia> = {}
    for (const [id, peer] of this.peers) if (id !== SFU) remote[id] = peer.media
    Object.assign(remote, this.sfuMedia)
    return {
      state: this.lost && this.status === 'joined' ? 'reconnecting' : this.status,
      conversationId: this.conversationId,
      callId: this.callId,
      participantId: this.participantId,
      call: this.call,
      remote,
      levels: { ...this.levels },
      stats: { ...this.stats },
      speaking: Object.entries(this.speakingUntil)
        .filter(([, until]) => until > now)
        .map(([id]) => id),
      local: { ...this.local, cameraStream: this.camera, screenStream: this.screen },
      level: levels.includes('bad') ? 'bad' : levels.includes('weak') ? 'weak' : 'good',
      endedReason: this.endedReason,
      error: this.error,
    }
  }
}

function stop(stream: MediaStream | null) {
  for (const track of stream?.getTracks() ?? []) track.stop()
}

function statusOf(error: unknown): number | undefined {
  return (error as { status?: number } | null)?.status
}

/** An error that the same request would get again: the server refused it. */
function final(error: unknown): boolean {
  const status = statusOf(error)
  return status !== undefined && status >= 400 && status < 500 && status !== 408 && status !== 429
}

/** A request on a dead network may hang for minutes: it fails after `REQUEST_MS`. */
function within<T>(request: Promise<T>): Promise<T> {
  let timer: ReturnType<typeof setTimeout> | undefined
  const timeout = new Promise<never>((_, reject) => {
    timer = setTimeout(() => reject(new Error('The server did not answer.')), REQUEST_MS)
  })
  return Promise.race([request, timeout]).finally(() => clearTimeout(timer))
}
