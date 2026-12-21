// Helpers that read the parts of an assistant message. The web and the mobile
// panels share them, so both tell a run the same way.
import type { UIMessage } from 'ai'
import { scheduleWords } from './automations'

type Part = UIMessage['parts'][number]

export type RunStatus =
  | 'running'
  | 'awaiting_approval'
  | 'awaiting_input'
  | 'done'
  | 'failed'
  | 'interrupted'
  | 'cancelled'

// How the server runs a tool: at once, at once with a receipt, after an
// approval, or in the client (ask_user).
export type ToolDecision = 'run' | 'receipt' | 'park' | 'client'

export type ToolInfo = { name: string; renders: string; decision: ToolDecision }

type ToolPart = Part & { toolCallId: string; state: string; input?: unknown; output?: unknown }

export const askUserTool = 'ask_user'
export const showUITool = 'show_ui'

export function toolName(part: Part): string | null {
  if (part.type === 'dynamic-tool') return part.toolName
  if (part.type.startsWith('tool-')) return part.type.slice(5)
  return null
}

export function isToolPart(part: Part): part is ToolPart {
  return toolName(part) !== null
}

// The tool's name, the component that shows its output and the way the server
// runs it. The server puts the last two on the part; a part saved before it
// did falls back to the plain chip.
export function toolInfo(part: Part): ToolInfo | null {
  const name = toolName(part)
  if (name === null) return null
  const meta = ((part as { toolMetadata?: Record<string, unknown> }).toolMetadata ?? {}) as Record<string, unknown>
  const renders = typeof meta.renders === 'string' ? meta.renders : ''
  const decision = (['run', 'receipt', 'park', 'client'] as const).find((d) => d === meta.decision) ?? 'run'
  return { name, renders, decision }
}

/**
 * The spec of a show_ui call to draw, or null: none while its input streams in, and none when the call failed (the
 * model sent a spec that does not parse or validate): the trace says "Could not show a view" instead.
 */
export function viewSpec(part: Part): unknown {
  const state = (part as { state?: string }).state
  if (state === 'input-streaming' || state === 'output-error') return null
  const input = (part as { input?: unknown }).input
  return input !== null && typeof input === 'object' ? ((input as { spec?: unknown }).spec ?? null) : null
}

function runMark(message: UIMessage): { status?: unknown; error?: unknown; started?: unknown } | null {
  for (let i = message.parts.length - 1; i >= 0; i--) {
    const part = message.parts[i]
    if (part.type === 'data-run') return (part.data ?? {}) as { status?: unknown; error?: unknown; started?: unknown }
  }
  return null
}

/** When the run that wrote this message started (milliseconds), from its data-run part; null on an older message. */
export function runStarted(message: UIMessage): number | null {
  const started = runMark(message)?.started
  return typeof started === 'number' && started > 0 ? started : null
}

/** The run that wrote this message: the id of its data-run part. */
export function runIdOf(message: UIMessage): string | null {
  for (let i = message.parts.length - 1; i >= 0; i--) {
    const part = message.parts[i] as { type: string; id?: unknown }
    if (part.type === 'data-run' && typeof part.id === 'string') return part.id
  }
  return null
}

/** What a write's receipt says: whether it can be undone, and whether it was. */
export type Receipt = { undo: boolean; undone: boolean }

/** The receipt of a call in this message, or null when the call has none. */
export function receiptOf(message: UIMessage, toolCallId: string): Receipt | null {
  for (const part of message.parts) {
    if (part.type !== 'data-receipt') continue
    const data = (part as { data?: Record<string, unknown> }).data ?? {}
    if (data.toolCallId === toolCallId) return { undo: data.undo === true, undone: data.undone === true }
  }
  return null
}

// The status of the run that wrote this message, from its last data-run part.
export function runStatus(message: UIMessage): RunStatus | null {
  const status = runMark(message)?.status
  return typeof status === 'string' ? (status as RunStatus) : null
}

const ended: ReadonlySet<string> = new Set(['done', 'failed', 'interrupted', 'cancelled'])

/** Whether the run that wrote this message has ended: its unanswered forms and approvals can no longer be answered. */
export function runEnded(message: UIMessage): boolean {
  const status = runStatus(message)
  return status !== null && ended.has(status)
}

// Why the run that wrote this message failed, was interrupted or was stopped by
// the server ("Approval expired"), as the server saved it with the message.
export function runError(message: UIMessage): string | null {
  const error = runMark(message)?.error
  return typeof error === 'string' && error !== '' ? error : null
}

const pastTense: Record<string, string> = {
  list: 'Searched',
  search: 'Searched',
  find: 'Searched',
  query: 'Searched',
  get: 'Read',
  read: 'Read',
  send: 'Sent',
  set: 'Set',
  reply: 'Replied',
  add: 'Added',
  edit: 'Edited',
}
// Nouns that take no article and no plural.
const massNouns = new Set(['mail', 'data', 'memory', 'database'])
const searchVerbs = new Set(['list', 'search', 'find', 'query'])

function split(name: string): { verb: string; noun: string } {
  const at = name.indexOf('_')
  if (at < 0) return { verb: name, noun: '' }
  return { verb: name.slice(0, at), noun: name.slice(at + 1).replaceAll('_', ' ') }
}

function past(verb: string): string {
  const known = pastTense[verb]
  if (known) return known
  const word = verb.endsWith('e') ? `${verb}d` : `${verb}ed`
  return word.charAt(0).toUpperCase() + word.slice(1)
}

// Nouns that name the person: get_me → "Read your account".
const personal: Record<string, string> = { me: 'your account' }

function nounPhrase(noun: string, count: number): string {
  if (!noun) return ''
  if (personal[noun]) return personal[noun]
  const last = noun.split(' ').at(-1) ?? noun
  // there is one trash: list_task_trash → "Searched the task trash"
  if (last === 'trash') return `the ${noun}`
  if (massNouns.has(last) || noun.endsWith('s')) return noun
  if (count > 1) return `${count} ${noun}s`
  return `${/^[aeiou]/.test(noun) ? 'an' : 'a'} ${noun}`
}

function phrase(verb: string, noun: string, count: number): string {
  return [verb, nounPhrase(noun, count)].filter(Boolean).join(' ')
}

// What an approval asks for, in words: delete_task → "Delete a task".
export function actionTitle(name: string): string {
  const { verb, noun } = split(name)
  const text = phrase(verb, noun, 1)
  return text.charAt(0).toUpperCase() + text.slice(1)
}

const special: Record<string, string> = {
  find_tools: 'Loaded tools',
  [showUITool]: 'Showed a view',
  remember: 'Saved to memory',
  forget: 'Removed from memory',
}

// What a call of a special tool that failed says in the trace: show_ui → "Could not show a view".
const failed: Record<string, string> = {
  find_tools: 'Could not load tools',
  [showUITool]: 'Could not show a view',
  remember: 'Could not save to memory',
  forget: 'Could not remove from memory',
}

// What a call did, for a receipt: update_task → "Updated a task".
export function doneTitle(name: string): string {
  if (special[name]) return special[name]
  const { verb, noun } = split(name)
  return phrase(past(verb), noun, 1)
}

/** How a call ended, for its line in the work: done, failed or denied. */
export type StepEnd = 'ok' | 'error' | 'denied'

/** What `count` calls of one tool that ended the same way did: "Updated 3 tasks", "Could not create a doc". */
export function stepTitle(name: string, outcome: StepEnd, count = 1): string {
  const { verb, noun } = split(name)
  if (outcome === 'error') return failed[name] ?? `Could not ${phrase(verb, noun, 1)}`
  if (outcome === 'denied') return `Denied: ${phrase(verb, noun, 1)}`
  if (special[name]) return special[name]
  return phrase(past(verb), noun, searchVerbs.has(verb) ? 1 : count)
}

const progressive: Record<string, string> = { list: 'Searching', search: 'Searching', find: 'Searching', query: 'Searching', get: 'Reading', read: 'Reading', set: 'Setting' }
const inProgress: Record<string, string> = {
  find_tools: 'Loading tools',
  [showUITool]: 'Preparing a view',
  remember: 'Saving to memory',
  forget: 'Removing from memory',
}

/** What a call does while it runs: list_tasks → "Searching tasks", update_task → "Updating a task". */
export function progressTitle(name: string): string {
  if (inProgress[name]) return inProgress[name]
  const { verb, noun } = split(name)
  const ing = progressive[verb] ?? (verb.endsWith('e') && !verb.endsWith('ee') ? verb.slice(0, -1) : verb) + 'ing'
  return phrase(ing.charAt(0).toUpperCase() + ing.slice(1), noun, 1)
}

/** The noun of a tool's name: list_mail_threads → "mail threads". */
export function toolNoun(name: string): string {
  return split(name).noun
}

/** Whether a tool only reads, by its verb: for calls saved before the server said how it runs them. */
export function readsByVerb(name: string): boolean {
  const { verb } = split(name)
  return searchVerbs.has(verb) || verb === 'get' || verb === 'read' || verb === 'aggregate' || verb === 'count'
}

const waiting: Partial<Record<RunStatus, string>> = {
  awaiting_approval: 'Waiting for approval',
  awaiting_input: 'Waiting for your answer',
  failed: 'Failed',
  cancelled: 'Stopped',
  interrupted: 'Interrupted',
}

// A one-line account of a run: "Searched tasks · Updated 3 tasks · Waiting for
// approval". Calls of one tool with one outcome count as one segment, in the
// order they first ran; a call still waiting on someone is left to the status.
export function runTrace(message: UIMessage): string[] {
  const groups = new Map<string, { name: string; outcome: string; count: number }>()
  for (const part of message.parts) {
    const name = toolName(part)
    if (name === null || name === askUserTool) continue
    const state = (part as ToolPart).state
    const outcome =
      state === 'output-available' ? 'ok' : state === 'output-error' ? 'error' : state === 'output-denied' ? 'denied' : null
    if (outcome === null) continue
    const key = `${name}:${outcome}`
    const group = groups.get(key)
    if (group) group.count++
    else groups.set(key, { name, outcome, count: 1 })
  }
  const segments = [...groups.values()].map(({ name, outcome, count }) => stepTitle(name, outcome as StepEnd, count))
  const status = runStatus(message)
  const tail = status === 'cancelled' ? (runError(message) ?? waiting.cancelled) : status ? waiting[status] : undefined
  if (tail) segments.push(tail)
  if (segments.length === 0 && status === 'running') segments.push('Working')
  return segments
}

export type InputLine = { key: string; label: string; value: string; ref?: EntityRef }
export type EntityRef = 'task' | 'doc' | 'person' | 'project' | 'label' | 'status' | 'mail' | 'draft'

// Arguments the person has no use for in an approval.
const hiddenInputs = new Set(['expected_version', 'version', 'cursor', 'limit'])
const refKinds: Record<string, EntityRef> = {
  task: 'task',
  parent_task: 'task',
  doc: 'doc',
  page: 'doc',
  parent_page: 'doc',
  user: 'person',
  assignee: 'person',
  member: 'person',
  project: 'project',
  label: 'label',
  status: 'status',
  thread: 'mail',
  draft: 'draft',
}

function words(key: string): string {
  const text = key.replaceAll('_', ' ')
  return text.charAt(0).toUpperCase() + text.slice(1)
}

function show(value: unknown): string {
  if (typeof value === 'boolean') return value ? 'Yes' : 'No'
  if (typeof value === 'string') return value
  if (typeof value === 'number') return String(value)
  if (Array.isArray(value) && value.every((v) => typeof v === 'string' || typeof v === 'number')) return value.join(', ')
  return JSON.stringify(value)
}

const entities: Record<string, string> = { amp: '&', lt: '<', gt: '>', quot: '"', '#39': "'", apos: "'", nbsp: ' ' }

/** The text of a mail body, on one line and at most max characters long: what an approval shows of a draft. */
export function mailText(html: string, max = 280): string {
  const text = html
    .replace(/<(style|script|head)[^>]*>[\s\S]*?<\/\1>/gi, ' ')
    .replace(/<\/(p|div|li|h[1-6]|blockquote|tr)>|<br\s*\/?>/gi, ' ')
    .replace(/<[^>]*>/g, '')
    .replace(/&(#39|[a-z]+);/gi, (match, name: string) => entities[name.toLowerCase()] ?? match)
    .replace(/\s+/g, ' ')
    .trim()
  if (text.length <= max) return text
  const cut = text.slice(0, max - 1)
  // keep whole words: a cut that ends in the middle of one drops it
  const space = text[max - 1] === ' ' ? -1 : cut.lastIndexOf(' ')
  return (space > 0 ? cut.slice(0, space) : cut).trimEnd() + '…'
}

// A tool's arguments as label and value lines. An id argument keeps its kind,
// so the client can show the entity's name in its place.
export function describeInput(input: unknown): InputLine[] {
  if (!input || typeof input !== 'object' || Array.isArray(input)) return []
  const lines: InputLine[] = []
  for (const [key, value] of Object.entries(input as Record<string, unknown>)) {
    if (hiddenInputs.has(key) || value === null || value === undefined || value === '') continue
    const many = key.endsWith('_ids')
    const stem = many ? key.slice(0, -4) : key.endsWith('_id') ? key.slice(0, -3) : null
    const ref = stem === null ? undefined : refKinds[stem]
    const label = stem === null ? words(key) : words(stem) + (many ? 's' : '')
    // an automation's schedule: in words when it has a common shape
    const text = key === 'schedule' && typeof value === 'string' ? (scheduleWords(value) ?? value) : show(value)
    lines.push(ref ? { key, label, value: text, ref } : { key, label, value: text })
  }
  return lines
}

// The drafts that calls send, each once: an approval of a mail send waits until it
// has read each of them afresh, so the member approves what goes out.
export function draftIds(inputs: unknown[]): string[] {
  const ids = inputs.flatMap((input) => describeInput(input).filter((line) => line.ref === 'draft').map((line) => line.value))
  return [...new Set(ids)]
}

// For useChat's sendAutomaticallyWhen: the run waits on approvals or answers,
// and the person has given every one of them.
export function shouldContinue({ messages }: { messages: UIMessage[] }): boolean {
  const last = messages.at(-1)
  if (!last || last.role !== 'assistant') return false
  const tools = last.parts.filter(isToolPart)
  switch (runStatus(last)) {
    case 'awaiting_approval':
      return (
        !tools.some((p) => p.state === 'approval-requested') && tools.some((p) => p.state === 'approval-responded')
      )
    case 'awaiting_input': {
      const asks = tools.filter((p) => toolName(p) === askUserTool)
      return asks.length > 0 && !asks.some((p) => p.state === 'input-available' || p.state === 'input-streaming')
    }
    default:
      return false
  }
}

/**
 * The message a chat request sends. A new message goes as it is. A continuation (the run's assistant message after
 * the member approved, denied or answered) sends only the calls the member answered, with what the server checks:
 * the rest of the message, which can be large, stays on the server.
 */
export function requestMessage(message: UIMessage): UIMessage {
  if (message.role !== 'assistant') return message
  const parts = message.parts.filter(isToolPart).flatMap((part) => {
    const answered = part.state === 'approval-responded' || (toolName(part) === askUserTool && part.state === 'output-available')
    if (!answered) return []
    const { type, toolName: name, toolCallId, state, input, output, approval } = part as ToolPart & { toolName?: string; approval?: unknown }
    return [{ type, ...(name === undefined ? {} : { toolName: name }), toolCallId, state, input, ...(approval === undefined ? {} : { approval }), ...(output === undefined ? {} : { output }) } as Part]
  })
  return { id: message.id, role: message.role, parts }
}

/** What the member can do after the last assistant message: Continue a run stopped at the step limit, or Retry a
 * failed or interrupted one. The action sends `text` as the member's next message. */
export type FollowUp = { note: string | null; label: 'Continue' | 'Retry'; text: string }

export function followUp(message: UIMessage): FollowUp | null {
  if (message.role !== 'assistant') return null
  const status = runStatus(message)
  if (status === 'failed' || status === 'interrupted') return { note: runError(message), label: 'Retry', text: 'Try again.' }
  if (status !== 'done') return null
  const stopped = message.parts.find((part) => part.type === 'data-stopped')
  if (!stopped) return null
  const steps = (stopped as { data?: { steps?: unknown } }).data?.steps
  return { note: typeof steps === 'number' ? `Stopped after ${steps} steps.` : 'Stopped at the step limit.', label: 'Continue', text: 'Continue.' }
}

/** Whether the last message is a failed answer that says why: the panel then
 * leaves out the chat's own error, which says the same. */
export function showsRunError(messages: UIMessage[]): boolean {
  const last = messages.at(-1)
  return !!last && last.role === 'assistant' && followUp(last)?.label === 'Retry' && followUp(last)?.note !== null
}
