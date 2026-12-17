import { useMemo, type ReactNode } from 'react'
import { useNavigate } from 'react-router'
import { defineRegistry, JSONUIProvider, Renderer } from '@json-render/react'
import type { Spec as RenderSpec } from '@json-render/core'
import { actions, catalog, validateSpec, type Spec } from '@orbit/assistant'
import { cn } from 'cn'
import { Button } from '@/components/ui/button'
import { mailThreadPath } from '@/features/mail/mailLib'
import { renderMarkdownBlocks } from '@/lib/markdown'
import { taskPath } from '@/lib/taskLinks'
import { DocRef, MailThreadRef, PersonRef, ProjectRef, TaskRef } from './refs'

const toneClass: Record<string, string> = {
  neutral: 'bg-muted text-foreground',
  info: 'bg-primary/10 text-primary',
  success: 'bg-emerald-500/12 text-emerald-700 dark:text-emerald-400',
  warning: 'bg-amber-500/15 text-amber-700 dark:text-amber-400',
  danger: 'bg-destructive/10 text-destructive',
}
const gapClass = { sm: 'gap-1.5', md: 'gap-3', lg: 'gap-5' } as const

/** A Ref that opens its entity on press: a pressable wrapper, so the live name stays a plain line. */
function Pressable({ onPress, children }: { onPress: () => void; children: ReactNode }) {
  return (
    <button type="button" className="flex min-w-0 text-left outline-none focus-visible:underline [&_a]:pointer-events-none" onClick={onPress}>
      {children}
    </button>
  )
}

// The catalog's components over Orbit's own. Actions run through the handlers of each view (see ShowUI), so the
// registry's own actions do nothing.
const { registry } = defineRegistry(catalog, {
  components: {
    Stack: ({ props, children }) => (
      <div className={cn('flex min-w-0', props.direction === 'horizontal' ? 'flex-row flex-wrap items-center' : 'flex-col', gapClass[props.gap ?? 'md'])}>{children}</div>
    ),
    Card: ({ props, children }) => (
      <section data-assistant-card className="min-w-0 rounded-lg border border-border bg-card p-3 text-[13px]">
        {props.title ? <h3 className="font-medium text-foreground">{props.title}</h3> : null}
        {props.description ? <p className="mt-0.5 text-xs text-muted-foreground">{props.description}</p> : null}
        <div className={cn('flex min-w-0 flex-col gap-3', (props.title || props.description) && 'mt-3')}>{children}</div>
      </section>
    ),
    Section: ({ props, children }) => (
      <div className="flex min-w-0 flex-col gap-2">
        <h4 className="text-xs font-medium text-muted-foreground">{props.title}</h4>
        {children}
      </div>
    ),
    Separator: () => <hr className="border-border" />,
    Text: ({ props }) => <p className={cn('whitespace-pre-line', props.muted && 'text-muted-foreground')}>{props.content}</p>,
    Markdown: ({ props }) => <div className="min-w-0 [&_p]:my-1">{renderMarkdownBlocks(props.content, 'show-ui')}</div>,
    Badge: ({ props }) => <span className={cn('inline-flex h-5 w-fit items-center rounded-full px-2 text-xs font-medium', toneClass[props.tone ?? 'neutral'])}>{props.label}</span>,
    KeyValue: ({ props }) => (
      <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1.5 text-xs">
        {props.items.map((item, i) => (
          <div key={i} className="contents">
            <dt className="text-muted-foreground">{item.label}</dt>
            <dd className="min-w-0 break-words">{item.value}</dd>
          </div>
        ))}
      </dl>
    ),
    Stat: ({ props }) => (
      <div className="min-w-0">
        <div className="text-xs text-muted-foreground">{props.label}</div>
        <div className="text-xl font-semibold tabular-nums">{props.value}</div>
        {props.change ? <div className={cn('text-xs', props.tone === 'danger' ? 'text-destructive' : props.tone === 'success' ? 'text-emerald-600 dark:text-emerald-400' : 'text-muted-foreground')}>{props.change}</div> : null}
      </div>
    ),
    Progress: ({ props }) => (
      <div className="min-w-0">
        {props.label ? <div className="mb-1 flex justify-between text-xs"><span className="text-muted-foreground">{props.label}</span><span className="tabular-nums">{Math.round(props.value)}%</span></div> : null}
        <div className="h-1.5 overflow-hidden rounded-full bg-muted" role="progressbar" aria-valuenow={props.value} aria-valuemin={0} aria-valuemax={100} aria-label={props.label ?? undefined}>
          <div className="h-full rounded-full bg-primary" style={{ width: `${Math.max(0, Math.min(100, props.value))}%` }} />
        </div>
      </div>
    ),
    Table: ({ props }) => (
      <div className="max-h-80 min-w-0 overflow-auto">
        <table className="w-full text-left text-xs">
          <thead className="text-muted-foreground"><tr>{props.columns.map((c) => <th key={c.key} className="py-1 pr-3 font-medium whitespace-nowrap">{c.label}</th>)}</tr></thead>
          <tbody className="divide-y divide-border">
            {props.rows.map((row, i) => <tr key={i}>{props.columns.map((c) => <td key={c.key} className="py-1 pr-3">{row[c.key] === null || row[c.key] === undefined ? '' : String(row[c.key])}</td>)}</tr>)}
          </tbody>
        </table>
      </div>
    ),
    List: ({ props, children }) => (props.ordered ? <ol className="ml-4 list-decimal space-y-1">{children}</ol> : <ul className="ml-4 list-disc space-y-1">{children}</ul>),
    Button: ({ props, emit }) => (
      <Button size="sm" variant={props.variant === 'primary' ? 'default' : 'outline'} className="w-fit" onClick={() => emit('press')}>
        {props.label}
      </Button>
    ),
    TaskRef: ({ props, emit, on }) => (on('press').bound ? <Pressable onPress={() => emit('press')}><TaskRef id={props.taskId} /></Pressable> : <TaskRef id={props.taskId} />),
    DocRef: ({ props, emit, on }) => (on('press').bound ? <Pressable onPress={() => emit('press')}><DocRef id={props.docId} /></Pressable> : <DocRef id={props.docId} />),
    PersonRef: ({ props, emit, on }) => (on('press').bound ? <Pressable onPress={() => emit('press')}><PersonRef id={props.userId} /></Pressable> : <PersonRef id={props.userId} />),
    ProjectRef: ({ props, emit, on }) => (on('press').bound ? <Pressable onPress={() => emit('press')}><ProjectRef id={props.projectId} /></Pressable> : <ProjectRef id={props.projectId} />),
    MailThreadRef: ({ props, emit, on }) => (on('press').bound ? <Pressable onPress={() => emit('press')}><MailThreadRef id={props.threadId} /></Pressable> : <MailThreadRef id={props.threadId} />),
  },
  actions: { open: async () => {}, reply: async () => {} },
})

/** Where the `open` action goes for each kind. */
export function entityPath(kind: string, id: string): string | null {
  switch (kind) {
    case 'task':
      return taskPath({ id })
    case 'doc':
      return `/docs/${encodeURIComponent(id)}`
    case 'mail_thread':
      return mailThreadPath({ kind: 'folder', folder: 'inbox' }, id)
    case 'project':
      return `/tasks?project=${encodeURIComponent(id)}`
    default:
      return null
  }
}

/** The spec without press bindings to actions outside the catalog, so one bad binding does not cost the view. */
export function dropUnknownActions(spec: unknown): unknown {
  if (!spec || typeof spec !== 'object') return spec
  const { elements } = spec as { elements?: unknown }
  if (!elements || typeof elements !== 'object') return spec
  const kept = Object.fromEntries(
    Object.entries(elements as Record<string, unknown>).map(([key, element]) => {
      const action = (element as { on?: { press?: { action?: unknown } } } | null)?.on?.press?.action
      if (typeof action !== 'string' || action in actions) return [key, element]
      const { on: _dropped, ...rest } = element as Record<string, unknown>
      return [key, rest]
    }),
  )
  return { ...spec, elements: kept }
}

/**
 * A show_ui view. The spec was checked by the server; it is checked again here, so a view saved before a catalog
 * change shows a note instead of breaking the message. `open` navigates; `reply` sends a message back.
 */
export function ShowUI({ spec, onReply }: { spec: unknown; onReply: (text: string, data?: Record<string, unknown> | null) => void }) {
  const navigate = useNavigate()
  const view = useMemo(() => dropUnknownActions(spec), [spec])
  const problem = useMemo(() => validateSpec(view), [view])
  const handlers = useMemo(
    () => ({
      open: (params: Record<string, unknown>) => {
        const path = entityPath(String(params.kind ?? ''), String(params.id ?? ''))
        if (path) navigate(path)
      },
      reply: (params: Record<string, unknown>) => {
        if (typeof params.text === 'string' && params.text) onReply(params.text, (params.data as Record<string, unknown> | null) ?? null)
      },
    }),
    [navigate, onReply],
  )
  if (problem) return <p className="text-xs text-muted-foreground">This view can no longer be shown.</p>
  return (
    <div className="min-w-0 text-[13px]">
      <JSONUIProvider registry={registry} handlers={handlers}>
        <Renderer spec={view as Spec as unknown as RenderSpec} registry={registry} />
      </JSONUIProvider>
    </div>
  )
}
