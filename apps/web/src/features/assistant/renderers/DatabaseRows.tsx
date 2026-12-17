import { Empty, ResultCard, itemsOf, type RendererProps } from './shared'

const maxColumns = 6
const maxRows = 50

const cell = (value: unknown) => (value === null || value === undefined ? '' : typeof value === 'object' ? JSON.stringify(value) : String(value))

/** Rows of a database view, as a table of their first columns. */
export function DatabaseRows({ output }: RendererProps) {
  const rows = itemsOf(output)
  const columns = [...new Set(rows.flatMap((row) => Object.keys(row)))].filter((key) => key !== 'id').slice(0, maxColumns)
  return (
    <ResultCard title={rows.length === 1 ? '1 row' : `${rows.length} rows`}>
      {rows.length ? (
        <div className="max-h-80 overflow-auto">
          <table className="w-full text-left text-xs">
            <thead className="sticky top-0 bg-card text-muted-foreground"><tr>{columns.map((c) => <th key={c} className="px-3 py-1.5 font-medium whitespace-nowrap">{c}</th>)}</tr></thead>
            <tbody className="divide-y divide-border">
              {rows.slice(0, maxRows).map((row, i) => <tr key={i}>{columns.map((c) => <td key={c} className="max-w-48 truncate px-3 py-1.5">{cell(row[c])}</td>)}</tr>)}
            </tbody>
          </table>
        </div>
      ) : (
        <Empty>No rows match.</Empty>
      )}
    </ResultCard>
  )
}
