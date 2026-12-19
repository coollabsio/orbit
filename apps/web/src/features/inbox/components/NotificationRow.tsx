import { Check, Import } from 'reicon-react'
import type { NotificationRecord } from '@orbit/api/generated/types.gen'
import { Avatar, AvatarFallback } from '@/components/ui/avatar'
import { Button } from '@/components/ui/button'
import { Tip } from '@/components/common/Tip'
import { ProfileTrigger } from '@/components/common/ProfileTrigger'
import { relativeTime } from '@/lib/format'
import { ProviderMark } from '@/components/common/icons/ProviderMark'
import { notificationCopy, notificationLine, notificationTaskStatus } from '@/features/inbox/api'
import { TaskStatusIcon } from '@/features/tasks/components/TaskStatusIcon'
import { OrbitAvatar } from '@/features/chat/components/messages/BotAvatar'
import type { useNotificationRows } from '@/features/inbox/useNotificationRows'

type Rows = ReturnType<typeof useNotificationRows>

/** One notification: unread dot, actor, what happened and when. On hover, an unread row offers "Mark as read". */
export function NotificationRow({ notification, rows, onOpen }: { notification: NotificationRecord; rows: Rows; /** After the row opens its target (the popover closes). */ onOpen?: () => void }) {
  const actor = rows.actor(notification)
  const copy = notificationCopy(notification, rows.pageTitle(notification), actor?.name)
  const unread = !notification.read_at
  const status = notificationTaskStatus(notification)
  return (
    // the avatar and the read button are beside the row button, not inside it: a button cannot hold another one
    <div data-slot="notification-row" data-unread={unread || undefined} className="group/row relative">
      <Button
        variant="ghost"
        className="h-auto min-h-14 w-full min-w-0 justify-start gap-2.5 rounded-none border-x-0 border-t-0 border-b-border px-3 py-1.5 text-left font-normal"
        onClick={() => {
          rows.open(notification)
          onOpen?.()
        }}
      >
        <span className="flex w-2 shrink-0 justify-center">
          {unread ? <span className="size-2 shrink-0 rounded-full bg-primary" /> : null}
        </span>
        <span aria-hidden="true" className="size-7 shrink-0" />
        <span className="flex min-w-0 flex-1 flex-col gap-0.5">
          <span className="flex min-w-0 items-center gap-1.5">
            {/* the task's status now: a done task's notice reads muted */}
            {status ? (
              <span role="img" aria-label={`Status: ${status.name}`} title={status.name} className="flex shrink-0">
                <TaskStatusIcon status={status} size={12} />
              </span>
            ) : null}
            <span
              className="truncate text-[0.8125rem] text-foreground data-done:text-muted-foreground data-unread:font-semibold"
              data-unread={unread || undefined}
              data-done={status?.done || undefined}
            >
              {copy.title}
            </span>
          </span>
          <span className="truncate text-xs text-muted-foreground/70">{notificationLine(notification, copy.body, actor?.name)}</span>
        </span>
        <span
          className="shrink-0 text-xs text-muted-foreground/70 tabular-nums transition-opacity duration-100 group-has-[[data-slot=notification-read]:focus-visible]/row:opacity-0 data-unread:hover-fine:group-hover/row:opacity-0"
          data-unread={unread || undefined}
        >
          {relativeTime(notification.created_at)}
        </span>
      </Button>
      {/* over the spacer: 12px padding, the 8px unread column and the 10px gap; an import notice is the user's own */}
      {notification.import_id ? (
        <span aria-hidden="true" className="pointer-events-none absolute top-1/2 left-[30px] flex size-7 -translate-y-1/2 items-center justify-center rounded-full bg-muted">
          <Import className="size-4 text-muted-foreground" />
        </span>
      ) : notification.kind === 'assistant' ? (
        // the member's own automation: Orbit's mark, not their own avatar
        <span aria-hidden="true" className="pointer-events-none absolute top-1/2 left-[30px] flex -translate-y-1/2">
          <OrbitAvatar size={28} />
        </span>
      ) : notification.kind.startsWith('github_') && notification.actor_user_id === notification.recipient_user_id ? (
        // who acted on GitHub has no Orbit account: the GitHub mark, not the reader's own avatar
        <span aria-hidden="true" className="pointer-events-none absolute top-1/2 left-[30px] flex size-7 -translate-y-1/2 items-center justify-center rounded-full bg-muted text-foreground [&_svg]:size-4">
          <ProviderMark provider="github" />
        </span>
      ) : (
        <ProfileTrigger userId={actor?.id} name={actor?.name ?? 'Unknown'} kind="avatar" className="absolute top-1/2 left-[30px] flex -translate-y-1/2">
          <Avatar className="size-7">
            <AvatarFallback>{(actor?.name ?? '?').charAt(0).toUpperCase()}</AvatarFallback>
          </Avatar>
        </ProfileTrigger>
      )}
      {/* over the time on hover: a pointer that reaches the row can clear it without opening it; touch opens or marks all */}
      {unread ? (
        <Tip label="Mark as read">
          <Button
            data-slot="notification-read"
            variant="ghost"
            size="icon-xs"
            aria-label="Mark as read"
            className="absolute top-1/2 right-2.5 -translate-y-1/2 pointer-events-none opacity-0 transition-opacity duration-100 focus-visible:pointer-events-auto focus-visible:opacity-100 hover-fine:group-hover/row:pointer-events-auto hover-fine:group-hover/row:opacity-100"
            onClick={() => rows.markRead(notification)}
          >
            <Check />
          </Button>
        </Tip>
      ) : null}
    </div>
  )
}
