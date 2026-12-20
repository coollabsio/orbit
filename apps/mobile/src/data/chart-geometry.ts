// The shapes of the assistant's charts in plain SVG path text, so the drawing is testable without a device.

const fmt = (n: number) => Number(n.toFixed(2))

/**
 * Round axis steps (1, 2, 2.5 or 5 × 10ⁿ) from below zero or the smallest value to past the largest. With `whole`
 * (counts), steps are whole numbers: at least 1, and never 2.5.
 */
export function niceTicks(min: number, max: number, count = 4, whole = false): number[] {
  const lo = Math.min(0, min)
  const hi = Math.max(0, max)
  if (hi - lo <= 0) return [0, 1]
  const raw = (hi - lo) / count
  const magnitude = 10 ** Math.floor(Math.log10(raw))
  const norm = raw / magnitude
  const nice = magnitude * (norm <= 1 ? 1 : norm <= 2 ? 2 : norm <= 2.5 && !whole ? 2.5 : norm <= 5 ? 5 : 10)
  const step = whole ? Math.max(1, nice) : nice
  const first = Math.floor(lo / step)
  const last = Math.ceil(hi / step)
  return Array.from({ length: last - first + 1 }, (_, i) => Number(((first + i) * step).toFixed(10)))
}

/** A bar of width `w` from the baseline `base` to `end`; only the data end is rounded. */
export function barPath(x: number, base: number, end: number, w: number, r: number): string {
  const rr = Math.min(r, Math.abs(end - base), w / 2)
  const inner = end < base ? end + rr : end - rr
  return `M${fmt(x)} ${fmt(base)} V${fmt(inner)} Q${fmt(x)} ${fmt(end)} ${fmt(x + rr)} ${fmt(end)} H${fmt(x + w - rr)} Q${fmt(x + w)} ${fmt(end)} ${fmt(x + w)} ${fmt(inner)} V${fmt(base)} Z`
}

export const linePath = (points: [number, number][]) => points.map(([x, y], i) => `${i ? 'L' : 'M'}${fmt(x)} ${fmt(y)}`).join(' ')

/** A ring slice between two angles, in radians clockwise from twelve o'clock. */
export function arcPath(cx: number, cy: number, inner: number, outer: number, start: number, end: number): string {
  if (end - start >= Math.PI * 2 - 1e-9) return `${arcPath(cx, cy, inner, outer, start, start + Math.PI)} ${arcPath(cx, cy, inner, outer, start + Math.PI, end)}`
  const at = (r: number, a: number) => `${fmt(cx + r * Math.sin(a))} ${fmt(cy - r * Math.cos(a))}`
  const large = end - start > Math.PI ? 1 : 0
  return `M${at(outer, start)} A${outer} ${outer} 0 ${large} 1 ${at(outer, end)} L${at(inner, end)} A${inner} ${inner} 0 ${large} 0 ${at(inner, start)} Z`
}

/** Which of `n` points get an axis label when at most `max` fit: evenly spaced, always the first and the last. */
export function labelIndexes(n: number, max: number): number[] {
  if (n <= max) return Array.from({ length: n }, (_, i) => i)
  const step = Math.ceil((n - 1) / (max - 1))
  const picked: number[] = []
  for (let i = 0; i < n - 1; i += step) picked.push(i)
  if (n - 1 - picked[picked.length - 1] < step / 2) picked.pop()
  return [...picked, n - 1]
}
