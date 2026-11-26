import { Navigate, useParams } from 'react-router'
import { Folder } from 'reicon-react'
import { EmptyState } from '@/components/common/EmptyState'
import { Pane } from '@/components/common/Pane'
import { Spinner } from '@/components/ui/spinner'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { isDriveNotFound } from '../api/shared'
import { useItem } from '../api/items'
import { useDrives } from '../api/drives'
import { DriveBrowser, type DriveSource } from '../components/DriveBrowser'
import { DriveSidebar } from '../components/DriveSidebar'
import { UploadTray } from '../components/UploadTray'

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

/** A notification link (`/drive/folder/:id`): opens the folder in its drive. */
function FolderRedirect({ folderId }: { folderId: string }) {
  const { workspace } = useWorkspace()
  const item = useItem(workspace.id, folderId)
  if (item.isPending) return <Spinner className="m-auto text-muted-foreground" />
  if (item.isError) {
    return (
      <EmptyState
        icon={Folder}
        title={isDriveNotFound(item.error) ? 'Folder not found' : 'Folder unavailable'}
        description={isDriveNotFound(item.error) ? 'It was deleted, or you cannot open it.' : 'The server could not load the folder.'}
      />
    )
  }
  if (item.data.item.kind !== 'folder') return <Navigate to={`/drive/file/${folderId}`} replace />
  return <Navigate to={`/drive/${item.data.item.drive_id}/${folderId}`} replace />
}

/** The browser of a view that needs the personal drive's id (My Drive, the trash without a drive). */
function PersonalBrowser({ kind }: { kind: 'folder' | 'trash' }) {
  const { workspace } = useWorkspace()
  const drives = useDrives(workspace.id)
  if (drives.isPending) return <Spinner className="m-auto text-muted-foreground" />
  const personal = drives.data?.find((drive) => drive.kind === 'personal')
  if (!personal) return <EmptyState icon={Folder} title="Drive unavailable" description="Your drive could not be loaded." />
  return <DriveBrowser key={`${kind}/${personal.id}`} source={{ kind, driveId: personal.id }} />
}

/**
 * Drive: the list is in the app sidebar and the main pane shows the open view. File viewers (`file`) land later.
 */
export function DrivePage({ view = 'mine' }: { view?: DriveView }) {
  const { folderId, driveId } = useParams()
  const { workspace } = useWorkspace()
  let body
  if (view === 'folder' && folderId) body = <FolderRedirect folderId={folderId} />
  else if (view === 'mine') body = <PersonalBrowser key="mine" kind="folder" />
  else if (view === 'drive' && driveId) body = <DriveBrowser key={`${driveId}/${folderId ?? ""}`} source={{ kind: 'folder', driveId, ...(folderId ? { folderId } : {}) } satisfies DriveSource} />
  else if (view === 'trash') body = driveId ? <DriveBrowser key={driveId} source={{ kind: 'trash', driveId }} /> : <PersonalBrowser key="trash" kind="trash" />
  else if (view === 'shared' || view === 'recent' || view === 'starred') body = <DriveBrowser key={view} source={{ kind: view }} />
  else body = <EmptyState icon={Folder} title={TITLES[view]} />
  return (
    <>
      <DriveSidebar />
      <Pane data-view={view}>{body}</Pane>
      <UploadTray workspaceId={workspace.id} />
    </>
  )
}
