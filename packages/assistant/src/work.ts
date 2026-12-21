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

/** People, not persons: what a list of members counts. */
const plurals: Record<string, [string, string]> = { member: ['person', 'people'], members: ['person', 'people'], person: ['person', 'people'], people: ['person', 'people'] }

function countOf(noun: string, n: number): string {
  const last = noun.split(' ').at(-1) ?? noun
  const known = plurals[last]
  const head = noun.slice(0, noun.length - last.length)
  const one = known ? known[0] : last.endsWith('s') ? last.slice(0, -1) : last
  const many = known ? known[1] : last.endsWith('s') ? last : `${last}s`
  if (n === 0) return `No ${head}${many}`
  return `${n} ${head}${n === 1 ? one : many}`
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

function stepOf(part: ToolPart, index: number, name: string): WorkStep {
  const outcome = outcomeOf(part.state)
  const label = outcome === 'working' ? progressTitle(name) : stepTitle(name, outcome === 'done' ? 'ok' : outcome === 'failed' ? 'error' : 'denied')
  const detail =
    outcome === 'failed'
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

/** Splits a message into its work and its answer. */
export function messageLayout(message: UIMessage): MessageLayout {
  const parts = message.parts
  const status = runStatus(message)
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

  const work: (WorkStep | WorkNote)[] = []
  const answer: number[] = []
  let steps = 0
  let failed = 0
  const groups: { label: string; key: string }[] = []
  parts.forEach((part, i) => {
    if (part.type === 'text') {
      if (!part.text.trim()) return
      if (i < lastWork) work.push({ type: 'note', index: i, text: part.text.trim() })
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
    const step = stepOf(tool, i, name)
    work.push(step)
    steps++
    if (step.outcome === 'failed') failed++
    if (step.outcome !== 'working') {
      const key = `${name}:${step.outcome}`
      if (!groups.some((group) => group.key === key)) groups.push({ key, label: step.label })
    }
    // a write's receipt (and its Undo) always shows; a read's card only when the answer was written from it
    const card = step.outcome === 'done' && !!toolInfo(part)?.renders
    const source = status === 'done' && i >= batchStart && !/^No /.test(step.detail ?? '')
    if (card && (step.kind !== 'read' || source)) answer.push(i)
  })

  let summary: string
  if (status === 'awaiting_approval') summary = 'Waiting for your approval'
  else if (status === 'awaiting_input') summary = 'Waiting for your answer'
  else if (status === 'running') {
    const now = [...work].reverse().find((item): item is WorkStep => item.type === 'step' && item.outcome === 'working')
    summary = now ? now.label : 'Thinking'
  } else if (status && ending[status]) {
    const word = status === 'cancelled' ? (runError(message) ?? ending.cancelled!) : ending[status]!
    summary = steps ? `${word} after ${steps} ${steps === 1 ? 'step' : 'steps'}` : word
  } else if (groups.length === 1) summary = groups[0].label
  else if (groups.length === 2) summary = `${groups[0].label} and ${groups[1].label.charAt(0).toLowerCase()}${groups[1].label.slice(1)}`
  else summary = `${steps} steps`

  const shown = new Set(answer)
  const showWork = (status === 'running' && answer.length === 0) || work.some((item) => item.type === 'note' || !shown.has(item.index) || item.outcome !== 'done')
  return { work, answer, steps, failed, summary, status, showWork }
}

/** How long a run has worked, from milliseconds: "42s", "1m 05s". */
export function elapsedText(ms: number): string {
  const s = Math.max(0, Math.floor(ms / 1000))
  return s < 60 ? `${s}s` : `${Math.floor(s / 60)}m ${String(s % 60).padStart(2, '0')}s`
}
