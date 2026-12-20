import { askUserInputSchema, askUserTool, followUp, isImage, isToolPart, messageFiles, receiptOf, runEnded, runIdOf, runStatus, runTrace, showUITool, toolInfo, toolName, type AskUserAnswer, type MessageFile } from '@orbit/assistant'
import type { UIMessage } from 'ai'
import { useEffect, useRef, useState } from 'react'
import { Animated, Image, Pressable, View } from 'react-native'

import { sessionHeaders } from '../../data/accounts'
import { assistantFileUrl } from '../../data/assistant-api'
import { markdownToText } from '../../data/markdown'
import { showError } from '../../hooks/chat'
import { useOrbit } from '../../orbit-context'
import { useTheme } from '../../theme'
import { openFile } from '../tasks/files'
import { Button, Icon, Text, useReduceMotion } from '../../ui'
import { ApprovalCard } from './ApprovalCard'
import { AskUserForm } from './AskUserForm'
import { renderers, ToolChip, type UndoState } from './renderers'
import { ShowUI } from './ShowUI'

export type MessageActions = {
  approve: (reply: { id: string; approved: boolean }) => void
  answer: (toolCallId: string, answer: AskUserAnswer) => void
  reply: (text: string, data?: Record<string, unknown> | null) => void
  /** Undoes a write of a run; throws with the reason it could not. */
  undo: (runId: string, toolCallId: string) => Promise<void>
}

type ToolPart = Extract<UIMessage['parts'][number], { toolCallId: string }>

/** The trace's dot: it breathes while the run works (still when motion is reduced). */
function TraceDot({ running }: { running: boolean }) {
  const reduce = useReduceMotion()
  const opacity = useRef(new Animated.Value(1)).current
  useEffect(() => {
    if (!running || reduce) {
      opacity.setValue(1)
      return
    }
    const loop = Animated.loop(
      Animated.sequence([
        Animated.timing(opacity, { toValue: 0.35, duration: 700, useNativeDriver: true }),
        Animated.timing(opacity, { toValue: 1, duration: 700, useNativeDriver: true }),
      ]),
    )
    loop.start()
    return () => loop.stop()
  }, [running, reduce, opacity])
  return <Animated.View className="size-1.5 rounded-full bg-muted-foreground" style={{ opacity }} />
}

/** The run's trace: one line of what the assistant did. The last step takes the accent while the run waits on the person; a press lists every call. */
function RunTrace({ message }: { message: UIMessage }) {
  const [open, setOpen] = useState(false)
  const segments = runTrace(message)
  const status = runStatus(message)
  const calls = message.parts.filter(isToolPart)
  if (!segments.length) return null
  const waiting = status === 'awaiting_approval' || status === 'awaiting_input'
  return (
    <View className="min-w-0">
      <Pressable
        accessibilityRole="button"
        accessibilityLabel={`What the assistant did: ${segments.join(', ')}`}
        accessibilityState={{ expanded: calls.length ? open : undefined, disabled: !calls.length }}
        disabled={!calls.length}
        onPress={() => setOpen((o) => !o)}
        className="min-h-8 flex-row items-center gap-2 active:opacity-60"
      >
        <TraceDot running={status === 'running'} />
        <View className="min-w-0 flex-1 flex-row flex-wrap items-center gap-x-1.5 gap-y-0.5">
          {segments.map((segment, i) => {
            const last = i === segments.length - 1
            return (
              <View key={i} className="flex-row items-center gap-1.5">
                {i > 0 ? <View className="h-px w-2.5 bg-border" /> : null}
                <Text className={`text-[12px] ${last && waiting ? 'font-noto-medium text-primary' : last && status === 'failed' ? 'text-destructive' : 'text-muted-foreground'}`}>{segment}</Text>
              </View>
            )
          })}
        </View>
      </Pressable>
      {open ? (
        <View className="mt-1 ml-[3px] border-l border-border pl-3">
          {calls.map((part) => (
            <ToolChip key={part.toolCallId} name={toolName(part)!} state={part.state} input={part.input} output={part.output} errorText={(part as { errorText?: string }).errorText} />
          ))}
        </View>
      ) : null}
    </View>
  )
}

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
    if (part.state === 'input-streaming') return null
    return <ShowUI spec={(input as { spec?: unknown } | undefined)?.spec} onReply={actions.reply} />
  }
  const approval = 'approval' in part ? part.approval : undefined
  if (approval && (part.state === 'approval-requested' || part.state === 'approval-responded')) {
    return <ApprovalCard name={info.name} input={input} state={part.state} approval={approval} closed={closed} onAnswer={actions.approve} />
  }
  const Rendered = renderers[info.renders]
  if (part.state === 'output-available' && Rendered) return <Rendered name={info.name} input={input} output={part.output} undo={undo} />
  // the other calls are in the trace
  return null
}

function AssistantMessage({ message, actions }: { message: UIMessage; actions: MessageActions }) {
  const traced = message.parts.some(isToolPart) || runStatus(message) !== 'done'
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
      {traced ? <RunTrace message={message} /> : null}
      {message.parts.map((part, i) => {
        if (part.type === 'text') return part.text ? <Text key={i} selectable className="text-[15px] leading-[23px]">{markdownToText(part.text)}</Text> : null
        if ('toolCallId' in part) return <ToolView key={part.toolCallId} part={part as ToolPart} actions={actions} closed={closed} undo={undoOf(part.toolCallId)} />
        return null
      })}
    </View>
  )
}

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

export function MessageList({ messages, actions }: { messages: UIMessage[]; actions: MessageActions }) {
  const last = messages.at(-1)
  return (
    <View className="min-w-0 gap-5">
      {messages.map((message) =>
        message.role === 'user' ? <UserMessage key={message.id} message={message} /> : message.role === 'assistant' ? <AssistantMessage key={message.id} message={message} actions={actions} /> : null,
      )}
      {last ? <FollowUpRow message={last} actions={actions} /> : null}
    </View>
  )
}
