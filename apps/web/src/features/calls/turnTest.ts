import type { IceServer } from '@orbit/calls/types'

export type TurnTestResult = 'ok' | 'unreachable' | 'none'

/**
 * Tests the TURN servers from this browser: a relay-only connection gathers candidates, and a `relay` candidate
 * means the server answered with an allocation. `none` when there is no TURN server to test.
 */
export function testTurn(
  servers: IceServer[],
  create: (config: RTCConfiguration) => RTCPeerConnection = (config) => new RTCPeerConnection(config),
  timeoutMs = 5000,
): Promise<TurnTestResult> {
  const turn = servers.filter((server) => server.urls.some((url) => url.startsWith('turn')))
  if (turn.length === 0) return Promise.resolve('none')
  const pc = create({
    iceTransportPolicy: 'relay',
    iceServers: turn.map((server) => ({ urls: server.urls, username: server.username ?? undefined, credential: server.credential ?? undefined })),
  })
  return new Promise<TurnTestResult>((resolve) => {
    const done = (result: TurnTestResult) => {
      clearTimeout(timer)
      pc.onicecandidate = null
      pc.close()
      resolve(result)
    }
    const timer = setTimeout(() => done('unreachable'), timeoutMs)
    pc.onicecandidate = (event) => {
      if (!event.candidate) done('unreachable')
      else if (event.candidate.type === 'relay' || event.candidate.candidate.includes(' typ relay')) done('ok')
    }
    pc.createDataChannel('turn-test')
    void pc
      .createOffer()
      .then((offer) => pc.setLocalDescription(offer))
      .catch(() => done('unreachable'))
  })
}
