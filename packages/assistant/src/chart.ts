/** The props of the catalog's Chart, as show_ui sends them. */
export type ChartSpec = {
  kind: 'bar' | 'line' | 'area' | 'donut'
  title?: string | null
  x: string
  series: { key: string; label: string }[]
  rows: Record<string, string | number | null>[]
}

/** A donut shows at most this many slices; past it the smallest fold into "Other". */
export const maxSlices = 6

const none = 'None'

/** A number, or numeric text; anything else counts as 0. */
export function chartValue(value: unknown): number {
  if (typeof value === 'number') return Number.isFinite(value) ? value : 0
  if (typeof value === 'string' && value.trim() !== '') {
    const n = Number(value)
    return Number.isFinite(n) ? n : 0
  }
  return 0
}

const xLabel = (value: unknown) => (value === null || value === undefined || value === '' ? none : String(value))

/** The rows along the axis: the x label and one number per series, in the spec's order. */
export function chartPoints(spec: ChartSpec): { x: string; values: number[] }[] {
  return spec.rows.map((row) => ({ x: xLabel(row[spec.x]), values: spec.series.map((s) => chartValue(row[s.key])) }))
}

/** Every value is a whole number (counts): the value axis steps by whole numbers too, never 0.25 of a task. */
export function wholeValues(spec: ChartSpec): boolean {
  return chartPoints(spec).every((p) => p.values.every(Number.isInteger))
}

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

/** A donut's slices from its first series: positive values only, largest first, the rest folded into "Other". */
export function donutSlices(spec: ChartSpec): { label: string; value: number; other: boolean }[] {
  const key = spec.series[0]?.key
  const slices = spec.rows
    .map((row) => ({ label: xLabel(row[spec.x]), value: key ? chartValue(row[key]) : 0, other: false }))
    .filter((slice) => slice.value > 0)
    .sort((a, b) => b.value - a.value)
  if (slices.length <= maxSlices) return slices
  const rest = slices.slice(maxSlices - 1).reduce((sum, slice) => sum + slice.value, 0)
  return [...slices.slice(0, maxSlices - 1), { label: 'Other', value: rest, other: true }]
}

const heading = (key: string) => {
  const words = key.replace(/[_-]+/g, ' ').trim()
  return words ? words[0].toUpperCase() + words.slice(1) : key
}

/** The same numbers as a table, the chart's text view: every row, x first, then each series. */
export function chartTable(spec: ChartSpec): { columns: { key: string; label: string }[]; rows: string[][] } {
  return {
    columns: [{ key: spec.x, label: heading(spec.x) }, ...spec.series.map((s) => ({ key: s.key, label: s.label }))],
    rows: spec.rows.map((row) => [xLabel(row[spec.x]), ...spec.series.map((s) => (row[s.key] === null || row[s.key] === undefined ? '' : String(row[s.key])))]),
  }
}

const kindName: Record<ChartSpec['kind'], string> = { bar: 'Bar chart', line: 'Line chart', area: 'Area chart', donut: 'Donut chart' }

/** The chart's accessible name. */
export function chartLabel(spec: ChartSpec): string {
  if (spec.title) return `${kindName[spec.kind]}: ${spec.title}`
  const labels = spec.series.map((s) => s.label)
  const named = labels.length > 1 ? `${labels.slice(0, -1).join(', ')} and ${labels[labels.length - 1]}` : labels[0]
  return `${kindName[spec.kind]}: ${named} by ${spec.x}`
}

const compact = new Intl.NumberFormat('en-US', { notation: 'compact', maximumFractionDigits: 1 })

/** "1.5K": numbers on an axis. */
export const compactNumber = (n: number) => compact.format(n)

const monthDay = new Intl.DateTimeFormat('en-US', { month: 'short', day: 'numeric', timeZone: 'UTC' })

/** A label along the axis: an ISO date as "Dec 14", other text cut to ten characters. The table has them whole. */
export function axisLabel(value: unknown): string {
  const text = String(value)
  if (/^\d{4}-\d{2}-\d{2}$/.test(text)) {
    const at = Date.parse(`${text}T00:00:00Z`)
    if (!Number.isNaN(at)) return monthDay.format(at)
  }
  return text.length > 10 ? `${text.slice(0, 10)}…` : text
}
