import { defineCatalog } from '@json-render/core'
import { schema } from '@json-render/react/schema'
import { z } from 'zod'

// The show_ui catalog (spec §6.3): layout, content and references to live entities. References carry ids only:
// the client loads titles, statuses and permissions through its own API.

const tone = z.enum(['neutral', 'info', 'success', 'warning', 'danger']).nullish()
const cell = z.union([z.string().max(500), z.number(), z.boolean(), z.null()])
// a figure may come straight from a tool result as a number: 4, not "4"
const figure = (max: number) => z.union([z.string().max(max), z.number()])

export const entityKinds = ['task', 'doc', 'project', 'person', 'mail_thread'] as const

export const components = {
  Stack: {
    props: z.object({
      direction: z.enum(['vertical', 'horizontal']).nullish(),
      gap: z.enum(['sm', 'md', 'lg']).nullish(),
    }),
    slots: ['default'],
    description: 'Lays its children out in a column (default) or a row.',
  },
  Card: {
    props: z.object({ title: z.string().max(120).nullish(), description: z.string().max(300).nullish() }),
    slots: ['default'],
    description: 'A bordered group with an optional title. Use one Card as the root of most views.',
  },
  Section: {
    props: z.object({ title: z.string().max(120) }),
    slots: ['default'],
    description: 'A titled part of a Card.',
  },
  Separator: { props: z.object({}), description: 'A thin line between parts.' },
  Text: {
    props: z.object({ content: z.string().max(2000), muted: z.boolean().nullish() }),
    description: 'One paragraph of plain text.',
  },
  Markdown: {
    props: z.object({ content: z.string().max(8000) }),
    description: 'Formatted text: emphasis, lists, links and code.',
  },
  Badge: { props: z.object({ label: z.string().max(40), tone }), description: 'A short label, such as a state.' },
  KeyValue: {
    props: z.object({
      items: z.array(z.object({ label: z.string().max(80), value: figure(300) })).min(1).max(30),
    }),
    description: 'Label and value pairs, such as the fields of a record.',
  },
  Stat: {
    props: z.object({
      label: z.string().max(80),
      value: figure(40),
      change: z.string().max(40).nullish(),
      tone,
    }),
    description: 'One figure with its label, such as "Open tasks: 12". The value comes from tool output.',
  },
  Progress: {
    props: z.object({ label: z.string().max(80).nullish(), value: z.number().min(0).max(100) }),
    description: 'A bar from 0 to 100 percent.',
  },
  Table: {
    props: z.object({
      columns: z.array(z.object({ key: z.string().max(40), label: z.string().max(80) })).min(1).max(12),
      rows: z.array(z.record(z.string(), cell)).max(200),
    }),
    description: 'Rows of values under column headers; at most 200 rows.',
  },
  Chart: {
    props: z.object({
      kind: z.enum(['bar', 'line', 'area', 'donut']),
      title: z.string().max(120).nullish(),
      x: z.string().max(40),
      series: z.array(z.strictObject({ key: z.string().max(40), label: z.string().max(80) })).min(1).max(6),
      rows: z.array(z.record(z.string(), z.union([z.string().max(200), z.number(), z.null()]))).min(1).max(200),
    }),
    description:
      'A bar, line, area or donut chart of rows, at most 200. x names the row field along the axis (for a donut, ' +
      'the slice names); each series names a numeric field and its label (a donut shows the first). Colors come ' +
      'from the theme. Every number comes from a tool result, such as the groups of aggregate_tasks.',
  },
  List: {
    props: z.object({ ordered: z.boolean().nullish() }),
    slots: ['default'],
    description: 'A bulleted (or numbered) list of its children.',
  },
  Button: {
    props: z.object({ label: z.string().max(40), variant: z.enum(['primary', 'secondary']).nullish() }),
    description: 'A button. Bind its press event to open or reply; it never changes data by itself.',
  },
  TaskRef: {
    props: z.object({ taskId: z.string() }),
    description: 'A task, shown live with its identifier, title and status. Pressing it opens the task.',
  },
  DocRef: { props: z.object({ docId: z.string() }), description: 'A doc, shown live. Pressing it opens the doc.' },
  PersonRef: {
    props: z.object({ userId: z.string() }),
    description: 'A workspace member, shown with avatar and name.',
  },
  ProjectRef: {
    props: z.object({ projectId: z.string() }),
    description: 'A project, shown with its icon and name.',
  },
  MailThreadRef: {
    props: z.object({ threadId: z.string() }),
    description: 'A mail thread, shown with its subject and sender.',
  },
}

export const actions = {
  open: {
    params: z.object({ kind: z.enum(entityKinds), id: z.string() }),
    description: 'Navigate to an entity.',
  },
  reply: {
    params: z.object({ text: z.string().max(500), data: z.record(z.string(), z.unknown()).nullish() }),
    description: 'Send a message back to the assistant, such as the items the user picked. It never writes by itself.',
  },
}

export const catalog = defineCatalog(schema, { components, actions })

export type Catalog = typeof catalog

// The subset of the json-render spec that show_ui accepts, element by element: a static tree with no state,
// repeat, visibility or expressions, since a view only shows what tools returned. The server validates against
// the JSON Schema of this (catalog.schema.json) and also checks that root and children name elements.
type ComponentName = keyof typeof components
type ActionName = keyof typeof actions

const binding = z.discriminatedUnion(
  'action',
  (Object.keys(actions) as ActionName[]).map((name) =>
    z.strictObject({ action: z.literal(name), params: actions[name].params }),
  ) as unknown as [z.ZodObject, ...z.ZodObject[]],
)

export const maxElements = 200

export const elementSchema = z.discriminatedUnion(
  'type',
  (Object.keys(components) as ComponentName[]).map((name) => {
    const def = components[name]
    const takesChildren = 'slots' in def
    return z.strictObject({
      type: z.literal(name),
      props: def.props,
      children: z.array(z.string()).max(takesChildren ? maxElements : 0).optional(),
      on: z.strictObject({ press: binding }).optional(),
    })
  }) as unknown as [z.ZodObject, ...z.ZodObject[]],
)

export const specSchema = z.strictObject({
  root: z.string().min(1),
  elements: z.record(z.string(), elementSchema),
})

export type Spec = z.infer<typeof specSchema>

// validateSpec is null for a spec show_ui accepts, else the first problem. assistant/catalog.Validate mirrors it.
export function validateSpec(spec: unknown): string | null {
  const parsed = specSchema.safeParse(spec)
  if (!parsed.success) {
    const issue = parsed.error.issues[0]
    return `${issue?.path.join('.') || 'spec'}: ${issue?.message ?? 'invalid'}`
  }
  const { root, elements } = parsed.data
  const keys = Object.keys(elements)
  if (keys.length > maxElements) return `spec: at most ${maxElements} elements`
  if (!(root in elements)) return `root: no element ${root}`
  for (const key of keys) {
    const children = (elements[key] as { children?: string[] } | undefined)?.children ?? []
    for (const child of children) {
      if (!(child in elements)) return `elements.${key}.children: no element ${child}`
    }
  }
  return null
}

// promptRules is the part of the system prompt that explains show_ui; generate.ts adds the component list.
export const promptRules = `show_ui shows a view in the conversation: a json-render spec, { "root": key, "elements": { key: element } }.
An element is { "type": component, "props": {...}, "children": [keys], "on": { "press": { "action": ..., "params": {...} } } }.
- Only the components and actions below. No state, repeat, visible, watch or $ expressions.
- Every id, name, date and number in a view comes from tool output in this conversation; never invent data.
- Chart numbers come from aggregate_tasks, query_database or another tool result; never count or estimate them yourself.
- Use the Ref components for tasks, docs, people, projects and mail threads: they show live data by id.
- Buttons and Refs only open an entity or reply with a message; a view never changes data. Use tools for changes.
- Keep views small: one Card as root, at most ${maxElements} elements. Prefer plain text when a view adds nothing.`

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

// Each entity reference's kind and the prop that holds its id.
const refTargets: Record<string, { kind: (typeof entityKinds)[number]; prop: string }> = {
  TaskRef: { kind: 'task', prop: 'taskId' },
  DocRef: { kind: 'doc', prop: 'docId' },
  PersonRef: { kind: 'person', prop: 'userId' },
  ProjectRef: { kind: 'project', prop: 'projectId' },
  MailThreadRef: { kind: 'mail_thread', prop: 'threadId' },
}

/**
 * The spec with an `open` press on each entity reference that has no press of its own, so a renderer that cannot ask
 * whether a press is bound (React Native) runs every press through the view's handlers.
 */
export function withDefaultOpen(spec: unknown): unknown {
  if (!spec || typeof spec !== 'object') return spec
  const { elements } = spec as { elements?: unknown }
  if (!elements || typeof elements !== 'object') return spec
  const opened = Object.fromEntries(
    Object.entries(elements as Record<string, unknown>).map(([key, element]) => {
      const item = element as { type?: unknown; props?: Record<string, unknown>; on?: { press?: unknown } } | null
      const target = typeof item?.type === 'string' ? refTargets[item.type] : undefined
      const id = target ? item?.props?.[target.prop] : undefined
      if (!target || typeof id !== 'string' || item?.on?.press) return [key, element]
      return [key, { ...item, on: { ...item?.on, press: { action: 'open', params: { kind: target.kind, id } } } }]
    }),
  )
  return { ...spec, elements: opened }
}
