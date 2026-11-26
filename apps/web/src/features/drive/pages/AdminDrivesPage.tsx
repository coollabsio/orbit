import { useState } from 'react'
import { toast } from 'sonner'
import type { AdminDriveRecord, DriveOrphanRecord } from '@orbit/api/generated/types.gen'
import { SettingsCard } from '@/components/common/SettingsCard'
import { Modal } from '@/components/common/Modal'
import { confirmAction } from '@/components/common/confirmAction'
import { Button } from '@/components/ui/button'
import { DialogClose, DialogFooter } from '@/components/ui/dialog'
import { Spinner } from '@/components/ui/spinner'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { useCurrentUser } from '@/features/auth/api'
import { useCan } from '@/features/workspaces/permissions'
import { MemberPicker } from '@/features/chat/components/dialogs/MemberPicker'
import { pickablePeople } from '@/features/chat/components/dialogs/channelLib'
import { useTeamMembers } from '@/features/workspaces/api'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { formatBytes } from '@/lib/formatBytes'
import { useAdminDrives, useAdminSetMember, useDeleteOrphan, useOrphans, useTransferOrphan } from '../api/admin'
import { useDrives } from '../api/drives'
import { SharedDriveSettings } from '../components/SharedDriveSettings'
import { driveErrorMessage } from '../shareLib'

/** Moves a former member's files into the My Drive of one member, in a folder named after the former member. */
function TransferDialog({ orphan, onClose }: { orphan: DriveOrphanRecord; onClose: () => void }) {
  const { workspace } = useWorkspace()
  const members = useTeamMembers(workspace.id)
  const transfer = useTransferOrphan(workspace.id)
  const [chosen, setChosen] = useState<string[]>([])
  const people = pickablePeople(members.data ?? [], null, [orphan.owner_user_id])
  const target = chosen[0]

  const submit = () => {
    if (!target) return
    transfer.mutate(
      { driveId: orphan.drive_id, to: { user_id: target } },
      {
        onSuccess: () => {
          toast.success(`Moved the files of ${orphan.owner_name}`)
          onClose()
        },
        onError: (error) => toast.error(driveErrorMessage(error, 'The files were not moved.')),
      },
    )
  }

  return (
    <Modal title={`Transfer the files of ${orphan.owner_name}`} onClose={onClose} className="sm:max-w-md">
      <MemberPicker label="Transfer to" people={people} selectedIds={chosen} onChange={(ids) => setChosen(ids.slice(-1))} />
      <DialogFooter>
        <DialogClose render={<Button type="button" variant="outline" />}>Cancel</DialogClose>
        <Button type="button" disabled={!target || transfer.isPending} onClick={submit}>
          {transfer.isPending ? 'Transferring…' : 'Transfer'}
        </Button>
      </DialogFooter>
    </Modal>
  )
}

function SharedDrives({ onEdit }: { onEdit: (drive: AdminDriveRecord) => void }) {
  const { workspace } = useWorkspace()
  const drives = useAdminDrives(workspace.id)
  return (
    <SettingsCard
      title="Shared drives"
      description="Every shared drive of the workspace. You change a drive's settings and members here; to see its files you must be a member."
      flush
    >
      {drives.isPending ? <Spinner className="m-6 text-muted-foreground" /> : null}
      {drives.isError ? <p role="alert" className="p-4 text-sm text-destructive">The drives could not be loaded.</p> : null}
      {drives.data && drives.data.items.length === 0 ? <p className="p-4 text-sm text-muted-foreground">No shared drives yet.</p> : null}
      {drives.data && drives.data.items.length > 0 ? (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Name</TableHead>
              <TableHead className="w-24">Members</TableHead>
              <TableHead className="w-28">Size</TableHead>
              <TableHead className="w-20" />
            </TableRow>
          </TableHeader>
          <TableBody>
            {drives.data.items.map((drive) => (
              <TableRow key={drive.id}>
                <TableCell className="font-medium">{drive.name ?? 'Shared drive'}</TableCell>
                <TableCell>{drive.members}</TableCell>
                <TableCell>{formatBytes(drive.byte_size)}</TableCell>
                <TableCell className="text-right">
                  <Button type="button" variant="ghost" size="sm" aria-label={`Edit ${drive.name ?? 'shared drive'}`} onClick={() => onEdit(drive)}>
                    Edit
                  </Button>
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      ) : null}
    </SettingsCard>
  )
}

function Orphans() {
  const { workspace } = useWorkspace()
  const orphans = useOrphans(workspace.id)
  const remove = useDeleteOrphan(workspace.id)
  const [transferring, setTransferring] = useState<DriveOrphanRecord | null>(null)

  const del = async (orphan: DriveOrphanRecord) => {
    const ok = await confirmAction({
      title: `Delete the files of ${orphan.owner_name}?`,
      description: 'Their My Drive and everything in it is deleted for good. This cannot be undone.',
      confirmLabel: 'Delete files',
      danger: true,
    })
    if (!ok) return
    remove.mutate(orphan.drive_id, {
      onSuccess: () => toast.success(`Deleted the files of ${orphan.owner_name}`),
      onError: (error) => toast.error(driveErrorMessage(error, 'The files were not deleted.')),
    })
  }

  return (
    <SettingsCard
      title="Files of former members"
      description="The My Drive of people who left the workspace. It counts against the storage quota until you move its files to a member or delete them."
      flush
    >
      {orphans.isPending ? <Spinner className="m-6 text-muted-foreground" /> : null}
      {orphans.isError ? <p role="alert" className="p-4 text-sm text-destructive">The files could not be loaded.</p> : null}
      {orphans.data && orphans.data.items.length === 0 ? <p className="p-4 text-sm text-muted-foreground">No files of former members.</p> : null}
      {orphans.data && orphans.data.items.length > 0 ? (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Former member</TableHead>
              <TableHead className="w-28">Size</TableHead>
              <TableHead className="w-56" />
            </TableRow>
          </TableHeader>
          <TableBody>
            {orphans.data.items.map((orphan) => (
              <TableRow key={orphan.drive_id}>
                <TableCell>
                  <span className="font-medium">{orphan.owner_name}</span>
                  <span className="ml-2 text-muted-foreground">{orphan.owner_email}</span>
                </TableCell>
                <TableCell>{formatBytes(orphan.byte_size)}</TableCell>
                <TableCell className="space-x-1 text-right">
                  <Button type="button" variant="outline" size="sm" aria-label={`Transfer files of ${orphan.owner_name}`} onClick={() => setTransferring(orphan)}>
                    Transfer
                  </Button>
                  <Button type="button" variant="destructive" size="sm" disabled={remove.isPending} aria-label={`Delete files of ${orphan.owner_name}`} onClick={() => void del(orphan)}>
                    Delete
                  </Button>
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      ) : null}
      {transferring ? <TransferDialog orphan={transferring} onClose={() => setTransferring(null)} /> : null}
    </SettingsCard>
  )
}

/** Settings → Drive: the shared drives of the workspace and the files of people who left. */
export function AdminDrivesPage() {
  const allowed = useCan('roles.manage')
  if (!allowed) return <SettingsCard title="Drive"><p className="m-0 text-muted-foreground">Only workspace owners and administrators can manage drives.</p></SettingsCard>
  return <AdminDrives />
}

function AdminDrives() {
  const { workspace } = useWorkspace()
  const userId = useCurrentUser().data?.id
  const mine = useDrives(workspace.id)
  const join = useAdminSetMember(workspace.id)
  const [editing, setEditing] = useState<string | null>(null)

  // An admin changes a drive's settings in the same dialog a manager uses, which needs a membership: an admin who is
  // not a member joins as manager first (the spec lets admins add themselves).
  const edit = async (drive: AdminDriveRecord) => {
    const role = mine.data?.find((candidate) => candidate.id === drive.id)?.role
    if (role === 'manager') {
      setEditing(drive.id)
      return
    }
    if (!userId) return
    const ok = await confirmAction({
      title: `Join “${drive.name ?? 'this drive'}” as manager?`,
      description: 'To change the settings of a drive you must be one of its managers. You will also be able to open its files.',
      confirmLabel: 'Join as manager',
    })
    if (!ok) return
    join.mutate(
      { driveId: drive.id, userId, role: 'manager' },
      { onSuccess: () => setEditing(drive.id), onError: (error) => toast.error(driveErrorMessage(error, 'You were not added to the drive.')) },
    )
  }

  return (
    <div className="flex flex-col gap-4">
      <SharedDrives onEdit={(drive) => void edit(drive)} />
      <Orphans />
      {editing ? <SharedDriveSettings key={editing} driveId={editing} onClose={() => setEditing(null)} /> : null}
    </div>
  )
}
