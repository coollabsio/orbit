import { expect, test } from 'bun:test'
import { testTurn } from './turnTest'

class FakePc {
  onicecandidate: ((event: { candidate: { type?: string; candidate: string } | null }) => void) | null = null
  closed = false
  config: RTCConfiguration
  candidates: string[]
  constructor(config: RTCConfiguration, candidates: string[]) {
    this.config = config
    this.candidates = candidates
  }
  createDataChannel() {}
  async createOffer() {
    return { type: 'offer', sdp: '' }
  }
  async setLocalDescription() {
    for (const type of this.candidates) queueMicrotask(() => this.onicecandidate?.({ candidate: { type, candidate: `candidate typ ${type}` } }))
    queueMicrotask(() => this.onicecandidate?.({ candidate: null }))
  }
  close() {
    this.closed = true
  }
}

const servers = [{ urls: ['turn:203.0.113.7:3478?transport=udp'], username: 'u', credential: 'p' }]

test('a relay candidate means TURN works', async () => {
  let pc!: FakePc
  const result = await testTurn(servers, (config) => (pc = new FakePc(config, ['relay'])) as unknown as RTCPeerConnection, 500)
  expect(result).toBe('ok')
  expect(pc.config.iceTransportPolicy).toBe('relay')
  expect(pc.closed).toBe(true)
})

test('gathering ends without a relay candidate: not reachable', async () => {
  expect(await testTurn(servers, (config) => new FakePc(config, []) as unknown as RTCPeerConnection, 500)).toBe('unreachable')
})

test('no TURN server to test', async () => {
  expect(await testTurn([], (config) => new FakePc(config, ['relay']) as unknown as RTCPeerConnection, 500)).toBe('none')
})
