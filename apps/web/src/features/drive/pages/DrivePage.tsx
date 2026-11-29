import { useState } from 'react'
import { Navigate, useParams } from 'react-router'
import { Document as FileIcon, Folder } from 'reicon-react'
import type { DriveItem } from '@orbit/api/generated/types.gen'
import { EmptyState } from '@/components/common/EmptyState'
import { Pane } from '@/components/common/Pane'
import { Spinner } from '@/components/ui/spinner'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { isDriveNotFound } from '../api/shared'
import { useItem } from '../api/items'
import { useDrives } from '../api/drives'
import { DriveBrowser, type DriveSource } from '../components/DriveBrowser'
import { DriveSidebar } from '../components/DriveSidebar'
import { ShareDialog } from '../components/ShareDialog'
import { SharedDriveSettings } from '../components/SharedDriveSettings'
import { DriveFileOverlay } from '../viewers/DriveFileOverlay'
import { itemPath, withFile } from '../driveLib'

export type DriveView = 'mine' | 'drive' | 'shared' | 'recent' | 'starred' | 'trash' | 'folder' | 'file'

const TITLES: Record<DriveView, string> = {
  mine: 'My Drive',
  drive: 'Shared drive',
  shared: 'Shared with me',
  recent: 'Recent',
  starred: 'Starred',
  trash: 'Trash',
  folder: 'Folder',
  file: 'File',
}

/**
 * A link to an item (`/drive/folder/:id` and `/drive/file/:id`, from a notification or a copied link): opens the folder
 * in its drive, or the file over its folder. A file in a drive the caller is not in opens over Shared with me.
 */
function ItemRedirect({ itemId, noun }: { itemId: string; noun: 'File' | 'Folder' }) {
  const { workspace } = useWorkspace()
  const view = useItem(workspace.id, itemId)
  const drives = useDrives(workspace.id)
  if (view.isPending || drives.isPending) return <Spinner className="m-auto text-muted-foreground" />
  if (view.isError) {
    return (
      <EmptyState
        icon={noun === 'File' ? FileIcon : Folder}
        title={isDriveNotFound(view.error) ? `${noun} not found` : `${noun} unavailable`}
        description={isDriveNotFound(view.error) ? 'It was deleted, or you cannot open it.' : `The server could not load the ${noun.toLowerCase()}.`}
      />
    )
  }
  const { item } = view.data
  if (item.kind === 'folder') return <Navigate to={itemPath(item)} replace />
  const inDrive = drives.data?.some((drive) => drive.id === item.drive_id)
  const under = !inDrive ? '/drive/shared' : item.parent_id ? `/drive/${item.drive_id}/${item.parent_id}` : `/drive/${item.drive_id}`
  return <Navigate to={{ pathname: under, search: withFile('', item.id) }} replace />
}

/** The browser of a view that needs the personal drive's id (My Drive, the trash without a drive). */
function PersonalBrowser({ kind, onShare }: { kind: 'folder' | 'trash'; onShare: (item: DriveItem) => void }) {
  const { workspace } = useWorkspace()
  const drives = useDrives(workspace.id)
  if (drives.isPending) return <Spinner className="m-auto text-muted-foreground" />
  const personal = drives.data?.find((drive) => drive.kind === 'personal')
  if (!personal) return <EmptyState icon={Folder} title="Drive unavailable" description="Your drive could not be loaded." />
  return <DriveBrowser key={`${kind}/${personal.id}`} source={{ kind, driveId: personal.id }} onShare={onShare} />
}

/**
 * Drive: the list is in the app sidebar and the main pane shows the open view. A file opens over it (`?file=<id>`).
 */
export function DrivePage({ view = 'mine' }: { view?: DriveView }) {
  const { folderId, driveId, itemId } = useParams()
  const [sharing, setSharing] = useState<DriveItem | null>(null)
  const [settingsDriveId, setSettingsDriveId] = useState<string | null>(null)
  let body
  if (view === 'folder' && folderId) body = <ItemRedirect itemId={folderId} noun="Folder" />
  else if (view === 'file' && itemId) body = <ItemRedirect itemId={itemId} noun="File" />
  else if (view === 'mine') body = <PersonalBrowser key="mine" kind="folder" onShare={setSharing} />
  else if (view === 'drive' && driveId) body = <DriveBrowser key={`${driveId}/${folderId ?? ""}`} source={{ kind: 'folder', driveId, ...(folderId ? { folderId } : {}) } satisfies DriveSource} onShare={setSharing} onSettings={setSettingsDriveId} />
  else if (view === 'trash') body = driveId ? <DriveBrowser key={driveId} source={{ kind: 'trash', driveId }} onShare={setSharing} /> : <PersonalBrowser key="trash" kind="trash" onShare={setSharing} />
  else if (view === 'shared' || view === 'recent' || view === 'starred') body = <DriveBrowser key={view} source={{ kind: view }} onShare={setSharing} />
  else body = <EmptyState icon={Folder} title={TITLES[view]} />
  return (
    <>
      <DriveSidebar onSettings={setSettingsDriveId} />
      <Pane data-view={view}>{body}</Pane>
      <DriveFileOverlay onShare={setSharing} />
      {sharing ? <ShareDialog key={sharing.id} item={sharing} onClose={() => setSharing(null)} /> : null}
      {settingsDriveId ? <SharedDriveSettings key={settingsDriveId} driveId={settingsDriveId} onClose={() => setSettingsDriveId(null)} /> : null}
    </>
  )
}
