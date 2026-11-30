import { useState } from 'react'
import { useNavigate } from 'react-router'
import { toast } from 'sonner'
import { FolderAdd } from 'reicon-react'
import type { DriveSaveSource } from '@orbit/api/generated/types.gen'
import { Button } from '@/components/ui/button'
import { Tip } from '@/components/common/Tip'
import { useIsGuest } from '@/features/workspaces/permissions'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useDrives } from '../api/drives'
import { useSaveToDrive } from '../api/save'
import { saveErrorMessage } from '../shareLib'
import { FolderPicker } from './FolderPicker'

const MY_DRIVE = 'My Drive'

/**
 * A "Save to Drive" button for a file Orbit holds. It asks for a drive (My Drive first) and a folder, saves the file
 * there and toasts with a link to it. Nothing shows for a guest, who has no Drive.
 */
export function SaveToDriveAction({ source, label = 'Save to Drive', iconOnly = false, className }: { source: DriveSaveSource; label?: string; iconOnly?: boolean; className?: string }) {
  const guest = useIsGuest()
  const { workspace } = useWorkspace()
  const navigate = useNavigate()
  const drives = useDrives(workspace.id, !guest)
  const save = useSaveToDrive(workspace.id)
  const [open, setOpen] = useState(false)
  const [driveId, setDriveId] = useState<string | null>(null)
  if (guest) return null

  // The drives the caller may put files in: their own, and the shared ones where they edit.
  const targets = (drives.data ?? []).filter((drive) => drive.kind === 'personal' || drive.role === 'manager' || drive.role === 'editor')
  const nameOf = (drive: { kind: string; name: string | null }) => (drive.kind === 'personal' ? MY_DRIVE : (drive.name ?? 'Shared drive'))
  const current = targets.find((drive) => drive.id === driveId) ?? targets[0]

  const pick = async (parentId: string | null) => {
    if (!current) return
    setOpen(false)
    try {
      const item = await save.mutateAsync({ drive_id: current.id, parent_id: parentId, source })
      toast.success('Saved to Drive', { action: { label: 'Open', onClick: () => void navigate(`/drive/file/${item.id}`) } })
    } catch (error) {
      toast.error(saveErrorMessage(error))
    }
  }

  const button = (
    <Button type="button" variant={iconOnly ? 'ghost' : 'outline'} size={iconOnly ? 'icon-sm' : 'sm'} className={className} disabled={save.isPending || !current} aria-label={label} title={current ? undefined : drives.isError ? 'Your drives could not be loaded' : 'Loading your drives…'} onClick={() => setOpen(true)}>
      <FolderAdd />
      {iconOnly ? null : label}
    </Button>
  )
  return (
    <>
      {iconOnly ? <Tip label={label}>{button}</Tip> : button}
      {open && current ? (
        <FolderPicker
          title="Save to Drive"
          confirmLabel="Save here"
          driveId={current.id}
          driveName={nameOf(current)}
          exclude={new Set()}
          drives={targets.map((drive) => ({ id: drive.id, name: nameOf(drive) }))}
          onDriveChange={setDriveId}
          onPick={(parentId) => void pick(parentId)}
          onClose={() => setOpen(false)}
        />
      ) : null}
    </>
  )
}
