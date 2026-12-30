/**
 * Adaptive quality for a camera in a peer-to-peer call. The browser's congestion control sets the bitrate of each
 * connection; on top of it this ladder lowers the resolution, then the frame rate, then pauses the video (audio
 * stays) while the network is bad, and climbs back slowly.
 */

export type Rung = { height: number; fps: number } | { video: false }

export const LADDER: Rung[] = [
  { height: 720, fps: 30 },
  { height: 540, fps: 30 },
  { height: 360, fps: 24 },
  { height: 360, fps: 15 },
  { height: 180, fps: 15 },
  { video: false },
]

/** The bitrate a rung needs, in kb/s: below it the estimate counts as bad. */
const NEED_KBPS = [1200, 800, 450, 300, 150, 0]

/** Bad samples in a row before one rung down; good ones before one rung up. */
const DOWN_AFTER = 2
const UP_AFTER = 5

export type Sample = {
  rttMs: number
  /** 0 to 1. */
  loss: number
  availableKbps: number | null
  limitedByBandwidth: boolean
}

export type RungState = { rung: number; good: number; bad: number }

export type SignalLevel = 'good' | 'weak' | 'bad'

export function budgetKbps(availableKbps: number | null, peers: number, capKbps: number): number {
  if (availableKbps === null) return Math.round(capKbps / Math.max(1, peers))
  return Math.round(Math.min(capKbps, availableKbps / Math.max(1, peers)))
}

/** The rung after one stats sample (every 2 s). */
export function nextRung(state: RungState, sample: Sample, ctx: { peers: number; capKbps: number }): RungState {
  const budget = budgetKbps(sample.availableKbps, ctx.peers, ctx.capKbps)
  const bad = sample.loss > 0.05 || sample.limitedByBandwidth || budget < (NEED_KBPS[state.rung] ?? 0)
  if (bad) {
    const count = state.bad + 1
    if (count >= DOWN_AFTER && state.rung < LADDER.length - 1) return { rung: state.rung + 1, good: 0, bad: 0 }
    return { rung: state.rung, good: 0, bad: count }
  }
  const count = state.good + 1
  if (count >= UP_AFTER && state.rung > 0) return { rung: state.rung - 1, good: 0, bad: 0 }
  return { rung: state.rung, good: count, bad: 0 }
}

export function signalLevel(sample: Sample): SignalLevel {
  if (sample.rttMs > 500 || sample.loss > 0.08) return 'bad'
  if (sample.rttMs < 250 && sample.loss < 0.02) return 'good'
  return 'weak'
}

type Stat = Record<string, unknown> & { type: string }

/** A sample from `RTCPeerConnection.getStats()`, with the loudest remote audio level (0 to 1). */
export function sampleFromStats(report: Iterable<Stat>): Sample & { audioLevel: number } {
  let rttMs = 0
  let availableKbps: number | null = null
  let loss = 0
  let limitedByBandwidth = false
  let audioLevel = 0
  for (const stat of report) {
    const number = (key: string) => (typeof stat[key] === 'number' ? (stat[key] as number) : null)
    if (stat.type === 'candidate-pair' && stat.state === 'succeeded' && stat.nominated !== false) {
      const rtt = number('currentRoundTripTime')
      if (rtt !== null) rttMs = Math.round(rtt * 1000)
      const available = number('availableOutgoingBitrate')
      if (available !== null) availableKbps = Math.round(available / 1000)
    } else if (stat.type === 'remote-inbound-rtp') {
      loss = Math.max(loss, number('fractionLost') ?? 0)
    } else if (stat.type === 'outbound-rtp' && stat.kind === 'video') {
      if (stat.qualityLimitationReason === 'bandwidth') limitedByBandwidth = true
    } else if (stat.type === 'inbound-rtp' && stat.kind === 'audio') {
      audioLevel = Math.max(audioLevel, number('audioLevel') ?? 0)
    }
  }
  return { rttMs, loss, availableKbps, limitedByBandwidth, audioLevel }
}
