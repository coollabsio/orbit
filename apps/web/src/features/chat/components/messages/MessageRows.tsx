import { CallRow } from '@/features/calls/components/CallRow'
import { Button } from '@/components/ui/button'
import type { Message } from '../../api/types'
import { dayChip, fullTimestamp, messageTime } from '../../lib/time'
import { useMessageList } from './messageListContext'
import { replyCountLabel } from './messageText'

/** The date between two days. While its day scrolls, the list shows the same chip at its top. */
export function DayChip({ at }: { at: number }) {
  return (
    <div role="separator" aria-label={dayChip(at)} data-slot="day-chip" className="pointer-events-none flex justify-center py-2">
      <span className="rounded-full border border-border bg-background px-3 py-0.5 text-xs font-medium text-muted-foreground">{dayChip(at)}</span>
    </div>
  )
}

/**
 * Where the unread messages start: a pink hairline, "New", and the pink square at its start (one of the three places
 * the square shows).
 */
export function NewLine() {
  return (
    <div role="separator" aria-label="New messages" data-slot="new-line" className="flex items-center gap-2 px-4 py-1">
      <span data-slot="unread-marker" aria-hidden="true" className="size-1.5 shrink-0 bg-primary" />
      <span className="text-xs font-semibold text-primary">New</span>
      <span aria-hidden="true" className="h-px flex-1 bg-primary" />
    </div>
  )
}

/** Between the root of a thread and its replies. */
export function RepliesDivider({ count }: { count: number }) {
  return (
    <div role="separator" aria-label={replyCountLabel(count)} data-slot="replies-divider" className="flex items-center gap-3 px-4 py-2">
      <span className="text-xs font-medium text-muted-foreground">{replyCountLabel(count)}</span>
      <span aria-hidden="true" className="h-px flex-1 bg-border" />
    </div>
  )
}

const SYSTEM_TEXT: Record<Exclude<Message['kind'], 'message'>, string> = {
  pin: 'pinned a message',
  join: 'joined',
  leave: 'left',
}

/** A pin, join or leave: one muted line. The row of a call shows as a call row. */
export function SystemRow({ message }: { message: Message }) {
  const { people } = useMessageList()
  if (message.call) {
    return (
      <CallRow
        conversationId={message.conversationId}
        summary={message.call}
        author={people.byId.get(message.authorId)?.name ?? 'Someone'}
        time={
          <time dateTime={new Date(message.createdAt).toISOString()} title={fullTimestamp(message.createdAt)} className="shrink-0 text-xs text-muted-foreground">
            {messageTime(message.createdAt)}
          </time>
        }
      />
    )
  }
  if (message.kind === 'message') return null
  return (
    <div role="listitem" data-slot="system-message" data-kind={message.kind} className="px-4 py-1 text-xs text-muted-foreground">
      <span className="font-medium text-foreground/80">{people.byId.get(message.authorId)?.name ?? 'Someone'}</span> {SYSTEM_TEXT[message.kind]}
      <time dateTime={new Date(message.createdAt).toISOString()} title={fullTimestamp(message.createdAt)} className="ml-2">
        {messageTime(message.createdAt)}
      </time>
    </div>
  )
}

/**
 * A message of a person the user blocked: one muted line in its place, until "Show" asks for it. It keeps the row's
 * data attributes, so the arrow keys and jumps to the message still find it.
 */
export function BlockedMessageRow({ message, active, onShow }: { message: Message; active: boolean; onShow: () => void }) {
  return (
    <div
      role="listitem"
      tabIndex={active ? 0 : -1}
      data-slot="blocked-message"
      data-message-row=""
      data-message-id={message.id}
      className="mt-1 flex items-center gap-2 px-4 py-1 text-xs text-muted-foreground outline-none focus-visible:ring-2 focus-visible:ring-ring/50 focus-visible:ring-inset max-[899px]:px-3"
    >
      <span>Message from a person you blocked</span>
      <Button variant="link" size="xs" className="h-6 px-0 text-muted-foreground" onClick={onShow}>
        Show
      </Button>
    </div>
  )
}
