import { useState } from 'react'
import { ArrowDown2, Trash } from 'reicon-react'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { relativeTime } from '@/lib/format'
import { useConversations, useDeleteConversation } from './api'
import { selectConversation } from './useAssistantContext'

/** The panel's title: the open conversation, and the list of earlier ones to go back to. */
export function ConversationPicker({ workspaceId, conversationId, title }: { workspaceId: string; conversationId: string | null; title: string }) {
  const [open, setOpen] = useState(false)
  const conversations = useConversations(workspaceId, open).data ?? []
  const remove = useDeleteConversation(workspaceId)
  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger
        render={
          <button
            type="button"
            className="flex min-w-0 items-center gap-1 rounded-md px-1.5 py-1 text-sm font-medium outline-none hover:bg-muted focus-visible:bg-muted"
          >
            <span className="truncate">{title}</span>
            <ArrowDown2 aria-hidden className="size-3.5 shrink-0 text-muted-foreground" />
          </button>
        }
      />
      <PopoverContent align="start" className="w-72 gap-0 p-1">
        {conversations.length === 0 ? <p className="px-2 py-3 text-xs text-muted-foreground">No earlier conversations.</p> : null}
        <ul aria-label="Conversations" className="max-h-80 overflow-y-auto">
          {conversations.map((conversation) => (
            <li key={conversation.id} className="group flex items-center rounded-md hover:bg-muted" data-current={conversation.id === conversationId || undefined}>
              <button
                type="button"
                className="flex min-w-0 flex-1 items-center gap-2 px-2 py-1.5 text-left text-[13px] outline-none group-data-current:font-medium focus-visible:underline"
                onClick={() => {
                  selectConversation(conversation.id)
                  setOpen(false)
                }}
              >
                <span className="min-w-0 flex-1 truncate">{conversation.title || 'New chat'}</span>
                <span className="shrink-0 text-xs text-muted-foreground">{relativeTime(new Date(conversation.updated_at).toISOString())}</span>
              </button>
              <button
                type="button"
                aria-label={`Delete ${conversation.title || 'conversation'}`}
                className="mr-1 flex size-6 shrink-0 items-center justify-center rounded text-muted-foreground opacity-0 outline-none group-hover:opacity-100 hover:text-destructive focus-visible:opacity-100 pointer-coarse:opacity-100"
                onClick={() => {
                  remove.mutate(conversation.id)
                  if (conversation.id === conversationId) selectConversation(null)
                }}
              >
                <Trash className="size-3.5" />
              </button>
            </li>
          ))}
        </ul>
      </PopoverContent>
    </Popover>
  )
}
