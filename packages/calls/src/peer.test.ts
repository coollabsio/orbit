import { describe, expect, test } from 'bun:test'

import { createPeerLink, type PeerLink } from './peer'
import { FakePeerConnection, FakeTrack, settle } from './testing/fakes'

type Message = { kind: 'description' | 'candidate'; payload: string }

/** Two links whose messages go through queues that the test delivers. */
function pair() {
  const a = new FakePeerConnection('a')
  const b = new FakePeerConnection('b')
  const toB: Message[] = []
  const toA: Message[] = []
  const errors: unknown[] = []
  const linkA = createPeerLink({ pc: a as unknown as RTCPeerConnection, polite: false, send: (kind, payload) => toB.push({ kind, payload }) })
  const linkB = createPeerLink({ pc: b as unknown as RTCPeerConnection, polite: true, send: (kind, payload) => toA.push({ kind, payload }) })
  async function deliver() {
    for (let round = 0; round < 10 && (toA.length || toB.length); round++) {
      const forB = toB.splice(0)
      const forA = toA.splice(0)
      for (const message of forB) await linkB.receive(message.kind, message.payload).catch((error) => errors.push(error))
      for (const message of forA) await linkA.receive(message.kind, message.payload).catch((error) => errors.push(error))
      await settle()
    }
  }
  return { a, b, linkA, linkB, deliver, errors, toA, toB }
}

describe('createPeerLink', () => {
  test('one side adds a track: offer and answer leave both stable', async () => {
    const { a, b, deliver, errors } = pair()
    a.addTrack(new FakeTrack('audio'))
    await settle()
    await deliver()
    expect(errors).toEqual([])
    expect(a.signalingState).toBe('stable')
    expect(b.signalingState).toBe('stable')
    expect(b.remoteDescription?.sdp).toBe('offer a 1')
  })

  test('both sides offer at once: the polite side gives way and nothing throws', async () => {
    const { a, b, deliver, errors } = pair()
    a.addTrack(new FakeTrack('audio'))
    b.addTrack(new FakeTrack('audio'))
    await settle()
    await deliver()
    expect(errors).toEqual([])
    expect(a.signalingState).toBe('stable')
    expect(b.signalingState).toBe('stable')
    // The impolite side's offer won; the polite side answered it and then offered its own track.
    expect(b.remoteDescription?.sdp?.startsWith('offer a')).toBe(true)
    expect(a.remoteDescription?.sdp?.startsWith('offer b') || a.remoteDescription?.sdp === 'answer b').toBe(true)
  })

  test('a candidate that comes before the description waits for it', async () => {
    const { b, linkB } = pair()
    await linkB.receive('candidate', JSON.stringify({ candidate: 'c1' }))
    expect(b.candidates).toEqual([])
    await linkB.receive('description', JSON.stringify({ type: 'offer', sdp: 'offer a 1' }))
    await settle()
    expect(b.candidates).toEqual([{ candidate: 'c1' }])
  })

  test('tune changes the local descriptions it sends', async () => {
    const a = new FakePeerConnection('a')
    const sent: Message[] = []
    const link: PeerLink = createPeerLink({
      pc: a as unknown as RTCPeerConnection,
      polite: false,
      send: (kind, payload) => sent.push({ kind, payload }),
      tune: (sdp) => `${sdp} tuned`,
    })
    a.addTrack(new FakeTrack('audio'))
    await settle()
    expect(JSON.parse(sent[0]!.payload).sdp).toBe('offer a 1 tuned')
    link.close()
    expect(a.closed).toBe(true)
  })

  test('a failed connection restarts ICE', async () => {
    const { a } = pair()
    a.iceConnectionState = 'failed'
    a.oniceconnectionstatechange?.()
    expect(a.restarts).toBe(1)
  })

  test('a change the browser does not report is offered, after the negotiation that runs', async () => {
    const a = new FakePeerConnection('a')
    const sent: Message[] = []
    let needs = false
    const link = createPeerLink({ pc: a as unknown as RTCPeerConnection, polite: true, send: (kind, payload) => sent.push({ kind, payload }), needsOffer: () => needs })
    link.negotiate()
    await settle()
    expect(sent).toHaveLength(0)
    needs = true
    link.negotiate()
    await settle()
    expect(sent).toHaveLength(1)
    // Changed again while that offer waits for its answer.
    link.negotiate()
    await settle()
    expect(sent).toHaveLength(1)
    await link.receive('description', JSON.stringify({ type: 'answer', sdp: 'answer b' }))
    await settle()
    expect(sent).toHaveLength(2)
    // The other side refuses it: it is not offered for ever.
    await link.receive('description', JSON.stringify({ type: 'answer', sdp: 'answer b' }))
    await settle()
    expect(sent).toHaveLength(2)
  })

  test('an answer that comes twice changes nothing', async () => {
    const { a, linkA } = pair()
    a.addTrack(new FakeTrack('audio'))
    await settle()
    await linkA.receive('description', JSON.stringify({ type: 'answer', sdp: 'answer b' }))
    await linkA.receive('description', JSON.stringify({ type: 'answer', sdp: 'answer b' }))
    expect(a.signalingState).toBe('stable')
  })
})
