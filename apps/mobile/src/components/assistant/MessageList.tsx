import { askUserInputSchema, askUserTool, followUp, isImage, messageFiles, messageLayout, receiptOf, runEnded, runIdOf, showUITool, toolInfo, viewSpec, type AskUserAnswer, type MessageFile } from '@orbit/assistant'
import type { UIMessage } from 'ai'
import { memo } from 'react'
import { Image, Pressable, View } from 'react-native'

import { sessionHeaders } from '../../data/accounts'
import { assistantFileUrl } from '../../data/assistant-api'
import { markdownToText } from '../../data/markdown'
import { showError } from '../../hooks/chat'
import { useOrbit } from '../../orbit-context'
import { useTheme } from '../../theme'
import { openFile } from '../tasks/files'
import { Button, Icon, Text } from '../../ui'
import { ApprovalCard } from './ApprovalCard'
import { AskUserForm } from './AskUserForm'
import { renderers, type UndoState } from './renderers'
import { ShowUI } from './ShowUI'
import { WorkLog } from './WorkLog'

export type MessageActions = {
  approve: (reply: { id: string; approved: boolean }) => void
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
    return <ApprovalCard name={info.name} input={input} state={part.state} approval={approval} closed={closed} onAnswer={actions.approve} />
  }
  const Rendered = renderers[info.renders]
  if (part.state === 'output-available' && Rendered) return <Rendered name={info.name} input={input} output={part.output} undo={undo} />
  // the other calls are in the work
  return null
}

// an answer that is done keeps its message object while the last one streams: it does not render again
const AssistantMessage = memo(function AssistantMessage({ message, actions, live }: { message: UIMessage; actions: MessageActions; live?: boolean }) {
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
    <View accessibilityLabel="Assistant" className="min-w-0 gap-2.5">
      {layout.showWork ? <WorkLog message={message} layout={layout} /> : null}
      {layout.answer.map((i) => {
        const part = message.parts[i]
        if (part.type === 'text') return <Text key={i} selectable className="text-[15px] leading-[23px]">{markdownToText(part.text)}</Text>
        if ('toolCallId' in part) return <ToolView key={part.toolCallId} part={part as ToolPart} actions={actions} closed={closed} undo={undoOf(part.toolCallId)} />
        return null
      })}
    </View>
  )
})

/** Under the last answer: Continue a run stopped at the step limit, or Retry a failed or interrupted one. */
function FollowUpRow({ message, actions }: { message: UIMessage; actions: MessageActions }) {
  const next = followUp(message)
  if (!next) return null
  return (
    <View className="flex-row flex-wrap items-center gap-2">
      {next.note ? (
        next.label === 'Retry' ? (
          <Text accessibilityRole="alert" className="text-[13px] text-destructive">{next.note}</Text>
        ) : (
          <Text className="text-[13px] text-muted-foreground">{next.note}</Text>
        )
      ) : null}
      <Button label={next.label} variant="outline" size="sm" onPress={() => actions.reply(next.text)} />
    </View>
  )
}

/** A file of a member's message: an image as a thumbnail, another file as a row; a press opens it. */
function MessageFileView({ file }: { file: MessageFile }) {
  const { colors } = useTheme()
  const { session } = useOrbit()
  const url = assistantFileUrl(session.server, file.url)
  const open = () => void openFile(url, file.name, sessionHeaders(session)).catch((error) => showError('Could not open the file', error))
  if (isImage(file.mediaType)) {
    return (
      <Pressable accessibilityRole="imagebutton" accessibilityLabel={file.name} onPress={open} className="overflow-hidden rounded-xl border border-border active:opacity-80">
        <Image source={{ uri: url, headers: sessionHeaders(session) }} resizeMode="cover" className="h-36 w-48" />
      </Pressable>
    )
  }
  return (
    <Pressable accessibilityRole="button" accessibilityLabel={file.name} onPress={open} className="max-w-full flex-row items-center gap-2 rounded-xl border border-border px-2.5 py-2 active:bg-muted">
      <Icon name="docText" size={16} color={colors.mutedForeground} />
      <Text numberOfLines={1} className="shrink font-noto-medium text-[13px]">{file.name}</Text>
    </Pressable>
  )
}

function UserMessage({ message }: { message: UIMessage }) {
  const text = message.parts.flatMap((part) => (part.type === 'text' && part.text ? [part.text] : [])).join('\n')
  const files = messageFiles(message)
  return (
    <View accessibilityLabel="You" className="ml-10 items-end gap-1.5 self-end">
      {files.length > 0 ? (
        <View className="flex-row flex-wrap justify-end gap-1.5">
          {files.map((file) => <MessageFileView key={file.url} file={file} />)}
        </View>
      ) : null}
      {text ? (
        <View className="rounded-2xl rounded-br-md bg-muted px-3 py-2">
          <Text selectable className="text-[15px] leading-[22px]">{text}</Text>
        </View>
      ) : null}
    </View>
  )
}

/** `live`: whether the screen still follows the stream of the last message's run. */
export function MessageList({ messages, actions, live }: { messages: UIMessage[]; actions: MessageActions; live?: boolean }) {
  const last = messages.at(-1)
  return (
    <View className="min-w-0 gap-5">
      {messages.map((message) =>
        message.role === 'user' ? (
          <UserMessage key={message.id} message={message} />
        ) : message.role === 'assistant' ? (
          <AssistantMessage key={message.id} message={message} actions={actions} live={message === last ? live : undefined} />
        ) : null,
      )}
      {last ? <FollowUpRow message={last} actions={actions} /> : null}
    </View>
  )
}
