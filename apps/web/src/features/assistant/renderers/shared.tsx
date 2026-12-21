import { useState, type ReactNode } from 'react'
import { cn } from 'cn'

/** A write the server can take back: whether it was, and the call that does it (it throws with the reason). */
export type UndoState = { undone: boolean; run: () => Promise<void> }

/** What a renderer gets: the tool's name, input and output, as the message keeps them, and Undo for a write. */
export type RendererProps = { name: string; input: unknown; output: unknown; undo?: UndoState }

export type Row = Record<string, unknown>

export const asRecord = (value: unknown): Row => (value && typeof value === 'object' && !Array.isArray(value) ? (value as Row) : {})
export const asRows = (value: unknown): Row[] => (Array.isArray(value) ? value.filter((v): v is Row => !!v && typeof v === 'object') : [])
/** The rows of a list result: `{items}`, or the array itself. */
export const itemsOf = (output: unknown): Row[] => (Array.isArray(output) ? asRows(output) : asRows(asRecord(output).items))
export const text = (value: unknown): string => (typeof value === 'string' ? value : typeof value === 'number' ? String(value) : '')

/** A bordered block for a tool's result. Cards enter once, when they arrive (see `assistant.css`). */
export function ResultCard({ title, children, className }: { title?: ReactNode; children: ReactNode; className?: string }) {
  return (
    <section data-assistant-card className={cn('min-w-0 overflow-hidden rounded-lg border border-border bg-card text-[13px]', className)}>
      {title ? <header className="border-b border-border px-3 py-2 text-xs font-medium text-muted-foreground">{title}</header> : null}
      {children}
    </section>
  )
}

/** The first `limit` rows, and a button for the rest. */
export function Capped<T>({ items, limit = 6, render }: { items: T[]; limit?: number; render: (item: T, index: number) => ReactNode }) {
  const [all, setAll] = useState(false)
  const shown = all ? items : items.slice(0, limit)
  return (
    <>
      <ul className="divide-y divide-border">{shown.map((item, index) => <li key={index} className="min-w-0">{render(item, index)}</li>)}</ul>
      {items.length > limit && !all ? (
        <button
          type="button"
          className="w-full border-t border-border px-3 py-1.5 text-left text-xs text-muted-foreground outline-none hover:text-foreground focus-visible:text-foreground"
          onClick={() => setAll(true)}
        >
          Show {items.length - limit} more
        </button>
      ) : null}
    </>
  )
}

export const rowClass = 'flex min-w-0 items-center gap-2 px-3 py-1.5'

export function Empty({ children }: { children: ReactNode }) {
  return <p className="px-3 py-2 text-muted-foreground">{children}</p>
}
