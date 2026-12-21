import { databaseTable } from '@orbit/assistant'
import { Empty, ResultCard, itemsOf, type RendererProps } from './shared'

const maxRows = 50

/** Rows of a database view, as a table of their title and first properties. */
export function DatabaseRows({ output }: RendererProps) {
  const rows = itemsOf(output)
  const { columns, rows: cells } = databaseTable(rows)
  return (
    <ResultCard title={rows.length === 1 ? '1 row' : `${rows.length} rows`}>
      {rows.length ? (
        <div className="max-h-80 overflow-auto">
          <table className="w-full text-left text-xs">
            <thead className="sticky top-0 bg-card text-muted-foreground"><tr>{columns.map((c) => <th key={c} className="px-3 py-1.5 font-medium whitespace-nowrap">{c}</th>)}</tr></thead>
            <tbody className="divide-y divide-border">
              {cells.slice(0, maxRows).map((row, i) => <tr key={i}>{row.map((value, c) => <td key={columns[c]} className="max-w-48 truncate px-3 py-1.5">{value}</td>)}</tr>)}
            </tbody>
          </table>
        </div>
      ) : (
        <Empty>No rows match.</Empty>
      )}
    </ResultCard>
  )
}
