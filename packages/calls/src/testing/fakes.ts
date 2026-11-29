/** Test doubles for WebRTC: enough of `RTCPeerConnection` and `MediaStream` for the negotiation and the session. */

type Description = { type: 'offer' | 'answer' | 'rollback'; sdp?: string }

let streamCounter = 0

export class FakeTrack {
  enabled = true
  readyState: 'live' | 'ended' = 'live'
  contentHint = ''
  onended: (() => void) | null = null
  readonly id = `track-${++streamCounter}`
  readonly kind: 'audio' | 'video'
  constructor(kind: 'audio' | 'video') {
    this.kind = kind
  }
  stop() {
    this.readyState = 'ended'
  }
  getSettings() {
    return { height: this.kind === 'video' ? 720 : undefined }
  }
}

export class FakeStream {
  readonly id = `stream-${++streamCounter}`
  readonly tracks: FakeTrack[]
  constructor(tracks: FakeTrack[] = []) {
    this.tracks = tracks
  }
  getTracks() {
    return this.tracks
  }
  getAudioTracks() {
    return this.tracks.filter((track) => track.kind === 'audio')
  }
  getVideoTracks() {
    return this.tracks.filter((track) => track.kind === 'video')
  }
  addTrack(track: FakeTrack) {
    this.tracks.push(track)
  }
  removeTrack(track: FakeTrack) {
    this.tracks.splice(this.tracks.indexOf(track), 1)
  }
}

export class FakeSender {
  parameters: { encodings: Record<string, unknown>[]; degradationPreference?: string } = { encodings: [{}] }
  track: FakeTrack | null
  constructor(track: FakeTrack | null) {
    this.track = track
  }
  getParameters() {
    return this.parameters
  }
  async setParameters(parameters: FakeSender['parameters']) {
    this.parameters = parameters
  }
  async replaceTrack(track: FakeTrack | null) {
    this.track = track
  }
}

type FakeInit = { direction?: string; streams?: FakeStream[]; sendEncodings?: Record<string, unknown>[] }

export class FakeTransceiver {
  private way: string
  readonly sender: FakeSender
  readonly init: FakeInit
  readonly mid: string | null
  private readonly changed: () => void
  constructor(sender: FakeSender, init: FakeInit, mid: string | null, changed: () => void) {
    this.sender = sender
    this.init = init
    this.mid = mid
    this.changed = changed
    this.way = init.direction ?? 'sendrecv'
  }
  get direction() {
    return this.way
  }
  set direction(way: string) {
    if (way === this.way) return
    this.way = way
    this.changed()
  }
}

/** Signaling states as the W3C spec moves them; each change of tracks asks for a negotiation. */
export class FakePeerConnection {
  signalingState: 'stable' | 'have-local-offer' | 'have-remote-offer' = 'stable'
  iceConnectionState = 'new'
  localDescription: Description | null = null
  remoteDescription: Description | null = null
  readonly senders: FakeSender[] = []
  readonly candidates: unknown[] = []
  closed = false
  restarts = 0
  onnegotiationneeded: (() => void) | null = null
  onicecandidate: ((event: { candidate: unknown }) => void) | null = null
  oniceconnectionstatechange: (() => void) | null = null
  onconnectionstatechange: (() => void) | null = null
  connectionState: string | undefined = undefined
  ontrack: ((event: unknown) => void) | null = null
  stats: Record<string, unknown>[] = []
  private offers = 0

  readonly name: string
  constructor(name: string) {
    this.name = name
  }

  addTrack(track: FakeTrack) {
    const sender = new FakeSender(track)
    this.senders.push(sender)
    queueMicrotask(() => this.onnegotiationneeded?.())
    return sender
  }
  removeTrack(sender: FakeSender) {
    sender.track = null
    queueMicrotask(() => this.onnegotiationneeded?.())
  }
  readonly transceivers: FakeTransceiver[] = []
  readonly channels: FakeChannel[] = []
  addTransceiver(track: FakeTrack, init: FakeInit = {}) {
    const sender = new FakeSender(track)
    this.senders.push(sender)
    const transceiver = new FakeTransceiver(sender, init, String(this.transceivers.length), () => queueMicrotask(() => this.onnegotiationneeded?.()))
    this.transceivers.push(transceiver)
    queueMicrotask(() => this.onnegotiationneeded?.())
    return transceiver
  }
  createDataChannel(label: string) {
    const channel = new FakeChannel(label)
    this.channels.push(channel)
    return channel
  }
  getSenders() {
    return this.senders
  }
  getTransceivers() {
    return this.transceivers
  }
  async createOffer(): Promise<Description> {
    return { type: 'offer', sdp: `offer ${this.name} ${++this.offers}` }
  }
  async createAnswer(): Promise<Description> {
    if (this.signalingState !== 'have-remote-offer') throw new Error(`${this.name}: no offer to answer`)
    return { type: 'answer', sdp: `answer ${this.name}` }
  }
  async setLocalDescription(description: Description) {
    if (description.type === 'rollback') {
      this.signalingState = 'stable'
      this.localDescription = null
      return
    }
    if (description.type === 'offer') {
      if (this.signalingState !== 'stable') throw new Error(`${this.name}: offer in ${this.signalingState}`)
      this.signalingState = 'have-local-offer'
    } else {
      if (this.signalingState !== 'have-remote-offer') throw new Error(`${this.name}: answer in ${this.signalingState}`)
      this.signalingState = 'stable'
    }
    this.localDescription = description
  }
  async setRemoteDescription(description: Description) {
    if (description.type === 'offer') {
      if (this.signalingState !== 'stable') throw new Error(`${this.name}: remote offer in ${this.signalingState}`)
      this.signalingState = 'have-remote-offer'
    } else {
      if (this.signalingState !== 'have-local-offer') throw new Error(`${this.name}: remote answer in ${this.signalingState}`)
      this.signalingState = 'stable'
    }
    this.remoteDescription = description
  }
  async addIceCandidate(candidate: unknown) {
    if (!this.remoteDescription) throw new Error(`${this.name}: candidate before description`)
    this.candidates.push(candidate)
  }
  restartIce() {
    this.restarts += 1
  }
  async getStats() {
    return this.stats
  }
  close() {
    this.closed = true
  }
}

/** Lets queued microtasks and awaited promises run. */
export async function settle(rounds = 20) {
  for (let i = 0; i < rounds; i++) await Promise.resolve()
}

export class FakeChannel {
  readonly label: string
  readyState: 'connecting' | 'open' = 'connecting'
  readonly sent: string[] = []
  onopen: (() => void) | null = null
  constructor(label: string) {
    this.label = label
  }
  send(data: string) {
    this.sent.push(data)
  }
  close() {}
  open() {
    this.readyState = 'open'
    this.onopen?.()
  }
}
