import { describe, expect, test } from 'bun:test'

import { LADDER, budgetKbps, nextRung, sampleFromStats, signalLevel, type Sample } from './quality'

const good: Sample = { rttMs: 80, loss: 0, availableKbps: 3000, limitedByBandwidth: false }
const lossy: Sample = { rttMs: 80, loss: 0.1, availableKbps: 3000, limitedByBandwidth: false }
const ctx = { peers: 1, capKbps: 2500 }

describe('nextRung', () => {
  test('two bad samples in a row step down one rung', () => {
    let state = { rung: 0, good: 0, bad: 0 }
    state = nextRung(state, lossy, ctx)
    expect(state.rung).toBe(0)
    state = nextRung(state, lossy, ctx)
    expect(state.rung).toBe(1)
  })

  test('one bad sample between good ones keeps the rung', () => {
    let state = { rung: 2, good: 0, bad: 0 }
    state = nextRung(state, lossy, ctx)
    state = nextRung(state, good, ctx)
    state = nextRung(state, lossy, ctx)
    expect(state.rung).toBe(2)
  })

  test('five good samples in a row step up one rung', () => {
    let state = { rung: 3, good: 0, bad: 0 }
    for (let i = 0; i < 4; i++) state = nextRung(state, good, ctx)
    expect(state.rung).toBe(3)
    state = nextRung(state, good, ctx)
    expect(state.rung).toBe(2)
  })

  test('the rung stays inside the ladder', () => {
    let top = { rung: 0, good: 0, bad: 0 }
    for (let i = 0; i < 20; i++) top = nextRung(top, good, ctx)
    expect(top.rung).toBe(0)
    let bottom = { rung: LADDER.length - 1, good: 0, bad: 0 }
    for (let i = 0; i < 20; i++) bottom = nextRung(bottom, lossy, ctx)
    expect(bottom.rung).toBe(LADDER.length - 1)
    expect(LADDER[LADDER.length - 1]).toEqual({ video: false })
  })

  test('a bandwidth limit or a low estimate is bad', () => {
    let state = { rung: 0, good: 0, bad: 0 }
    const limited = { ...good, limitedByBandwidth: true }
    state = nextRung(nextRung(state, limited, ctx), limited, ctx)
    expect(state.rung).toBe(1)
    let slow = { rung: 0, good: 0, bad: 0 }
    const low = { ...good, availableKbps: 300 }
    slow = nextRung(nextRung(slow, low, ctx), low, ctx)
    expect(slow.rung).toBe(1)
  })
})

describe('budgetKbps', () => {
  test('splits the uplink between peers, up to the cap', () => {
    expect(budgetKbps(3000, 3, 2500)).toBe(1000)
    expect(budgetKbps(9000, 1, 2500)).toBe(2500)
    expect(budgetKbps(null, 2, 2500)).toBe(1250)
  })
})

describe('signalLevel', () => {
  test('edges at 250 and 500 ms and 2% and 8% loss', () => {
    expect(signalLevel({ ...good, rttMs: 249, loss: 0.019 })).toBe('good')
    expect(signalLevel({ ...good, rttMs: 250 })).toBe('weak')
    expect(signalLevel({ ...good, loss: 0.02 })).toBe('weak')
    expect(signalLevel({ ...good, rttMs: 501 })).toBe('bad')
    expect(signalLevel({ ...good, loss: 0.081 })).toBe('bad')
  })
})

describe('sampleFromStats', () => {
  test('reads the selected pair, the remote loss and the bandwidth limit', () => {
    const report = [
      { type: 'candidate-pair', id: 'cp1', state: 'succeeded', nominated: true, currentRoundTripTime: 0.12, availableOutgoingBitrate: 1_800_000 },
      { type: 'candidate-pair', id: 'cp2', state: 'failed', nominated: false, currentRoundTripTime: 2 },
      { type: 'outbound-rtp', kind: 'video', qualityLimitationReason: 'bandwidth' },
      { type: 'remote-inbound-rtp', kind: 'video', fractionLost: 0.04 },
      { type: 'remote-inbound-rtp', kind: 'audio', fractionLost: 0.01 },
      { type: 'inbound-rtp', kind: 'audio', audioLevel: 0.3 },
    ]
    const sample = sampleFromStats(report)
    expect(sample.rttMs).toBe(120)
    expect(sample.availableKbps).toBe(1800)
    expect(sample.loss).toBe(0.04)
    expect(sample.limitedByBandwidth).toBe(true)
    expect(sample.audioLevel).toBe(0.3)
  })
})
