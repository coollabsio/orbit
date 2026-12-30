/** Opus settings in a session description, and codec order for `setCodecPreferences`. */

export type OpusOptions = { stereo: boolean; maxKbps: number }

/**
 * Sets in-band FEC, DTX, the bitrate and stereo on every Opus payload of each media section. `options` gets the
 * section's `a=mid` (screen audio is stereo, the microphone mono).
 */
export function tuneOpus(sdp: string, options: (mid: string | null) => OpusOptions): string {
  const ending = sdp.endsWith('\r\n') ? '\r\n' : ''
  const lines = sdp.split('\r\n')
  if (ending) lines.pop()
  const sections: string[][] = [[]]
  for (const line of lines) {
    if (line.startsWith('m=')) sections.push([])
    sections[sections.length - 1]!.push(line)
  }
  let changed = false
  const out = sections.map((section) => {
    if (!section[0]?.startsWith('m=audio')) return section
    const mid = section.find((line) => line.startsWith('a=mid:'))?.slice('a=mid:'.length) ?? null
    const opus = section
      .map((line) => /^a=rtpmap:(\d+) opus\/48000/i.exec(line)?.[1])
      .filter((payload): payload is string => payload !== undefined)
    if (opus.length === 0) return section
    changed = true
    const wanted = options(mid)
    const result = [...section]
    for (const payload of opus) {
      const params: [string, string][] = [
        ['useinbandfec', '1'],
        ['usedtx', '1'],
        ['maxaveragebitrate', String(wanted.maxKbps * 1000)],
        ['stereo', wanted.stereo ? '1' : '0'],
      ]
      if (wanted.stereo) params.push(['sprop-stereo', '1'])
      const prefix = `a=fmtp:${payload} `
      const index = result.findIndex((line) => line.startsWith(prefix))
      const existing = index >= 0 ? result[index]!.slice(prefix.length).split(';').filter(Boolean) : []
      const map = new Map(existing.map((pair) => pair.split('=') as [string, string]))
      for (const [key, value] of params) map.set(key, value)
      const line = prefix + [...map].map(([key, value]) => `${key}=${value}`).join(';')
      if (index >= 0) result[index] = line
      else result.splice(result.findIndex((entry) => entry.startsWith(`a=rtpmap:${payload} `)) + 1, 0, line)
    }
    return result
  })
  if (!changed) return sdp
  return out.flat().join('\r\n') + ending
}

/** `codecs` with the ones in `order` first, in that order; the others keep their place after them. */
export function preferCodecs<T extends { mimeType: string }>(codecs: T[], order: string[]): T[] {
  const rank = (codec: T) => {
    const index = order.findIndex((mime) => mime.toLowerCase() === codec.mimeType.toLowerCase())
    return index < 0 ? order.length : index
  }
  return codecs
    .map((codec, index) => ({ codec, index }))
    .sort((a, b) => rank(a.codec) - rank(b.codec) || a.index - b.index)
    .map(({ codec }) => codec)
}
