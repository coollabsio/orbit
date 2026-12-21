import type { ChatAddToolApproveResponseFunction, UIMessage } from 'ai'
import { DocumentText } from 'reicon-react'
import { askUserInputSchema, askUserTool, followUp, isImage, messageFiles, messageLayout, receiptOf, runEnded, runIdOf, showUITool, toolInfo, viewSpec, type AskUserAnswer } from '@orbit/assistant'
import { Button } from '@/components/ui/button'
import { renderMarkdownBlocks } from '@/lib/markdown'
import { ApprovalCard } from './ApprovalCard'
import { AskUserForm } from './AskUserForm'
import { renderers, type UndoState } from './renderers'
import { ShowUI } from './ShowUI'
import { WorkLog } from './WorkLog'

export type MessageActions = {
  addToolApprovalResponse: ChatAddToolApproveResponseFunction
  answer: (toolCallId: string, answer: AskUserAnswer) => void
  reply: (text: string, data?: Record<string, unknown> | null) => void
  /** Undoes a write of a run; throws with the reason it could not. */
  undo: (runId: string, toolCallId: string) => Promise<void>
}

type ToolPart = Extract<UIMessage['parts'][number], { toolCallId: string }>

// closed: the run has ended, so an unanswered form or approval stays unanswered.
function ToolView({ part, actions, closed, undo }: { part: ToolPart; actions: MessageActions; closed: boolean; undo?: UndoState }) {
  const info = toolInfo(part)
  if (!info) return null
  const input = 'input' in part ? part.input : undefined
  if (info.name === askUserTool) {
    const parsed = askUserInputSchema.safeParse(input)
    if (!parsed.success || part.state === 'input-streaming') return null
    const answered = part.state === 'output-available' ? (part.output as AskUserAnswer) : null
    return <AskUserForm input={parsed.data} answered={answered} closed={closed} onSubmit={(answer) => actions.answer(part.toolCallId, answer)} />
  }
  if (info.name === showUITool) {
    const spec = viewSpec(part)
    return spec === null ? null : <ShowUI spec={spec} onReply={actions.reply} />
  }
  const approval = 'approval' in part ? part.approval : undefined
  if (approval && (part.state === 'approval-requested' || part.state === 'approval-responded')) {
    return <ApprovalCard name={info.name} input={input} state={part.state} approval={approval} closed={closed} addToolApprovalResponse={actions.addToolApprovalResponse} />
  }
  const View = renderers[info.renders]
  if (part.state === 'output-available' && View) return <View name={info.name} input={input} output={part.output} undo={undo} />
  // the other calls are in the work
  return null
}

function AssistantMessage({ message, actions, live }: { message: UIMessage; actions: MessageActions; live?: boolean }) {
  const layout = messageLayout(message, { live })
  const closed = runEnded(message)
  const run = runIdOf(message)
  // Undo of a write the server can take back, once its run has ended (the run still writes the message before)
  const undoOf = (toolCallId: string): UndoState | undefined => {
    const receipt = receiptOf(message, toolCallId)
    if (!receipt?.undo || !run || !closed) return undefined
    return { undone: receipt.undone, run: () => actions.undo(run, toolCallId) }
  }
  return (
    <article aria-label="Assistant" className="flex min-w-0 flex-col gap-2.5">
      {layout.showWork ? <WorkLog message={message} layout={layout} /> : null}
      {layout.answer.map((i) => {
        const part = message.parts[i]
        if (part.type === 'text') return <div key={i} className="min-w-0 text-sm leading-relaxed break-words [&_p]:my-1.5">{renderMarkdownBlocks(part.text, `${message.id}-${i}`)}</div>
        if ('toolCallId' in part) return <ToolView key={part.toolCallId} part={part as ToolPart} actions={actions} closed={closed} undo={undoOf(part.toolCallId)} />
        return null
      })}
    </article>
  )
}

/** Under the last answer: Continue a run stopped at the step limit, or Retry a failed or interrupted one, with why it
 * ended. */
function FollowUpRow({ message, actions }: { message: UIMessage; actions: MessageActions }) {
  const next = followUp(message)
  if (!next) return null
  return (
    <div className="flex flex-wrap items-center gap-2 text-[0.8125rem] text-muted-foreground">
      {next.note ? next.label === 'Retry' ? <span role="alert" className="text-destructive">{next.note}</span> : <span>{next.note}</span> : null}
      <Button type="button" size="sm" variant="outline" className="assistant-press" onClick={() => actions.reply(next.text)}>
        {next.label}
      </Button>
    </div>
  )
}

function UserMessage({ message }: { message: UIMessage }) {
  const text = message.parts.flatMap((part) => (part.type === 'text' && part.text ? [part.text] : [])).join('\n')
  const files = messageFiles(message)
  const images = files.filter((file) => isImage(file.mediaType))
  const others = files.filter((file) => !isImage(file.mediaType))
  return (
    <article aria-label="You" className="ml-8 flex flex-col items-end gap-1.5 self-end">
      {images.length > 0 ? (
        <div className="flex flex-wrap justify-end gap-1.5">
          {images.map((file) => (
            <a key={file.url} href={file.url} target="_blank" rel="noreferrer" className="block overflow-hidden rounded-xl border border-border">
              <img src={file.url} alt={file.name} className="max-h-40 max-w-56 object-cover" />
            </a>
          ))}
        </div>
      ) : null}
      {others.map((file) => (
        <a
          key={file.url}
          href={file.url}
          target="_blank"
          rel="noreferrer"
          className="flex max-w-full items-center gap-2 rounded-xl border border-border px-2.5 py-1.5 text-xs outline-none hover:bg-muted focus-visible:bg-muted"
        >
          <DocumentText aria-hidden className="size-4 shrink-0 text-muted-foreground" />
          <span className="truncate font-medium">{file.name}</span>
        </a>
      ))}
      {text ? <div className="rounded-2xl rounded-br-md bg-muted px-3 py-2 text-sm whitespace-pre-wrap break-words">{text}</div> : null}
    </article>
  )
}

/** `live`: whether the panel still follows the stream of the last message's run. */
export function MessageList({ messages, actions, live }: { messages: UIMessage[]; actions: MessageActions; live?: boolean }) {
  const last = messages.at(-1)
  return (
    <div className="flex min-w-0 flex-col gap-5">
      {messages.map((message) =>
        message.role === 'user' ? (
          <UserMessage key={message.id} message={message} />
        ) : message.role === 'assistant' ? (
          <AssistantMessage key={message.id} message={message} actions={actions} live={message === last ? live : undefined} />
        ) : null,
      )}
      {last ? <FollowUpRow message={last} actions={actions} /> : null}
    </div>
  )
}
