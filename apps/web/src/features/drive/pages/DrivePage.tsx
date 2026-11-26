import { Navigate, useParams } from 'react-router'
import { Folder } from 'reicon-react'
import { EmptyState } from '@/components/common/EmptyState'
import { Pane } from '@/components/common/Pane'
import { Spinner } from '@/components/ui/spinner'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { isDriveNotFound } from '../api/shared'
import { useItem } from '../api/items'
import { DriveSidebar } from '../components/DriveSidebar'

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

/**
 * Drive: the list is in the app sidebar and the main pane shows the open view. Each view is a placeholder until
 * the file browser and the viewers land.
 */
export function DrivePage({ view = 'mine' }: { view?: DriveView }) {
  const { folderId } = useParams()
  const body =
    view === 'folder' && folderId ? (
      <FolderRedirect folderId={folderId} />
    ) : (
      <EmptyState icon={Folder} title={TITLES[view]} />
    )
  return (
    <>
      <DriveSidebar />
      <Pane data-view={view}>
        {body}
      </Pane>
    </>
  )
}
