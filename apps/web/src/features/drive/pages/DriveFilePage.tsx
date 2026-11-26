import { useEffect, useMemo } from 'react'
import { Navigate, useLocation, useNavigate, useParams } from 'react-router'
import { Document as FileIcon } from 'reicon-react'
import type { DriveItem } from '@orbit/api/generated/types.gen'
import { EmptyState } from '@/components/common/EmptyState'
import { Spinner } from '@/components/ui/spinner'
import { useMembers } from '@/features/workspaces/api'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useDrives } from '../api/drives'
import { DEFAULT_SORT, recordView, useChildren, useItem } from '../api/items'
import { isDriveNotFound } from '../api/shared'
import { itemPath } from '../driveLib'
import { FileViewer } from '../viewers/FileViewer'

/** What the browser puts in the router state when it opens a file: the files of its list, in its order. */
export type FileRouteState = { siblings?: DriveItem[]; fromBrowser?: true } | null

const isReadyFile = (item: DriveItem) => item.kind === 'file' && item.status === 'ready'

/**
 * `/drive/file/:itemId`. The siblings come from the router state (the list the file was opened from); a link opened
 * cold uses the files of the item's folder in name order.
 */
export function DriveFilePage({ onShare }: { onShare?: (item: DriveItem) => void }) {
  const { itemId } = useParams()
  const { workspace } = useWorkspace()
  const location = useLocation()
  const navigate = useNavigate()
  const view = useItem(workspace.id, itemId)
  const drives = useDrives(workspace.id)
  const members = useMembers(workspace.id)
  const item = view.data?.item
  const routeState = location.state as FileRouteState
  const fromState = routeState?.siblings
  const fromBrowser = routeState?.fromBrowser === true
  const stateHasItem = Boolean(item && fromState?.some((sibling) => sibling.id === item.id))
  const children = useChildren(workspace.id, item?.drive_id, item?.parent_id ?? null, DEFAULT_SORT, Boolean(item) && !stateHasItem)
  const siblings = useMemo(() => {
    const list = stateHasItem ? fromState! : (children.data?.pages.flatMap((page) => page.items) ?? [])
    return list.filter(isReadyFile)
  }, [stateHasItem, fromState, children.data])

  useEffect(() => {
    if (item?.kind === 'file' && item.status === 'ready') void recordView(workspace.id, item.id)
  }, [workspace.id, item?.id, item?.kind, item?.status])

  if (view.isPending) return <Spinner className="m-auto text-muted-foreground" />
  if (view.isError || !item) {
    return (
      <EmptyState
        icon={FileIcon}
        title={isDriveNotFound(view.error) ? 'File not found' : 'File unavailable'}
        description={isDriveNotFound(view.error) ? 'It was deleted, or you cannot open it.' : 'The server could not load the file.'}
      />
    )
  }
  if (item.kind === 'folder') return <Navigate to={itemPath(item)} replace />
  if (item.status !== 'ready') return <EmptyState icon={FileIcon} title="File not ready" description="The upload has not finished." />

  const drive = drives.data?.find((candidate) => candidate.id === item.drive_id)
  const driveName = drive?.kind === 'personal' ? 'My Drive' : (drive?.name ?? 'Shared drive')
  const ownerName = drive?.kind === 'personal' ? (members.data?.find((member) => member.id === drive.owner_user_id)?.name ?? '') : driveName

  const close = () => {
    // The folder page is where the viewer was opened from: going back keeps its scroll, sort and selection.
    if (fromBrowser) void navigate(-1)
    else void navigate(item.parent_id ? `/drive/${item.drive_id}/${item.parent_id}` : `/drive/${item.drive_id}`, { replace: true })
  }
  // Replace, not push: ← and → do not pile up history, so Close still goes back to the folder.
  const go = (target: DriveItem) => void navigate(itemPath(target), { replace: true, state: { siblings, ...(fromBrowser ? { fromBrowser: true as const } : {}) } satisfies FileRouteState })

  return <FileViewer item={item} siblings={siblings} ownerName={ownerName} driveName={driveName} onNavigate={go} onClose={close} {...(onShare ? { onShare } : {})} />
}
