import { describe, expect, test } from 'bun:test'

import { preferCodecs, tuneOpus } from './sdp'

const OFFER = [
  'v=0',
  'o=- 46117317 2 IN IP4 127.0.0.1',
  's=-',
  't=0 0',
  'a=group:BUNDLE 0 1 2',
  'm=audio 9 UDP/TLS/RTP/SAVPF 111 63 0',
  'c=IN IP4 0.0.0.0',
  'a=mid:0',
  'a=rtpmap:111 opus/48000/2',
  'a=rtcp-fb:111 transport-cc',
  'a=fmtp:111 minptime=10;useinbandfec=1',
  'a=rtpmap:63 red/48000/2',
  'a=fmtp:63 111/111',
  'a=rtpmap:0 PCMU/8000',
  'm=video 9 UDP/TLS/RTP/SAVPF 96',
  'c=IN IP4 0.0.0.0',
  'a=mid:1',
  'a=rtpmap:96 VP8/90000',
  'm=audio 9 UDP/TLS/RTP/SAVPF 111',
  'c=IN IP4 0.0.0.0',
  'a=mid:2',
  'a=rtpmap:111 opus/48000/2',
  '',
].join('\r\n')

describe('tuneOpus', () => {
  test('sets FEC, DTX, bitrate and mono on every Opus line, and keeps the rest', () => {
    const tuned = tuneOpus(OFFER, () => ({ stereo: false, maxKbps: 32 }))
    const lines = tuned.split('\r\n')
    expect(lines).toContain('a=fmtp:111 minptime=10;useinbandfec=1;usedtx=1;maxaveragebitrate=32000;stereo=0')
    expect(lines).toContain('a=fmtp:63 111/111')
    expect(lines).toContain('a=rtpmap:96 VP8/90000')
    expect(tuned.endsWith('\r\n')).toBe(true)
    expect(lines.filter((line) => line.startsWith('a=fmtp:111'))).toHaveLength(2)
  })

  test('adds a missing fmtp line, and uses the options of each section', () => {
    const tuned = tuneOpus(OFFER, (mid) => (mid === '2' ? { stereo: true, maxKbps: 96 } : { stereo: false, maxKbps: 32 }))
    const lines = tuned.split('\r\n')
    const screen = lines.slice(lines.indexOf('a=mid:2'))
    expect(screen).toContain('a=fmtp:111 useinbandfec=1;usedtx=1;maxaveragebitrate=96000;stereo=1;sprop-stereo=1')
    expect(screen.indexOf('a=rtpmap:111 opus/48000/2')).toBeLessThan(screen.indexOf('a=fmtp:111 useinbandfec=1;usedtx=1;maxaveragebitrate=96000;stereo=1;sprop-stereo=1'))
  })

  test('an SDP without Opus is unchanged', () => {
    const video = 'v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\na=rtpmap:96 VP8/90000\r\n'
    expect(tuneOpus(video, () => ({ stereo: false, maxKbps: 32 }))).toBe(video)
  })
})

describe('preferCodecs', () => {
  test('moves the named codecs first, in order, and keeps the others in place', () => {
    const codecs = [{ mimeType: 'video/VP8' }, { mimeType: 'video/H264' }, { mimeType: 'video/rtx' }, { mimeType: 'video/AV1' }, { mimeType: 'video/VP9' }]
    expect(preferCodecs(codecs, ['video/AV1', 'video/VP9']).map((codec) => codec.mimeType)).toEqual([
      'video/AV1',
      'video/VP9',
      'video/VP8',
      'video/H264',
      'video/rtx',
    ])
  })

  test('compares mime types without case', () => {
    expect(preferCodecs([{ mimeType: 'audio/opus' }, { mimeType: 'audio/red' }], ['audio/RED']).map((codec) => codec.mimeType)).toEqual([
      'audio/red',
      'audio/opus',
    ])
  })
})
