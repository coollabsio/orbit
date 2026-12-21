// How an assistant message reads: the work it did (a log of steps and the notes the model wrote between them) and
// the answer (the words after its last call, with the writes, views, questions and approvals). The web and the mobile
// panels both lay a message out from this, and the server sends the same answer to chat and the inbox (answerWords).
import type { UIMessage } from 'ai'
export { progressTitle } from './parts'
import { askUserTool, progressTitle, readsByVerb, runError, runStatus, showUITool, stepTitle, toolInfo, toolName, toolNoun, type RunStatus } from './parts'

type Part = UIMessage['parts'][number]
type ToolPart = Part & { toolCallId: string; state: string; input?: unknown; output?: unknown; errorText?: string }

/** What a step does: reads, writes, or works the assistant's own tools (loads tools, shows a view, saves to memory). */
export type StepKind = 'read' | 'write' | 'tool'
export type StepOutcome = 'working' | 'done' | 'failed' | 'denied'

export type WorkStep = {
  type: 'step'
  /** The index of the call in the message's parts. */
  index: number
  toolCallId: string
  name: string
  kind: StepKind
  outcome: StepOutcome
  /** "Searched tasks", "Searching tasks", "Could not update an automation". */
  label: string
  /** What it found or why it failed, short: "3 tasks", "No docs", "GEN-1 Review the foundation". */
  detail: string | null
}

/** Words the model wrote between its calls: "Let me check the docs." */
export type WorkNote = { type: 'note'; index: number; text: string }

export type MessageLayout = {
  work: (WorkStep | WorkNote)[]
  /** The parts the answer shows, by index, in order. */
  answer: number[]
  /** The calls in the work. */
  steps: number
  failed: number
  /** The work's header: what the run does now, what it waits for, or what it did. */
  summary: string
  status: RunStatus | null
  /** Whether to show the work: while the run thinks before it says anything, and when the work holds more than the
   * answer shows (a step without a card in it, a note, a failure). */
  showWork: boolean
  /** The run still says it runs, but its stream is gone (the connection dropped): nothing will move until a reload. */
  stalled: boolean
}

const ownTools = new Set(['find_tools', showUITool, 'remember', 'forget', 'update_memory'])

function stepKind(part: Part, name: string): StepKind {
  if (ownTools.has(name)) return 'tool'
  const info = toolInfo(part)
  const meta = (part as { toolMetadata?: { decision?: unknown } }).toolMetadata
  if (meta?.decision === 'run') return 'read'
  if (meta?.decision === 'receipt' || meta?.decision === 'park') return 'write'
  return info && readsByVerb(info.name) ? 'read' : 'write'
}

function outcomeOf(state: string): StepOutcome {
  if (state === 'output-available') return 'done'
  if (state === 'output-error') return 'failed'
  if (state === 'output-denied') return 'denied'
  return 'working'
}

const firstLine = (text: string, max = 80): string => {
  const line = text.trim().split('\n')[0] ?? ''
  return line.length > max ? `${line.slice(0, max - 1).trimEnd()}…` : line
}

// What some lists count, by the last word of the tool's noun: people, not members; messages, not mails.
const plurals: Record<string, [string, string]> = {
  member: ['person', 'people'],
  members: ['person', 'people'],
  person: ['person', 'people'],
  people: ['person', 'people'],
  mail: ['message', 'messages'],
  chat: ['message', 'messages'],
  database: ['row', 'rows'],
  activity: ['change', 'changes'],
  outbound: ['outbound message', 'outbound messages'],
}

function singular(word: string): string {
  if (word.endsWith('ies')) return `${word.slice(0, -3)}y`
  if (/(ss|x|ch|sh|us)es$/.test(word)) return word.slice(0, -2)
  return word.endsWith('s') ? word.slice(0, -1) : word
}

// plural of a singular word: status → statuses, reply → replies, task → tasks
function plural(word: string): string {
  if (/[^aeiou]y$/.test(word)) return `${word.slice(0, -1)}ies`
  return /(s|x|ch|sh)$/.test(word) ? `${word}es` : `${word}s`
}

function countOf(noun: string, n: number): string {
  const last = noun.split(' ').at(-1) ?? noun
  const known = plurals[last]
  const head = noun.slice(0, noun.length - last.length)
  const [one, many] = known ?? [singular(last), plural(singular(last))]
  if (n === 0) return `No ${head}${many}`
  return `${n} ${head}${n === 1 ? one : many}`
}

// A result that found nothing: an empty list, or a breakdown that counted no tasks.
function emptyResult(output: unknown): boolean {
  if (Array.isArray(output)) return output.length === 0
  if (!output || typeof output !== 'object') return false
  const record = output as Record<string, unknown>
  if (Array.isArray(record.items)) return record.items.length === 0
  return Array.isArray(record.groups) && record.tasks === 0
}

/** What a call found, in a few words: a list by its count, an entity by its name, or null when it says nothing short. */
export function resultSummary(name: string, output: unknown): string | null {
  const items = Array.isArray(output) ? output : output && typeof output === 'object' && Array.isArray((output as { items?: unknown }).items) ? (output as { items: unknown[] }).items : null
  // a trash holds tasks: list_task_trash counts tasks
  const noun = (toolNoun(name) || 'result').replace(/ trash$/, '')
  if (items) return countOf(noun, items.length)
  if (!output || typeof output !== 'object') return null
  const record = output as Record<string, unknown>
  // a breakdown (aggregate_tasks): how many it counted, in how many groups
  if (Array.isArray(record.groups) && typeof record.tasks === 'number') {
    if (record.tasks === 0) return 'No tasks'
    return `${countOf('task', record.tasks)} in ${countOf('group', record.groups.length)}`
  }
  const title = [record.title, record.name, record.subject].find((value): value is string => typeof value === 'string' && value !== '')
  if (!title) return null
  const identifier = typeof record.identifier === 'string' && record.identifier ? `${record.identifier} ` : ''
  return firstLine(identifier + title, 60)
}

function stepOf(part: ToolPart, index: number, name: string, ended: boolean): WorkStep {
  // a call still working when its run ended never finished
  const unfinished = ended && outcomeOf(part.state) === 'working'
  const outcome = unfinished ? 'failed' : outcomeOf(part.state)
  const label = outcome === 'working' ? progressTitle(name) : stepTitle(name, outcome === 'done' ? 'ok' : outcome === 'failed' ? 'error' : 'denied')
  const detail =
    unfinished
      ? 'Not finished'
      : outcome === 'failed'
      ? part.errorText
        ? firstLine(part.errorText)
        : null
      : outcome === 'denied'
        ? 'Denied'
        : outcome === 'done'
          ? resultSummary(name, part.output)
          : null
  return { type: 'step', index, toolCallId: part.toolCallId, name, kind: stepKind(part, name), outcome, label, detail }
}

// A call that waits on the person stays in the answer, where they can act on it.
const asking = (state: string) => state === 'approval-requested' || state === 'approval-responded'

const ending: Partial<Record<RunStatus, string>> = { failed: 'Failed', cancelled: 'Stopped', interrupted: 'Interrupted' }

/**
 * Splits a message into its work and its answer. `live` says whether the client still follows the run's stream; a
 * running message it does not follow has stalled.
 */
export function messageLayout(message: UIMessage, { live }: { live?: boolean } = {}): MessageLayout {
  const parts = message.parts
  const status = runStatus(message)
  const stalled = status === 'running' && live === false
  // a call that is part of the work: not a question, not a view that worked, not an approval that waits
  const isWork = (part: Part): boolean => {
    const name = toolName(part)
    if (name === null || name === askUserTool) return false
    const state = (part as ToolPart).state
    if (name === showUITool) return state === 'output-error'
    return !asking(state)
  }
  let lastWork = -1
  parts.forEach((part, i) => {
    if (isWork(part)) lastWork = i
  })
  // the reads the answer was written from: the calls of the model's last turn that worked, after the last note
  let batchStart = 0
  for (let i = lastWork - 1; i >= 0; i--) {
    const part = parts[i]
    if (part.type === 'step-start' || (part.type === 'text' && part.text.trim())) {
      batchStart = i + 1
      break
    }
  }

  // a done run that ended on a call after its words (it saved them to memory, say): the words are the answer
  let lastWords = -1
  if (status === 'done' && !parts.slice(lastWork + 1).some((part) => part.type === 'text' && part.text.trim())) {
    lastWords = parts.findLastIndex((part, i) => i < lastWork && part.type === 'text' && !!part.text.trim())
  }
  const ended = status !== null && status !== 'running' && status !== 'awaiting_approval' && status !== 'awaiting_input'

  const work: (WorkStep | WorkNote)[] = []
  const answer: number[] = []
  // the cards of the reads the answer was written from: after its words, as their sources
  const sources: number[] = []
  let steps = 0
  let failed = 0
  const groups: { label: string; key: string }[] = []
  parts.forEach((part, i) => {
    if (part.type === 'text') {
      if (!part.text.trim()) return
      if (i < lastWork && i !== lastWords) work.push({ type: 'note', index: i, text: part.text.trim() })
      else answer.push(i)
      return
    }
    const name = toolName(part)
    if (name === null) return
    const tool = part as ToolPart
    if (!isWork(part)) {
      answer.push(i)
      return
    }
    const step = stepOf(tool, i, name, ended)
    work.push(step)
    steps++
    if (step.outcome === 'failed') failed++
    if (step.outcome !== 'working') {
      const key = `${name}:${step.outcome}`
      if (!groups.some((group) => group.key === key)) groups.push({ key, label: step.label })
    }
    // a write's receipt (and its Undo) always shows; a read's card only when the answer was written from it
    const card = step.outcome === 'done' && !!toolInfo(part)?.renders
    if (!card) return
    if (step.kind !== 'read') answer.push(i)
    else if (status === 'done' && i >= batchStart && !emptyResult(tool.output)) sources.push(i)
  })
  answer.push(...sources)

  let summary: string
  if (status === 'awaiting_approval') summary = 'Waiting for your approval'
  else if (status === 'awaiting_input') summary = 'Waiting for your answer'
  else if (stalled) summary = 'Connection lost'
  else if (status === 'running') {
    const now = [...work].reverse().find((item): item is WorkStep => item.type === 'step' && item.outcome === 'working')
    summary = now ? now.label : 'Thinking'
  } else if (status && ending[status]) {
    const word = status === 'cancelled' ? (runError(message) ?? ending.cancelled!) : ending[status]!
    summary = steps ? `${word} after ${steps} ${steps === 1 ? 'step' : 'steps'}` : word
  } else if (groups.length === 1) summary = groups[0].label
  else if (groups.length === 2) summary = `${groups[0].label} and ${groups[1].label.charAt(0).toLowerCase()}${groups[1].label.slice(1)}`
  else summary = `${steps} ${steps === 1 ? 'step' : 'steps'}`

  const shown = new Set(answer)
  // a run that failed or stopped shows how it ended, even with nothing else to show
  const stopped = !!status && !!ending[status]
  const showWork = (status === 'running' && answer.length === 0) || stopped || work.some((item) => item.type === 'note' || !shown.has(item.index) || item.outcome !== 'done')
  return { work, answer, steps, failed, summary, status, showWork, stalled }
}

/** How long a run has worked, from milliseconds: "42s", "1m 05s", "3h 03m". */
export function elapsedText(ms: number): string {
  const s = Math.max(0, Math.floor(ms / 1000))
  if (s < 60) return `${s}s`
  if (s < 3600) return `${Math.floor(s / 60)}m ${String(s % 60).padStart(2, '0')}s`
  return `${Math.floor(s / 3600)}h ${String(Math.floor(s / 60) % 60).padStart(2, '0')}m`
}
