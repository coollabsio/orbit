import { useEffect, useMemo, useRef, useState } from 'react'
import { Navigate, useLocation, useNavigate } from 'react-router'
import { useQueryClient } from '@tanstack/react-query'
import type { DriveItem } from '@orbit/api/generated/types.gen'
import { queryKeys } from '@/api/queryKeys'
import { Spinner } from '@/components/ui/spinner'
import { useMembers } from '@/features/workspaces/api'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useDrives } from '../api/drives'
import { DEFAULT_SORT, recordView, useChildren, useItem } from '../api/items'
import { isDriveNotFound } from '../api/shared'
import { driveLabel, fileFromSearch, itemPath, ownerName, withFile } from '../driveLib'
import { FileViewer } from './FileViewer'

/** What the browser puts in the router state when it opens a file: the files of its list, in its order. */
export type FileRouteState = { siblings?: DriveItem[]; fromBrowser?: true } | null

const isReadyFile = (item: DriveItem) => item.kind === 'file' && item.status === 'ready'

type Shown = { itemId: string; state: FileRouteState }

/** The file of `?file=<id>` over the Drive page that opened it. Esc and Back close it; the page under it stays. */
export function DriveFileOverlay({ onShare }: { onShare?: (item: DriveItem) => void }) {
  const location = useLocation()
  const opened = fileFromSearch(location.search)
  // The last file stays rendered while the overlay animates out.
  const [shown, setShown] = useState<Shown | null>(null)
  if (opened && opened !== shown?.itemId) setShown({ itemId: opened, state: location.state as FileRouteState })
  if (!shown) return null
  return <OpenFile itemId={shown.itemId} routeState={shown.state} open={opened !== null} onClosed={() => setShown(null)} {...(onShare ? { onShare } : {})} />
}

/** The siblings come from the router state (the list the file was opened from); a link opened cold uses the files of the item's folder in name order. */
function OpenFile({ itemId, routeState, open, onClosed, onShare }: { itemId: string; routeState: FileRouteState; open: boolean; onClosed: () => void; onShare?: (item: DriveItem) => void }) {
  const { workspace } = useWorkspace()
  const queryClient = useQueryClient()
  const location = useLocation()
  const navigate = useNavigate()
  const view = useItem(workspace.id, itemId)
  const drives = useDrives(workspace.id)
  const members = useMembers(workspace.id)
  const fromState = routeState?.siblings
  const fromBrowser = routeState?.fromBrowser === true
  const known = fromState?.find((sibling) => sibling.id === itemId)
  // The list already has the item: the file shows at once, also when ← and → go to the next one.
  // A refetch that fails does not close it; only a file that is gone does.
  const missing = isDriveNotFound(view.error)
  const item = missing ? undefined : (view.data?.item ?? known)
  const children = useChildren(workspace.id, item?.drive_id, item?.parent_id ?? null, DEFAULT_SORT, Boolean(item) && !known)
  const siblings = useMemo(() => {
    const list = known ? fromState! : (children.data?.pages.flatMap((page) => page.items) ?? [])
    return list.filter(isReadyFile)
  }, [known, fromState, children.data])

  const ready = item?.kind === 'file' && item.status === 'ready'
  useEffect(() => {
    // Recent can be the page under the viewer: it shows the file that was just opened.
    if (ready) void recordView(workspace.id, itemId).then(() => queryClient.invalidateQueries({ queryKey: queryKeys.drive.recent(workspace.id) }))
  }, [queryClient, workspace.id, itemId, ready])

  // The link of a folder leads to the folder. It has no viewer, so no exit animation clears it.
  const isFolder = item?.kind === 'folder'
  useEffect(() => {
    if (isFolder && !open) onClosed()
  }, [isFolder, open, onClosed])
  // A second Esc before the first one's navigation has run must not go back twice.
  const closing = useRef(false)
  useEffect(() => {
    closing.current = false
  }, [itemId, open])

  if (isFolder) return open ? <Navigate to={itemPath(item)} replace /> : null

  const close = () => {
    if (!open || closing.current) return
    closing.current = true
    if (fromBrowser) void navigate(-1)
    else void navigate({ pathname: location.pathname, search: withFile(location.search, null) }, { replace: true })
  }
  // Replace, not push: ← and → do not pile up history, so Close still goes back to the page under the viewer.
  const go = (target: DriveItem) =>
    void navigate({ pathname: location.pathname, search: withFile(location.search, target.id) }, { replace: true, state: { siblings, ...(fromBrowser ? { fromBrowser: true as const } : {}) } satisfies FileRouteState })

  const frame = { open, onClose: close, onClosed }
  if (!item) {
    return (
      <FileViewer
        {...frame}
        notice={
          view.isPending ? (
            <Spinner className="m-auto text-white/70" aria-label="Loading the file" />
          ) : (
            <p role="alert" className="m-auto max-w-sm text-center text-sm text-white/80">
              {missing ? 'File not found. It was deleted, or you cannot open it.' : 'The server could not load the file.'}
            </p>
          )
        }
      />
    )
  }
  if (!ready) return <FileViewer {...frame} notice={<p className="m-auto text-sm text-white/80">The upload of this file has not finished.</p>} />

  return <FileViewer {...frame} item={item} siblings={siblings} ownerName={ownerName(drives.data, members.data, item)} driveName={driveLabel(drives.data, item.drive_id)} onNavigate={go} {...(onShare ? { onShare } : {})} />
}
