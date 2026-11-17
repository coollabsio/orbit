/**
 * One device in one call: its microphone, camera and screen, and a peer-to-peer connection to every other device
 * of the call (a mesh). The same code runs in the browser and in the app; `CallPlatform` gives it the platform's
 * WebRTC and media.
 */

import { createPeerLink, type PeerLink } from './peer'
import { LADDER, budgetKbps, nextRung, sampleFromStats, signalLevel, type RungState, type Sample, type SignalLevel } from './quality'
import { preferCodecs, tuneOpus, type OpusOptions } from './sdp'
import type { CallApi, CallFlags, CallLimits, CallSignalView, CallView, CallWire, IceServer, LayerWish, NoiseMode } from './types'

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
  state: 'idle' | 'joining' | 'joined' | 'ended'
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
}

const HEARTBEAT_MS = 10_000
const STATS_MS = 2_000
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

type Peer = {
  id: string
  pc: RTCPeerConnection
  link: PeerLink
  rung: RungState
  /** The remote side's screen stream id, from its descriptions. */
  remoteScreen: string | null
  media: RemoteMedia
  camera: RTCRtpSender | null
  screen: RTCRtpSender[]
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

  async join(conversationId: string, { video }: { video: boolean }): Promise<void> {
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
      const joined = await this.api.join(conversationId, { device_id: this.options.deviceId, video })
      // Left while the server made the participant: it leaves again, so nobody waits for it.
      if (this.status !== 'joining') {
        await this.api.leave(joined.call.id, joined.participant_id).catch(() => {})
        return
      }
      this.callId = joined.call.id
      this.participantId = joined.participant_id
      this.iceServers = joined.ice_servers
      this.limits = joined.limits
      this.status = 'joined'
      this.sync(joined.call)
      if (this.options.timers !== false) {
        this.timers.push(setInterval(() => void this.heartbeat(), HEARTBEAT_MS))
        this.timers.push(setInterval(() => void this.sample(), STATS_MS))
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

  /** The live socket connected again: signals may have been missed. */
  async onReconnect(): Promise<void> {
    if (this.status === 'joined') await this.fetchSignals()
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
  }

  private async switchCamera(on: boolean): Promise<void> {
    if (on) {
      this.camera = await this.platform.getCamera(this.limits)
      for (const peer of this.peers.values()) this.addCamera(peer)
    } else {
      for (const peer of this.peers.values()) {
        if (peer.camera) peer.pc.removeTrack(peer.camera)
        peer.camera = null
      }
      for (const track of this.camera?.getTracks() ?? []) track.stop()
      this.camera = null
    }
    this.local.camera = on
    this.emit()
    await this.patch({ camera: on })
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
    for (const track of screen.getVideoTracks()) {
      track.contentHint = smooth ? 'motion' : 'detail'
      track.addEventListener?.('ended', () => void this.stopScreen())
    }
    for (const track of screen.getAudioTracks()) track.contentHint = 'music'
    this.screen = screen
    for (const peer of this.peers.values()) this.addScreen(peer)
    this.local.screen = true
    this.emit()
    await this.patch({ screen: true })
  }

  async stopScreen(): Promise<void> {
    if (!this.local.screen) return
    for (const peer of this.peers.values()) {
      for (const sender of peer.screen) peer.pc.removeTrack(sender)
      peer.screen = []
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
    this.call = call
    const others = new Set(call.participants.map((participant) => participant.id))
    if (!others.has(this.participantId ?? '')) {
      void this.end('dropped', false)
      return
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
      media: {},
      camera: null,
      screen: [],
      queue: Promise.resolve(),
    }
    peer.link = createPeerLink({
      pc,
      // The SFU is the impolite side: the device gives way.
      polite: id === SFU || (this.participantId ?? '') < id,
      send: (kind, payload) => this.send(id, kind, payload),
      tune: (sdp) => tuneOpus(sdp, (mid) => (this.isScreenAudio(peer, mid) ? SCREEN_AUDIO : VOICE)),
      describe: () => ({ screen: this.screen?.id ?? null }),
      onDescribed: (fields) => {
        peer.remoteScreen = typeof fields.screen === 'string' ? fields.screen : null
      },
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
      const sender = pc.addTrack(track, this.mic!)
      this.prefer(pc, sender, 'audio', ['audio/red', 'audio/opus'])
    }
    if (this.camera) this.addCamera(peer)
    if (this.screen) this.addScreen(peer)
    return peer
  }

  private addCamera(peer: Peer) {
    const track = this.camera?.getVideoTracks()[0]
    if (!track) return
    if (peer.id === SFU) {
      // Three layers: the SFU sends each receiver the one that fits its connection and tile.
      const high = this.limits.camera_max_kbps
      peer.camera = peer.pc.addTransceiver(track, {
        direction: 'sendonly',
        streams: [this.mic ?? this.camera!],
        sendEncodings: [
          { rid: 'l', scaleResolutionDownBy: 4, maxBitrate: LOW_KBPS * 1000 },
          { rid: 'm', scaleResolutionDownBy: 2, maxBitrate: Math.max(MEDIUM_MIN_KBPS, Math.round(high / 3)) * 1000 },
          { rid: 'h', scaleResolutionDownBy: 1, maxBitrate: high * 1000 },
        ],
      }).sender
      return
    }
    peer.camera = peer.pc.addTrack(track, this.mic ?? this.camera!)
  }

  private addScreen(peer: Peer) {
    const screen = this.screen
    if (!screen) return
    // The share's choice (smooth motion or sharp text) lives on its track, so a new connection (the SFU) keeps it.
    const smooth = screen.getVideoTracks()[0]?.contentHint === 'motion'
    for (const track of screen.getTracks()) {
      const sender = peer.pc.addTrack(track, screen)
      peer.screen.push(sender)
      if (track.kind === 'video') {
        this.prefer(peer.pc, sender, 'video', SCREEN_CODECS)
        const parameters = sender.getParameters()
        parameters.degradationPreference = smooth ? 'maintain-framerate' : 'maintain-resolution'
        for (const encoding of parameters.encodings ?? []) encoding.maxFramerate = this.limits.screen_max_fps
        void sender.setParameters(parameters).catch(() => {})
      }
    }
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
    if (mid === null) return false
    return peer.pc
      .getTransceivers()
      .some((transceiver) => transceiver.mid === mid && peer.screen.includes(transceiver.sender) && transceiver.sender.track?.kind === 'audio')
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
    if (stream.id === peer.remoteScreen) peer.media = { ...peer.media, screen: stream }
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

  private send(to: string, kind: CallSignalView['kind'], payload: string) {
    if (!this.callId || !this.participantId) return
    if (to === SFU) {
      void this.api.sfuSignal(this.callId, { from: this.participantId, kind, payload }).catch((error) => {
        console.warn('[calls] SFU signal failed', error)
      })
      return
    }
    void this.api.signal(this.callId, { from: this.participantId, to, kind, payload }).catch((error) => {
      console.warn('[calls] signal failed', error)
    })
  }

  /**
   * A live signal is applied at once, but only a read moves the cursor: a signal lost on the way (a cluster message, a
   * reconnect) is older than the next live one, and the next read still gets it.
   */
  private receive(signal: CallSignalView) {
    if (this.seen.has(signal.id)) return
    if (signal.payload === null) {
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
    this.fetching = this.api
      .signals(callId, participantId, this.cursor)
      .then((signals) => {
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
    if (!this.callId || !this.participantId) return
    try {
      await this.api.heartbeat(this.callId, this.participantId)
      // Picks up any signal that the live socket lost.
      void this.fetchSignals()
    } catch (error) {
      if ((error as { status?: number }).status === 404) void this.end('dropped', false)
    }
  }

  private async sample() {
    const now = Date.now()
    const peers = this.peers.size
    for (const peer of this.peers.values()) {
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
      if (peer.camera && peer.id !== SFU) {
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
    const sender = peer.camera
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

  private async patch(flags: CallFlags) {
    if (!this.callId || !this.participantId || this.status !== 'joined') return
    await this.api.patch(this.callId, this.participantId, flags).catch((error) => {
      console.warn('[calls] state not saved', error)
    })
  }

  private async end(reason: EndReason, tellServer: boolean) {
    if (this.status === 'ended') return
    const callId = this.callId
    const participantId = this.participantId
    this.status = 'ended'
    this.endedReason = reason
    for (const timer of this.timers) clearInterval(timer)
    this.timers = []
    for (const peer of this.peers.values()) peer.link.close()
    this.peers.clear()
    for (const stream of [this.mic, this.camera, this.screen]) for (const track of stream?.getTracks() ?? []) track.stop()
    this.emit()
    if (tellServer && callId && participantId) await this.api.leave(callId, participantId).catch(() => {})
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
      state: this.status,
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
