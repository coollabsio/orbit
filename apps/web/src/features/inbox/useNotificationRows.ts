import { useMemo } from 'react'
import { useQueries } from '@tanstack/react-query'
import { useLocation, useNavigate } from 'react-router'
import type { NotificationRecord } from '@orbit/api/generated/types.gen'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useMembers } from '@/features/workspaces/api'
import { usePageTree } from '@/features/docs/api/pages'
import { driveItemQuery } from '@/features/drive/api/items'
import { useDrives } from '@/features/drive/api/drives'
import { notificationPull, notificationTarget, useMarkNotificationRead } from '@/features/inbox/api'
import { useOpenPull } from '@/features/pulls/components/PullLink'

/** What a row needs to show and open notifications: the actors, the page titles and the read mutation, loaded once for the list. */
export function useNotificationRows(notifications: NotificationRecord[]) {
  const { workspace } = useWorkspace()
  const navigate = useNavigate()
  const location = useLocation()
  const openPull = useOpenPull()
  const members = useMembers(workspace.id)
  const pageTree = usePageTree(workspace.id, notifications.some((notification) => notification.page_id))
  const markRead = useMarkNotificationRead(workspace.id)
  // Drive notices carry ids only: the item's name and kind and the drive's name come from Drive.
  const driveNotices = notifications.filter((notification) => notification.kind === 'drive_shared')
  const driveItemIds = [...new Set(driveNotices.flatMap((notification) => notification.drive_item_id ?? []))]
  const driveItems = useQueries({ queries: driveItemIds.map((id) => ({ ...driveItemQuery(workspace.id, id) })) })
  const drives = useDrives(workspace.id, driveNotices.some((notification) => !notification.drive_item_id))
  const itemById = new Map(driveItemIds.flatMap((id, index) => (driveItems[index]?.data ? [[id, driveItems[index].data.item] as const] : [])))
  // one lookup for each row, not a search through every member and page
  const memberById = useMemo(() => new Map((members.data ?? []).map((member) => [member.id, member])), [members.data])
  const titleById = useMemo(() => new Map((pageTree.data ?? []).map((page) => [page.id, page.title])), [pageTree.data])
  return {
    actor: (notification: NotificationRecord) => memberById.get(notification.actor_user_id),
    pageTitle: (notification: NotificationRecord) => (notification.page_id ? titleById.get(notification.page_id) : undefined),
    /** The item or drive a Drive notice names, when it can still be opened. */
    driveSubject: (notification: NotificationRecord) =>
      notification.drive_item_id ? itemById.get(notification.drive_item_id)?.name : drives.data?.find((drive) => drive.id === notification.drive_id)?.name ?? undefined,
    markRead: (notification: NotificationRecord) => {
      if (!notification.read_at) markRead.mutate(notification.id)
    },
    /** Marks the notification read and opens what it is about. A task gets a way back to where the user was; a pull
     *  request opens over the current page. */
    open: (notification: NotificationRecord) => {
      if (!notification.read_at) markRead.mutate(notification.id)
      // a pull request opens over the page the reader is on
      const pull = notificationPull(notification)
      if (pull) {
        openPull(pull)
        return
      }
      const target = notificationTarget(notification, notification.drive_item_id ? itemById.get(notification.drive_item_id)?.kind : undefined)
      if (!target) return
      if (notification.page_id || notification.chat_conversation_id || notification.import_id || notification.kind === 'chat_reported' || notification.kind === 'drive_shared') {
        navigate(target)
        return
      }
      const params = new URLSearchParams({ redirect: `${location.pathname}${location.search}` })
      navigate(`${target}?${params}`)
    },
  }
}
