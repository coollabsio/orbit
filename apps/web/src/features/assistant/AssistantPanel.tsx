import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useChat } from '@ai-sdk/react'
import { useQueryClient } from '@tanstack/react-query'
import type { FileUIPart, UIMessage } from 'ai'
import { Link } from 'react-router'
import { Add, MagicStar, Setting2 as Settings, Xmark as X } from 'reicon-react'
import { outgoingMessage, quotaNotice, runStatus, shouldContinue, showsRunError, type AskUserAnswer } from '@orbit/assistant'
import type { AssistantConversationDetail } from '@orbit/api/generated/types.gen'
import { ApiProblem } from '@orbit/api/problem'
import { queryKeys } from '@/api/queryKeys'
import { Spinner } from '@/components/ui/spinner'
import { Tip } from '@/components/common/Tip'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useCommand } from '@/shortcuts/useCommand'
import { assistantTransport, cancelRun, problemMessage, uploadFile, useAssistantStatus, useConversation, useConversations, useCreateConversation, useUndoCall } from './api'
import { Composer } from './Composer'
import { ConversationPicker } from './ConversationPicker'
import { MessageList, type MessageActions } from './MessageList'
import { useAssistantReady } from './ready'
import { closeAssistant, currentEntity, selectConversation, toggleAssistant, useAssistantPanel, useRememberedPanel } from './useAssistantContext'

export { useAssistantReady }

/** ⌘J opens and closes the panel, with no animation: a key pressed many times a day answers at once. */
export function useAssistantCommand(): void {
  const ready = useAssistantReady()
  useCommand('assistant.toggle', toggleAssistant, { enabled: ready })
}

/** A quiet line above the composer from 80 % of the monthly limit; at the limit, why messages are refused. */
function QuotaNotice({ workspaceId }: { workspaceId: string }) {
  const text = quotaNotice(useAssistantStatus(workspaceId).data?.quota)
  return text ? <p className="px-1 pb-2 text-xs text-muted-foreground">{text}</p> : null
}

const pageContext = () => ({ route: window.location.pathname + window.location.search, entity: currentEntity() })

// The message each new conversation starts with: kept while the conversation is created and its chat mounts. Not a
// variable read and cleared in the effect: the production minifier moved that read after the clear, and the first
// message went out empty.
const firstMessages = new Map<string, Outgoing>()

type Outgoing = { text: string; files: FileUIPart[] }

const outgoing = ({ text, files }: Outgoing) => outgoingMessage(text, files)

function ChatView({ workspaceId, conversationId, detail, onReload }: { workspaceId: string; conversationId: string; detail: AssistantConversationDetail; onReload: () => void }) {
  const transport = useMemo(() => assistantTransport(workspaceId, conversationId, pageContext), [workspaceId, conversationId])
  const client = useQueryClient()
  const chat = useChat({
    id: conversationId,
    messages: detail.messages as unknown as UIMessage[],
    transport,
    resume: detail.active_run !== null && detail.active_run.status === 'running',
    sendAutomaticallyWhen: shouldContinue,
    // the list's titles and order change as answers end, and so does the count of this month's messages
    onFinish: () => {
      void client.invalidateQueries({ queryKey: queryKeys.assistant.conversations(workspaceId) })
      void client.invalidateQueries({ queryKey: queryKeys.assistant.status(workspaceId) })
      // a draft the run changed: its reader opens it fresh next time (open, it keeps what the member types)
      void client.invalidateQueries({ queryKey: ['mail', workspaceId, 'draft'], refetchType: 'none' })
    },
    onError: () => void client.invalidateQueries({ queryKey: queryKeys.assistant.status(workspaceId) }),
  })
  const { sendMessage, status, addToolApprovalResponse, addToolOutput } = chat
  useEffect(() => {
    const first = firstMessages.get(conversationId)
    if (first === undefined) return
    firstMessages.delete(conversationId)
    void sendMessage(outgoing(first))
  }, [sendMessage, conversationId])

  const last = chat.messages.at(-1)
  const lastStatus = last?.role === 'assistant' ? runStatus(last) : null
  const waitingFor = lastStatus === 'awaiting_approval' ? 'approval' : lastStatus === 'awaiting_input' ? 'input' : null
  const busy = status === 'submitted' || status === 'streaming'

  const undo = useUndoCall(workspaceId)
  const actions: MessageActions = useMemo(
    () => ({
      addToolApprovalResponse,
      answer: (toolCallId: string, answer: AskUserAnswer) => void addToolOutput({ tool: 'ask_user', toolCallId, output: answer }),
      reply: (text: string, data?: Record<string, unknown> | null) => void sendMessage({ text: data ? `${text}\n\n${JSON.stringify(data)}` : text }),
      undo,
    }),
    [addToolApprovalResponse, addToolOutput, sendMessage, undo],
  )

  const scroller = useRef<HTMLDivElement>(null)
  const pinned = useRef(true)
  useEffect(() => {
    const el = scroller.current
    if (el && pinned.current) el.scrollTop = el.scrollHeight
  })

  const upload = useCallback((file: File) => uploadFile(workspaceId, file), [workspaceId])

  const stop = async () => {
    await cancelRun(workspaceId, conversationId).catch(() => undefined)
    // a parked run has no open stream to end: load the conversation as it is now
    if (!busy) onReload()
  }

  return (
    <>
      <div
        ref={scroller}
        className="min-h-0 flex-1 overflow-y-auto px-4 py-4"
        onScroll={(event) => {
          const el = event.currentTarget
          pinned.current = el.scrollHeight - el.scrollTop - el.clientHeight < 48
        }}
      >
        <MessageList messages={chat.messages} actions={actions} live={busy} />
        {status === 'submitted' ? <Spinner className="mt-4 size-4 text-muted-foreground" /> : null}
        {chat.error && !showsRunError(chat.messages) ? <p role="alert" className="mt-4 text-xs text-destructive">{problemMessage(chat.error)}</p> : null}
      </div>
      <div className="shrink-0 px-3 pt-1 pb-[calc(12px+env(safe-area-inset-bottom,0px))]">
        <QuotaNotice workspaceId={workspaceId} />
        <Composer
          busy={busy}
          waitingFor={waitingFor}
          upload={upload}
          onStop={() => void stop()}
          onSend={(text, files) => void sendMessage(outgoing({ text, files }))}
        />
      </div>
    </>
  )
}

function NewChat({ workspaceId }: { workspaceId: string }) {
  const create = useCreateConversation(workspaceId)
  const client = useQueryClient()
  return (
    <>
      <div className="flex min-h-0 flex-1 flex-col justify-end gap-1 px-5 pb-6">
        <MagicStar aria-hidden className="mb-2 size-5 text-primary" />
        <h2 className="text-base font-medium">What should we do?</h2>
        <p className="text-sm text-muted-foreground">Find, change or write tasks, docs and mail. Risky changes wait for your approval.</p>
        {create.error ? <p role="alert" className="mt-2 text-xs text-destructive">{problemMessage(create.error)}</p> : null}
      </div>
      <div className="shrink-0 px-3 pt-1 pb-[calc(12px+env(safe-area-inset-bottom,0px))]">
        <QuotaNotice workspaceId={workspaceId} />
        <Composer
          busy={create.isPending}
          upload={(file) => uploadFile(workspaceId, file)}
          onSend={(text, files) =>
            create.mutate(undefined, {
              onSuccess: (conversation) => {
                client.setQueryData<AssistantConversationDetail>(queryKeys.assistant.conversation(workspaceId, conversation.id), { conversation, messages: [], active_run: null })
                firstMessages.set(conversation.id, { text, files })
                selectConversation(conversation.id)
              },
            })
          }
        />
      </div>
    </>
  )
}

function Conversation({ workspaceId, conversationId }: { workspaceId: string; conversationId: string }) {
  const query = useConversation(workspaceId, conversationId)
  const [nonce, setNonce] = useState(0)
  const reload = useCallback(() => {
    void query.refetch().then(() => setNonce((n) => n + 1))
  }, [query])
  // a remembered conversation deleted since (in another tab, or on the phone): start a new chat instead
  const gone = query.error instanceof ApiProblem && query.error.status === 404
  useEffect(() => {
    if (gone) selectConversation(null)
  }, [gone])
  if (gone) return null
  if (query.isError) {
    return <p role="alert" className="flex-1 px-5 py-6 text-sm text-muted-foreground">{problemMessage(query.error as Error)}</p>
  }
  if (!query.data) return <div className="flex flex-1 items-center justify-center"><Spinner className="size-4 text-muted-foreground" /></div>
  return <ChatView key={`${conversationId}-${nonce}`} workspaceId={workspaceId} conversationId={conversationId} detail={query.data} onReload={reload} />
}

/**
 * The assistant beside the page (a full screen on a phone). It appears only while the assistant is ready for this
 * member; settings explain why it is not.
 */
export function AssistantPanel() {
  const { workspace } = useWorkspace()
  useRememberedPanel(workspace.id)
  const { open, conversationId } = useAssistantPanel()
  const ready = useAssistantReady()
  const query = useConversation(workspace.id, conversationId)
  // the list, reloaded as each answer ends, has the name the model gives a new conversation while it answers
  const listed = useConversations(workspace.id, open && ready && conversationId !== null).data?.find((c) => c.id === conversationId)
  if (!open || !ready) return null
  const title = conversationId ? listed?.title || query.data?.conversation.title || 'New chat' : 'New chat'
  return (
    <aside
      aria-label="Assistant"
      data-assistant-panel
      className="flex min-h-0 flex-col bg-background max-[899px]:fixed max-[899px]:inset-0 max-[899px]:z-40 max-[899px]:pt-[env(safe-area-inset-top,0px)] min-[900px]:w-[400px] min-[900px]:shrink-0 min-[900px]:border-l min-[900px]:border-border min-[900px]:floating:rounded-lg min-[900px]:floating:border"
    >
      <header className="flex h-12 shrink-0 items-center gap-1 border-b border-border px-2">
        <ConversationPicker workspaceId={workspace.id} conversationId={conversationId} title={title} />
        <div className="ml-auto flex items-center">
          <Tip label="New chat">
            <button type="button" aria-label="New chat" className="assistant-press flex size-8 items-center justify-center rounded-md text-muted-foreground outline-none hover:bg-muted hover:text-foreground focus-visible:bg-muted" onClick={() => selectConversation(null)}>
              <Add className="size-4" />
            </button>
          </Tip>
          <Tip label="Assistant settings">
            <Link to="/profile/assistant" aria-label="Assistant settings" className="assistant-press flex size-8 items-center justify-center rounded-md text-muted-foreground outline-none hover:bg-muted hover:text-foreground focus-visible:bg-muted">
              <Settings className="size-4" />
            </Link>
          </Tip>
          <Tip label="Close">
            <button type="button" aria-label="Close assistant" className="assistant-press flex size-8 items-center justify-center rounded-md text-muted-foreground outline-none hover:bg-muted hover:text-foreground focus-visible:bg-muted" onClick={closeAssistant}>
              <X className="size-4" />
            </button>
          </Tip>
        </div>
      </header>
      {conversationId ? <Conversation key={conversationId} workspaceId={workspace.id} conversationId={conversationId} /> : <NewChat workspaceId={workspace.id} />}
    </aside>
  )
}
