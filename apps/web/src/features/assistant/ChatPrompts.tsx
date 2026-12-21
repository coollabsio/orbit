import { useEffect, useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { actionTitle, draftIds, elapsedText, heldReason, promptHeading, promptsHere, type ChatPrompt } from '@orbit/assistant'
import { answerAssistantApprovals, replyAssistantHeldAnswer } from '@orbit/api/generated/sdk.gen'
import { toast } from 'sonner'
import { apiClient } from '@/api/client'
import { queryKeys } from '@/api/queryKeys'
import { Button } from '@/components/ui/button'
import { OrbitAvatar } from '@/features/chat/components/messages/BotAvatar'
import { useDraftPreviewsReady } from '@/features/mail/api/queries'
import { useChatNavigation } from '@/features/chat/useChatNavigation'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { renderMarkdownBlocks } from '@/lib/markdown'
import { problemMessage, useChatPrompts } from './api'
import { CallLines } from './ApprovalCard'
import { useAssistantReady } from './ready'
import { openAssistant } from './useAssistantContext'

function usePromptAnswer(workspaceId: string) {
  const queryClient = useQueryClient()
  const refresh = () => void queryClient.invalidateQueries({ queryKey: queryKeys.assistant.chatPrompts(workspaceId) })
  const approve = useMutation({
    mutationFn: async ({ conversationId, approved }: { conversationId: string; approved: boolean }) =>
      answerAssistantApprovals({ client: apiClient, path: { workspace_id: workspaceId, conversation_id: conversationId }, body: { approved }, throwOnError: true }),
    onError: (error) => toast.error(problemMessage(error) ?? 'Orbit did not get the answer. Try again.'),
    onSettled: refresh,
  })
  const reply = useMutation({
    mutationFn: async ({ runId, to }: { runId: string; to: 'channel' | 'private' }) =>
      replyAssistantHeldAnswer({ client: apiClient, path: { workspace_id: workspaceId, run_id: runId }, body: { to }, throwOnError: true }),
    onError: (error) => toast.error(problemMessage(error) ?? 'The answer was not sent. Try again.'),
    onSettled: refresh,
  })
  return { approve, reply }
}

function PromptCard({ prompt, workspaceId }: { prompt: ChatPrompt; workspaceId: string }) {
  const { approve, reply } = usePromptAnswer(workspaceId)
  const busy = approve.isPending || reply.isPending
  // a mail send is approved on the draft as it is now: Approve waits until it has been read afresh
  const draftsReady = useDraftPreviewsReady(prompt.kind === 'approval' ? draftIds(prompt.calls.map((call) => call.input)) : [])
  const openHere = () => openAssistant(prompt.conversation_id)
  return (
    <section data-slot="assistant-prompt" aria-label={promptHeading(prompt)} className="min-w-0 rounded-lg border border-primary/40 bg-card text-[13px]">
      <header className="flex items-center gap-2 px-3 pt-2.5 pb-2">
        <OrbitAvatar size={20} />
        <span className="min-w-0 flex-1 truncate font-medium">{promptHeading(prompt)}</span>
        <span className="shrink-0 text-xs text-muted-foreground">Only visible to you</span>
      </header>
      {prompt.kind === 'approval'
        ? prompt.calls.map((call) => (
            <div key={call.id}>
              {prompt.calls.length > 1 ? <p className="border-t border-border px-3 pt-2 text-xs font-medium">{actionTitle(call.tool)}</p> : null}
              <CallLines input={call.input} />
            </div>
          ))
        : null}
      {prompt.kind === 'held' ? (
        <div className="border-t border-border px-3 py-2">
          <p className="pb-1.5 text-xs text-muted-foreground">{heldReason}</p>
          <div className="max-h-40 overflow-y-auto text-sm [&_p]:my-1">{renderMarkdownBlocks(prompt.text, prompt.run_id)}</div>
        </div>
      ) : null}
      {prompt.kind === 'input' ? <p className="border-t border-border px-3 py-2 text-xs text-muted-foreground">Answer it in the assistant, where Orbit shows the form.</p> : null}
      <footer className="flex flex-wrap items-center gap-2 border-t border-border px-3 py-2">
        {prompt.kind === 'approval' ? (
          <>
            <Button size="sm" disabled={busy || !draftsReady} onClick={() => approve.mutate({ conversationId: prompt.conversation_id, approved: true })}>
              {prompt.calls.length > 1 ? 'Approve all' : 'Approve'}
            </Button>
            <Button size="sm" variant="ghost" disabled={busy} onClick={() => approve.mutate({ conversationId: prompt.conversation_id, approved: false })}>
              Deny
            </Button>
          </>
        ) : null}
        {prompt.kind === 'held' ? (
          <>
            <Button size="sm" disabled={busy} onClick={() => reply.mutate({ runId: prompt.run_id, to: 'channel' })}>
              Post in thread
            </Button>
            <Button size="sm" variant="ghost" disabled={busy} onClick={() => reply.mutate({ runId: prompt.run_id, to: 'private' })}>
              Keep private
            </Button>
          </>
        ) : null}
        {prompt.kind === 'input' ? (
          <Button size="sm" onClick={openHere}>
            Continue in assistant
          </Button>
        ) : (
          <Button size="sm" variant="ghost" className="ml-auto text-muted-foreground" onClick={openHere}>
            Open in assistant
          </Button>
        )}
      </footer>
    </section>
  )
}

/** Seconds since `from` (milliseconds), ticking. */
function useSince(from: number | undefined): string | null {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    if (!from) return
    const timer = window.setInterval(() => setNow(Date.now()), 1000)
    return () => window.clearInterval(timer)
  }, [from])
  return from ? elapsedText(now - from) : null
}

/**
 * Orbit at work on the member's question: one quiet line where they asked, with how long it has worked. Seen from the
 * channel, it opens the thread the answer comes in.
 */
function WorkingRow({ prompt, inChannel }: { prompt: ChatPrompt; inChannel: boolean }) {
  const since = useSince(prompt.started_at)
  const { openThreadPane } = useChatNavigation()
  return (
    <div data-slot="assistant-working" className="flex min-w-0 items-center gap-2 rounded-lg px-1 py-1 text-[13px] text-muted-foreground">
      <span className="assistant-orbit-working grid shrink-0 place-items-center rounded-full">
        <OrbitAvatar size={20} />
      </span>
      {/* the heading is announced once; the clock ticks every second, so a screen reader does not read it */}
      <span role="status" className="assistant-shimmer min-w-0 truncate">
        {promptHeading(prompt, { inChannel })}…
      </span>
      {since ? (
        <span aria-hidden className="shrink-0 text-xs text-muted-foreground/70 tabular-nums">
          {since}
        </span>
      ) : null}
      <span className="ml-auto flex shrink-0 items-center gap-1">
        {inChannel && prompt.thread_root_id ? (
          <Button size="sm" variant="ghost" className="assistant-press h-7 text-muted-foreground" onClick={() => openThreadPane(prompt.chat_conversation_id, prompt.thread_root_id!)}>
            View thread
          </Button>
        ) : null}
        <Button size="sm" variant="ghost" className="assistant-press h-7 text-muted-foreground" onClick={() => openAssistant(prompt.conversation_id)}>
          Open in assistant
        </Button>
      </span>
    </div>
  )
}

/**
 * The assistant's prompts for the member above a chat composer: Orbit at work on their question, approvals with their
 * exact arguments, a question to answer in the assistant, and answers held because not everyone here may see them.
 * Only the member sees them.
 */
export function ChatPrompts({ conversationId, threadRootId = null }: { conversationId: string; /** In a thread: only its own. */ threadRootId?: string | null }) {
  const { workspace } = useWorkspace()
  const ready = useAssistantReady()
  const prompts = useChatPrompts(workspace.id, conversationId, ready).data ?? []
  const here = promptsHere(prompts, threadRootId)
  if (!ready || here.length === 0) return null
  return (
    <div data-slot="assistant-prompts" className="grid max-h-[45vh] gap-2 overflow-y-auto px-4 pb-2 max-[899px]:px-3">
      {here.map((prompt) =>
        prompt.kind === 'working' ? (
          <WorkingRow key={prompt.run_id} prompt={prompt} inChannel={threadRootId === null} />
        ) : (
          <PromptCard key={prompt.run_id} prompt={prompt} workspaceId={workspace.id} />
        ),
      )}
    </div>
  )
}
