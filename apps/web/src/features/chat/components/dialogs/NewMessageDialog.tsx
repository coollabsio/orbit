import { useState } from 'react'
import { Button } from '@/components/ui/button'
import { Dialog, DialogClose, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { useChatContext } from '@/features/chat/api/chatContext'
import { useOpenDm, useOpenOrbitDm } from '@/features/chat/api/mutations'
import { OrbitAvatar } from '@/features/chat/components/messages/BotAvatar'
import { useAssistantReady } from '@/features/assistant/ready'
import { useConversations } from '@/features/chat/api/queries'
import { useChatNavigation } from '@/features/chat/useChatNavigation'
import { useMembers } from '@/features/workspaces/api'
import { dmErrorMessage, messageablePeople } from './channelLib'
import { MemberPicker } from './MemberPicker'

interface NewMessageDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
}

/**
 * Picks one or more people and opens the direct message with exactly them: the existing one, or a new one. Picking
 * only yourself opens the DM with yourself, a place for notes.
 */
export function NewMessageDialog({ open, onOpenChange }: NewMessageDialogProps) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>New message</DialogTitle>
          <DialogDescription>Choose one person, several for a group conversation, or yourself for notes.</DialogDescription>
        </DialogHeader>
        <NewMessageForm onDone={() => onOpenChange(false)} />
      </DialogContent>
    </Dialog>
  )
}

function NewMessageForm({ onDone }: { onDone: () => void }) {
  const { workspaceId, currentUserId } = useChatContext()
  const members = useMembers(workspaceId).data ?? []
  const conversations = useConversations().data ?? []
  const openDm = useOpenDm()
  const openOrbit = useOpenOrbitDm()
  const assistantReady = useAssistantReady()
  const { openConversation } = useChatNavigation()
  const [selectedIds, setSelectedIds] = useState<string[]>([])

  const messageOrbit = async () => {
    if (openOrbit.isPending) return
    try {
      const conversation = await openOrbit.mutateAsync()
      onDone()
      openConversation(conversation.id)
    } catch {
      // the error shows above the buttons
    }
  }

  const submit = async () => {
    if (selectedIds.length === 0 || openDm.isPending) return
    try {
      // the server adds the caller to every DM: only yourself is the DM with yourself
      const conversation = await openDm.mutateAsync(selectedIds.filter((id) => id !== currentUserId))
      onDone()
      openConversation(conversation.id)
    } catch {
      // The choice stays; the error shows above the buttons.
    }
  }

  return (
    <form
      className="grid gap-4"
      onSubmit={(event) => {
        event.preventDefault()
        void submit()
      }}
    >
      {assistantReady ? (
        <button
          type="button"
          data-slot="message-orbit"
          disabled={openOrbit.isPending}
          onClick={() => void messageOrbit()}
          className="flex items-center gap-3 rounded-lg border border-border px-3 py-2 text-left transition-[background-color,transform] duration-150 ease-out outline-none hover:bg-muted focus-visible:ring-2 focus-visible:ring-ring active:scale-[0.98] disabled:opacity-60"
        >
          <OrbitAvatar size={28} />
          <span className="min-w-0">
            <span className="block text-sm font-medium">Orbit</span>
            <span className="block truncate text-xs text-muted-foreground">Ask the assistant in a private conversation</span>
          </span>
        </button>
      ) : null}
      {openOrbit.isError ? (
        <p role="alert" className="text-sm text-destructive">
          The conversation with Orbit was not opened. Try again.
        </p>
      ) : null}
      <MemberPicker
        autoFocus
        label="To"
        people={messageablePeople(members, conversations, currentUserId)}
        selectedIds={selectedIds}
        onChange={(ids) => {
          setSelectedIds(ids)
          if (openDm.isError) openDm.reset()
        }}
      />
      {openDm.isError ? (
        <p role="alert" className="text-sm text-destructive">
          {dmErrorMessage(openDm.error, 'The conversation was not opened. Try again.', { not_found: 'One of these people is no longer in the workspace.' })}
        </p>
      ) : null}
      <DialogFooter>
        <DialogClose render={<Button type="button" variant="outline" />}>Cancel</DialogClose>
        <Button type="submit" disabled={selectedIds.length === 0 || openDm.isPending}>
          Open conversation
        </Button>
      </DialogFooter>
    </form>
  )
}
