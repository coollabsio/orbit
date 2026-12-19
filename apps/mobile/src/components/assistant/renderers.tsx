import { actionTitle, doneTitle, priorityNames, runAt } from '@orbit/assistant'
import { router } from 'expo-router'
import { type ComponentType, type ReactNode, useState } from 'react'
import { Pressable, ScrollView, View } from 'react-native'

import { markdownToText } from '../../data/markdown'
import { relativeTime, shortDate } from '../../data/format'
import { useStatuses } from '../../queries'
import { useTheme } from '../../theme'
import { Button, Icon, StatusIcon, Text } from '../../ui'
import { entityHref, LabelRef, openEntity, PersonRef, ProjectRef } from './refs'

/** A write the server can take back: whether it was, and the call that does it (it throws with the reason). */
export type UndoState = { undone: boolean; run: () => Promise<void> }

/** What a renderer gets: the tool's name, input and output, as the message keeps them, and Undo for a write. */
export type RendererProps = { name: string; input: unknown; output: unknown; undo?: UndoState }

type Row = Record<string, unknown>

const asRecord = (value: unknown): Row => (value && typeof value === 'object' && !Array.isArray(value) ? (value as Row) : {})
const asRows = (value: unknown): Row[] => (Array.isArray(value) ? value.filter((v): v is Row => !!v && typeof v === 'object') : [])
/** The rows of a list result: `{items}`, or the array itself. */
const itemsOf = (output: unknown): Row[] => (Array.isArray(output) ? asRows(output) : asRows(asRecord(output).items))
const text = (value: unknown): string => (typeof value === 'string' ? value : typeof value === 'number' ? String(value) : '')
const count = (n: number, one: string, many: string) => (n === 1 ? `1 ${one}` : `${n} ${many}`)

/** A bordered block for a tool's result, as the web's `ResultCard`. */
export function ResultCard({ title, children }: { title?: string; children: ReactNode }) {
  return (
    <View className="min-w-0 overflow-hidden rounded-lg border border-border bg-card">
      {title ? <Text className="border-b border-border px-3 py-2 font-noto-medium text-[12px] text-muted-foreground">{title}</Text> : null}
      {children}
    </View>
  )
}

/** The first `limit` rows, and a row for the rest. */
function Capped<T>({ items, limit = 6, render }: { items: T[]; limit?: number; render: (item: T, index: number) => ReactNode }) {
  const [all, setAll] = useState(false)
  const shown = all ? items : items.slice(0, limit)
  return (
    <>
      {shown.map((item, index) => (
        <View key={index} className={index ? 'border-t border-border' : ''}>
          {render(item, index)}
        </View>
      ))}
      {items.length > limit && !all ? (
        <Pressable accessibilityRole="button" onPress={() => setAll(true)} className="border-t border-border px-3 py-2 active:bg-muted">
          <Text className="text-[12px] text-muted-foreground">{`Show ${items.length - limit} more`}</Text>
        </Pressable>
      ) : null}
    </>
  )
}

function Empty({ children }: { children: string }) {
  return <Text className="px-3 py-2 text-[13px] text-muted-foreground">{children}</Text>
}

function LinkRow({ kind, id, label, children }: { kind: string; id: string; label: string; children: ReactNode }) {
  return (
    <Pressable accessibilityRole="link" accessibilityLabel={label} disabled={!entityHref(kind, id) || !id} onPress={() => openEntity(kind, id)} className="min-h-10 flex-row items-center gap-2 px-3 py-2 active:bg-muted">
      {children}
    </Pressable>
  )
}

function TaskList({ output }: RendererProps) {
  const tasks = itemsOf(output)
  return (
    <ResultCard title={count(tasks.length, 'task', 'tasks')}>
      {tasks.length ? (
        <Capped
          items={tasks}
          render={(task) => (
            <LinkRow kind="task" id={text(task.id)} label={text(task.title)}>
              <Text className="text-[12px] text-muted-foreground">{text(task.identifier)}</Text>
              <Text numberOfLines={1} className="min-w-0 flex-1 text-[13px]">{text(task.title)}</Text>
              {text(task.due_at) ? <Text className="text-[12px] text-muted-foreground">{shortDate(text(task.due_at))}</Text> : null}
            </LinkRow>
          )}
        />
      ) : (
        <Empty>No tasks match.</Empty>
      )}
    </ResultCard>
  )
}

function Field({ label, children }: { label: string; children: ReactNode }) {
  return (
    <View className="flex-row gap-4">
      <Text className="w-20 text-[12px] leading-[19px] text-muted-foreground">{label}</Text>
      <View className="min-w-0 flex-1 flex-row flex-wrap gap-x-3 gap-y-1">{children}</View>
    </View>
  )
}

function TaskCard({ output }: RendererProps) {
  const task = asRecord(output)
  const status = useStatuses().data?.find((item) => item.id === task.status_id)
  const assignees = Array.isArray(task.assignee_ids) ? task.assignee_ids.map(text) : []
  const labels = Array.isArray(task.label_ids) ? task.label_ids.map(text) : []
  return (
    <ResultCard>
      <Pressable accessibilityRole="link" accessibilityLabel={text(task.title)} onPress={() => openEntity('task', text(task.id))} className="px-3 pt-2.5 pb-2 active:bg-muted">
        <Text className="text-[12px] text-muted-foreground">{text(task.identifier)}</Text>
        <Text className="font-noto-medium text-[14px]">{text(task.title)}</Text>
      </Pressable>
      <View className="gap-1.5 border-t border-border px-3 py-2">
        <Field label="Status">
          <View className="flex-row items-center gap-1.5">
            <StatusIcon status={status} size={12} />
            <Text className="text-[13px]">{status?.name ?? '…'}</Text>
          </View>
        </Field>
        {text(task.project_id) ? <Field label="Project"><ProjectRef id={text(task.project_id)} /></Field> : null}
        <Field label="Priority"><Text className="text-[13px]">{priorityNames[text(task.priority)] ?? text(task.priority)}</Text></Field>
        {assignees.length ? <Field label="Assignees">{assignees.map((id) => <PersonRef key={id} id={id} />)}</Field> : null}
        {labels.length ? <Field label="Labels">{labels.map((id) => <LabelRef key={id} id={id} />)}</Field> : null}
        {text(task.due_at) ? <Field label="Due"><Text className="text-[13px]">{shortDate(text(task.due_at))}</Text></Field> : null}
      </View>
    </ResultCard>
  )
}

function DocList({ output }: RendererProps) {
  const docs = itemsOf(output)
  return (
    <ResultCard title={count(docs.length, 'doc', 'docs')}>
      {docs.length ? (
        <Capped
          items={docs}
          render={(doc) => (
            <LinkRow kind="doc" id={text(doc.id)} label={text(doc.title) || 'Untitled doc'}>
              {text(doc.icon) ? <Text className="text-[13px]">{text(doc.icon)}</Text> : null}
              <Text numberOfLines={1} className="min-w-0 flex-1 text-[13px]">{text(doc.title) || 'Untitled doc'}</Text>
              {text(doc.updated_at) ? <Text className="text-[12px] text-muted-foreground">{relativeTime(text(doc.updated_at))}</Text> : null}
            </LinkRow>
          )}
        />
      ) : (
        <Empty>No docs match.</Empty>
      )}
    </ResultCard>
  )
}

const excerptLength = 600

function DocCard({ output }: RendererProps) {
  const doc = asRecord(output)
  const markdown = markdownToText(text(doc.markdown))
  const excerpt = markdown.length > excerptLength ? `${markdown.slice(0, excerptLength).trimEnd()}…` : markdown
  return (
    <ResultCard>
      <LinkRow kind="doc" id={text(doc.id)} label={text(doc.title) || 'Untitled doc'}>
        {text(doc.icon) ? <Text className="text-[14px]">{text(doc.icon)}</Text> : null}
        <Text numberOfLines={1} className="min-w-0 flex-1 font-noto-medium text-[14px]">{text(doc.title) || 'Untitled doc'}</Text>
      </LinkRow>
      {excerpt ? <Text className="border-t border-border px-3 py-2 text-[12px] leading-[18px] text-muted-foreground">{excerpt}</Text> : null}
    </ResultCard>
  )
}

function MemberList({ output }: RendererProps) {
  const members = itemsOf(output)
  return (
    <ResultCard title={count(members.length, 'person', 'people')}>
      {members.length ? <Capped items={members} limit={8} render={(member) => <View className="px-3 py-2"><PersonRef id={text(member.user_id) || text(member.id)} /></View>} /> : <Empty>Nobody matches.</Empty>}
    </ResultCard>
  )
}

/** The first sender: their name, else their address. */
const senderOf = (message: Row): string => {
  const from = asRows(message.from)[0] ?? {}
  return text(from.name) || text(from.address)
}

function MailThreadList({ output }: RendererProps) {
  const threads = itemsOf(output)
  return (
    <ResultCard title={count(threads.length, 'thread', 'threads')}>
      {threads.length ? (
        <Capped
          items={threads}
          render={(thread) => (
            <Pressable accessibilityRole="link" accessibilityLabel={text(thread.subject) || '(no subject)'} onPress={() => openEntity('mail_thread', text(thread.id))} className="gap-0.5 px-3 py-2 active:bg-muted">
              <View className="flex-row items-center gap-2">
                {thread.unread ? <View accessibilityLabel="Unread" className="size-1.5 rounded-full bg-primary" /> : null}
                <Text numberOfLines={1} className="min-w-0 flex-1 font-noto-medium text-[13px]">{senderOf(thread)}</Text>
                {text(thread.last_message_at) ? <Text className="text-[12px] text-muted-foreground">{relativeTime(text(thread.last_message_at))}</Text> : null}
              </View>
              <Text numberOfLines={1} className="text-[13px]">{text(thread.subject) || '(no subject)'}</Text>
              {text(thread.snippet) ? <Text numberOfLines={1} className="text-[12px] text-muted-foreground">{text(thread.snippet)}</Text> : null}
            </Pressable>
          )}
        />
      ) : (
        <Empty>No mail matches.</Empty>
      )}
    </ResultCard>
  )
}

const bodyLength = 400

function MailThread({ output }: RendererProps) {
  const result = asRecord(output)
  const thread = asRecord(result.thread)
  const messages = asRows(result.messages)
  return (
    <ResultCard>
      <LinkRow kind="mail_thread" id={text(thread.id)} label={text(thread.subject) || '(no subject)'}>
        <Text numberOfLines={1} className="min-w-0 flex-1 font-noto-medium text-[14px]">{text(thread.subject) || '(no subject)'}</Text>
      </LinkRow>
      <View className="border-t border-border">
        <Capped
          items={messages}
          limit={3}
          render={(message) => {
            const body = text(message.body_text)
            return (
              <View className="gap-1 px-3 py-2">
                <View className="flex-row items-center gap-2">
                  <Text numberOfLines={1} className="min-w-0 flex-1 font-noto-medium text-[12px]">{senderOf(message)}</Text>
                  {text(message.received_at) ? <Text className="text-[12px] text-muted-foreground">{relativeTime(text(message.received_at))}</Text> : null}
                </View>
                <Text numberOfLines={4} className="text-[12px] leading-[18px] text-muted-foreground">{body.length > bodyLength ? `${body.slice(0, bodyLength)}…` : body}</Text>
              </View>
            )
          }}
        />
      </View>
    </ResultCard>
  )
}

function Comment({ comment }: { comment: Row }) {
  const author = text(comment.author_id) || text(asRecord(comment.author).id)
  return (
    <View className="gap-1 px-3 py-2">
      <View className="flex-row items-center gap-2">
        {author ? <PersonRef id={author} /> : null}
        {text(comment.created_at) ? <Text className="ml-auto text-[12px] text-muted-foreground">{relativeTime(text(comment.created_at))}</Text> : null}
      </View>
      <Text className="text-[13px] leading-[19px]">{markdownToText(text(comment.body))}</Text>
    </View>
  )
}

/** One comment, or a task's comments. */
function CommentCard({ output }: RendererProps) {
  const many = itemsOf(output)
  if (many.length) return <ResultCard title={`${many.length} comments`}><Capped items={many} limit={4} render={(c) => <Comment comment={c} />} /></ResultCard>
  return <ResultCard><Comment comment={asRecord(output)} /></ResultCard>
}

const maxColumns = 6
const maxRows = 50
const cell = (value: unknown) => (value === null || value === undefined ? '' : typeof value === 'object' ? JSON.stringify(value) : String(value))

/** Rows of a database view, as a table of their first columns that scrolls sideways. */
function DatabaseRows({ output }: RendererProps) {
  const rows = itemsOf(output)
  const columns = [...new Set(rows.flatMap((row) => Object.keys(row)))].filter((key) => key !== 'id').slice(0, maxColumns)
  return (
    <ResultCard title={count(rows.length, 'row', 'rows')}>
      {rows.length ? (
        <ScrollView horizontal>
          <View>
            <View className="flex-row">
              {columns.map((column) => <Text key={column} numberOfLines={1} className="w-32 px-3 py-1.5 font-noto-medium text-[12px] text-muted-foreground">{column}</Text>)}
            </View>
            {rows.slice(0, maxRows).map((row, i) => (
              <View key={i} className="flex-row border-t border-border">
                {columns.map((column) => <Text key={column} numberOfLines={1} className="w-32 px-3 py-1.5 text-[12px]">{cell(row[column])}</Text>)}
              </View>
            ))}
          </View>
        </ScrollView>
      ) : (
        <Empty>No rows match.</Empty>
      )}
    </ResultCard>
  )
}

/** Undo for a write: the button, then "Undone"; a refusal says why and keeps the button. */
function UndoControl({ undo }: { undo: UndoState }) {
  const [state, setState] = useState<'idle' | 'busy' | 'done'>(undo.undone ? 'done' : 'idle')
  const [error, setError] = useState<string | null>(null)
  if (state === 'done' || undo.undone) return <Text className="ml-auto text-[12px] text-muted-foreground">Undone</Text>
  const run = async () => {
    setState('busy')
    setError(null)
    try {
      await undo.run()
      setState('done')
    } catch (err) {
      setError(err instanceof Error && err.message ? err.message : 'Could not undo. Try again.')
      setState('idle')
    }
  }
  return (
    <>
      <View className="ml-auto">
        <Button label="Undo" size="sm" variant="ghost" disabled={state === 'busy'} onPress={() => void run()} />
      </View>
      {error ? (
        <Text accessibilityRole="alert" className="w-full text-[12px] text-destructive">
          {error}
        </Text>
      ) : null}
    </>
  )
}

/** One line for a write that ran: what was done, the thing it changed, and Undo when the server can take it back. */
function ChangeReceipt({ name, output, undo }: RendererProps) {
  const { colors } = useTheme()
  const record = asRecord(output)
  const id = text(record.id)
  const kind = text(record.identifier) ? 'task' : name.endsWith('_doc') || name.endsWith('_page') ? 'doc' : null
  const label = kind === 'task' ? `${text(record.identifier)} ${text(record.title)}`.trim() : text(record.title) || 'Untitled doc'
  return (
    <View className="min-w-0 flex-row flex-wrap items-center gap-2 rounded-lg border border-border bg-card px-3 py-2">
      <Icon name="checkCircle" size={16} color={colors.primary} />
      <Text className="text-[13px]">{doneTitle(name)}</Text>
      {kind && id ? (
        <Pressable accessibilityRole="link" accessibilityLabel={label} onPress={() => openEntity(kind, id)} className="min-w-0 shrink active:opacity-60">
          <Text numberOfLines={1} className="text-[13px] text-muted-foreground">{label}</Text>
        </Pressable>
      ) : null}
      {undo ? <UndoControl undo={undo} /> : null}
    </View>
  )
}

/** A memory the assistant saved, changed or forgot: the fact itself, Undo, and the screen where the member manages memories. */
function MemoryReceipt({ name, output, undo }: RendererProps) {
  const { colors } = useTheme()
  const content = text(asRecord(output).content)
  return (
    <View className="min-w-0 flex-row flex-wrap items-center gap-2 rounded-lg border border-border bg-card px-3 py-2">
      <Icon name="magicStar" size={16} color={colors.primary} />
      <Text className="text-[13px]">{doneTitle(name)}</Text>
      <Pressable accessibilityRole="link" onPress={() => router.push('/settings/assistant')} className="active:opacity-60">
        <Text className="text-[12px] text-muted-foreground">Manage memories</Text>
      </Pressable>
      {undo ? <UndoControl undo={undo} /> : null}
      {content ? <Text className={`w-full text-[13px] text-muted-foreground ${name === 'forget' ? 'line-through' : ''}`}>{content}</Text> : null}
    </View>
  )
}

/** An automation the assistant made or changed: its name, when it runs in words, its next run, and the screen where the
 *  member manages automations. */
function AutomationReceipt({ name, output }: RendererProps) {
  const { colors } = useTheme()
  const automation = asRecord(output)
  const next = typeof automation.next_run_at === 'number' ? automation.next_run_at : null
  const zone = text(automation.timezone) || 'UTC'
  return (
    <View className="min-w-0 flex-row flex-wrap items-center gap-2 rounded-lg border border-border bg-card px-3 py-2">
      <Icon name="timer" size={16} color={colors.primary} />
      <Text className="text-[13px]">{doneTitle(name)}</Text>
      <Pressable accessibilityRole="link" onPress={() => router.push('/settings/assistant')} className="active:opacity-60">
        <Text className="text-[12px] text-muted-foreground">Manage automations</Text>
      </Pressable>
      <View className="w-full gap-0.5">
        <Text className="font-noto-medium text-[13px]">{text(automation.name)}</Text>
        <Text className="text-[13px] text-muted-foreground">{text(automation.schedule_text)}</Text>
        <Text className="text-[12px] text-muted-foreground/70">{automation.enabled === false || next === null ? 'Paused' : `Next run ${runAt(next, zone)}`}</Text>
      </View>
    </View>
  )
}

/** A call with no view of its own: one line that opens to its input and output. */
export function ToolChip({ name, state, input, output, errorText }: { name: string; state: string; input: unknown; output?: unknown; errorText?: string }) {
  const { colors } = useTheme()
  const [open, setOpen] = useState(false)
  const label =
    state === 'output-available' ? doneTitle(name) : state === 'output-error' ? `Could not ${actionTitle(name).toLowerCase()}` : state === 'output-denied' ? `Denied: ${actionTitle(name).toLowerCase()}` : `${actionTitle(name)}…`
  return (
    <View className="min-w-0">
      <Pressable accessibilityRole="button" accessibilityState={{ expanded: open }} onPress={() => setOpen((o) => !o)} className="min-h-8 flex-row items-center gap-1 active:opacity-60">
        <View style={{ transform: [{ rotate: open ? '90deg' : '0deg' }] }}>
          <Icon name="arrowRight2" size={12} color={colors.mutedForeground} />
        </View>
        <Text numberOfLines={1} className={`text-[12px] ${state === 'output-error' ? 'text-destructive' : 'text-muted-foreground'}`}>{label}</Text>
      </Pressable>
      {open ? (
        <ScrollView className="mt-1 max-h-60 rounded-md bg-muted/60 p-2">
          <Text selectable className="font-mono text-[11px] leading-[16px]">
            {JSON.stringify({ input, ...(output !== undefined ? { output } : {}), ...(errorText ? { error: errorText } : {}) }, null, 2)}
          </Text>
        </ScrollView>
      ) : null}
    </View>
  )
}

/** The views a tool's metadata can name (`renders`). Any other name shows only in the trace. */
export const renderers: Record<string, ComponentType<RendererProps>> = {
  AutomationReceipt,
  ChangeReceipt,
  CommentCard,
  DatabaseRows,
  DocCard,
  DocList,
  MailThread,
  MailThreadList,
  MemberList,
  MemoryReceipt,
  TaskCard,
  TaskList,
}
