/** Shared reading of tool results that the web and mobile cards show. */

type Record_ = Record<string, unknown>

const isRecord = (value: unknown): value is Record_ => typeof value === 'object' && value !== null && !Array.isArray(value)
const words = (value: unknown) => (typeof value === 'string' ? value : '')

/**
 * The sender's name, else address: a thread lists its senders (`from` is a list), one message of a thread has one
 * sender or none (`from` is a person or null).
 */
export function senderName(from: unknown): string {
  const first = Array.isArray(from) ? from[0] : from
  if (!isRecord(first)) return ''
  return words(first.name) || words(first.address)
}

/** A property value as text: people by name, pages by title, a date range as "start – end", lists joined. */
function cellText(value: unknown): string {
  if (value === null || value === undefined) return ''
  if (Array.isArray(value)) return value.map(cellText).filter(Boolean).join(', ')
  if (isRecord(value)) {
    if (typeof value.name === 'string') return value.name
    if (typeof value.title === 'string') return value.title
    if (typeof value.start === 'string') return typeof value.end === 'string' && value.end ? `${value.start} – ${value.end}` : value.start
    return JSON.stringify(value)
  }
  return String(value)
}

/**
 * Rows of `query_database` as a table: the title, then the row properties (`values`, in the order they first come),
 * at most `maxColumns` columns in all. The row's metadata (id, url, who made it) is not a column.
 */
export function databaseTable(rows: readonly Record_[], maxColumns = 6): { columns: string[]; rows: string[][] } {
  const properties: string[] = []
  for (const row of rows) {
    for (const key of Object.keys(isRecord(row.values) ? row.values : {})) if (!properties.includes(key)) properties.push(key)
  }
  const shown = properties.slice(0, Math.max(0, maxColumns - 1))
  return {
    columns: ['Title', ...shown],
    rows: rows.map((row) => {
      const values = isRecord(row.values) ? row.values : {}
      return [words(row.title), ...shown.map((key) => cellText(values[key]))]
    }),
  }
}
