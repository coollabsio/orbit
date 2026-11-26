import { router } from 'expo-router'
import { useState } from 'react'
import { Alert, View } from 'react-native'

import type { AdminDriveRecord, DriveOrphanRecord } from '@orbit/api/generated/types.gen'

import { MemberPicker } from '../../../components/chat/ChannelSheets'
import { ConfirmDialog, type ConfirmRequest, Dialog } from '../../../components/settings/Dialog'
import { Note, RowIcon, RowText, SettingsCard, SettingsRow, SettingsShell, SmallOutlineButton, WORKSPACE_NAV } from '../../../components/settings/Shell'
import { formatBytes } from '../../../drive/driveLib'
import { driveErrorMessage, drivePeople } from '../../../drive/shareLib'
import { useAdminDrives, useAdminSetMember, useDeleteOrphan, useDrives, useOrphans, useTransferOrphan } from '../../../hooks/drive'
import { useOrbit } from '../../../orbit-context'
import { useMembers } from '../../../queries'
import { Button } from '../../../ui'

/** Moves a former member's files into the My Drive of one member, in a folder named after the former member. */
function TransferDialog({ orphan, onClose }: { orphan: DriveOrphanRecord | null; onClose: () => void }) {
  const members = useMembers()
  const transfer = useTransferOrphan()
  const [chosen, setChosen] = useState<string[]>([])
  const people = drivePeople(members.data ?? [], null, orphan ? [orphan.owner_user_id] : [])
  const target = chosen[0]
  const close = () => {
    setChosen([])
    onClose()
  }
  const submit = () => {
    if (!orphan || !target) return
    transfer.mutate(
      { driveId: orphan.drive_id, to: { user_id: target } },
      {
        onSuccess: () => {
          Alert.alert(`Moved the files of ${orphan.owner_name}`)
          close()
        },
        onError: (error) => Alert.alert(driveErrorMessage(error, 'The files were not moved.')),
      },
    )
  }
  return (
    <Dialog
      visible={orphan !== null}
      title={`Transfer the files of ${orphan?.owner_name ?? ''}`}
      description="They go into the My Drive of the member you pick, in a folder named after the former member."
      onClose={close}
      footer={
        <>
          <Button label="Cancel" variant="outline" onPress={close} />
          <Button label={transfer.isPending ? 'Transferring…' : 'Transfer'} disabled={!target || transfer.isPending} onPress={submit} />
        </>
      }
    >
      <MemberPicker people={people} selectedIds={chosen} onChange={(ids) => setChosen(ids.slice(-1))} />
    </Dialog>
  )
}

function SharedDrives({ onEdit }: { onEdit: (drive: AdminDriveRecord) => void }) {
  const drives = useAdminDrives()
  return (
    <SettingsCard title="Shared drives" description="Every shared drive of the workspace. You change a drive's settings and members here; to see its files you must be a member." flush>
      {drives.isPending ? <View className="p-4"><Note loading>Loading drives…</Note></View> : null}
      {drives.isError ? <View className="p-4"><Note error>The drives could not be loaded.</Note></View> : null}
      {drives.data && drives.data.items.length === 0 ? <View className="p-4"><Note>No shared drives yet.</Note></View> : null}
      {drives.data?.items.map((drive, index) => (
        <SettingsRow key={drive.id} first={index === 0}>
          <RowIcon icon="folderCloud" />
          <RowText title={drive.name ?? 'Shared drive'} subtitle={`${drive.members} ${drive.members === 1 ? 'member' : 'members'} · ${formatBytes(drive.byte_size)}`} />
          <SmallOutlineButton label="Edit" accessibilityLabel={`Edit ${drive.name ?? 'shared drive'}`} onPress={() => onEdit(drive)} />
        </SettingsRow>
      ))}
    </SettingsCard>
  )
}

function Orphans({ confirmAction }: { confirmAction: (request: ConfirmRequest) => void }) {
  const orphans = useOrphans()
  const remove = useDeleteOrphan()
  const [transferring, setTransferring] = useState<DriveOrphanRecord | null>(null)

  const del = (orphan: DriveOrphanRecord) =>
    !remove.isPending &&
    confirmAction({
      title: `Delete the files of ${orphan.owner_name}?`,
      description: 'Their My Drive and everything in it is deleted for good. This cannot be undone.',
      confirmLabel: 'Delete files',
      danger: true,
      onConfirm: () =>
        remove.mutate(orphan.drive_id, {
          onSuccess: () => Alert.alert(`Deleted the files of ${orphan.owner_name}`),
          onError: (error) => Alert.alert(driveErrorMessage(error, 'The files were not deleted.')),
        }),
    })

  return (
    <SettingsCard
      title="Files of former members"
      description="The My Drive of people who left the workspace. It counts against the storage quota until you move its files to a member or delete them."
      flush
    >
      {orphans.isPending ? <View className="p-4"><Note loading>Loading files…</Note></View> : null}
      {orphans.isError ? <View className="p-4"><Note error>The files could not be loaded.</Note></View> : null}
      {orphans.data && orphans.data.items.length === 0 ? <View className="p-4"><Note>No files of former members.</Note></View> : null}
      {orphans.data?.items.map((orphan, index) => (
        <SettingsRow key={orphan.drive_id} first={index === 0}>
          <RowText title={orphan.owner_name} subtitle={`${orphan.owner_email} · ${formatBytes(orphan.byte_size)}`} />
          <SmallOutlineButton label="Transfer" accessibilityLabel={`Transfer files of ${orphan.owner_name}`} onPress={() => setTransferring(orphan)} />
          <SmallOutlineButton label="Delete" accessibilityLabel={`Delete files of ${orphan.owner_name}`} onPress={() => void del(orphan)} />
        </SettingsRow>
      ))}
      <TransferDialog orphan={transferring} onClose={() => setTransferring(null)} />
    </SettingsCard>
  )
}

/** Settings → Drive: the shared drives of the workspace and the files of people who left (the web's `AdminDrivesPage`). */
export default function DrivesScreen() {
  const { workspace, user } = useOrbit()
  const allowed = workspace.permissions.includes('roles.manage')
  const mine = useDrives(allowed)
  const join = useAdminSetMember()
  const [confirm, setConfirm] = useState<ConfirmRequest | null>(null)

  if (!allowed) {
    return (
      <SettingsShell title="Settings" nav={WORKSPACE_NAV}>
        <SettingsCard title="Drive">
          <Note>Only workspace owners and administrators can manage drives.</Note>
        </SettingsCard>
      </SettingsShell>
    )
  }

  const open = (driveId: string) => router.push(`/drive/settings/${driveId}`)
  // An admin changes a drive's settings in the screen a manager uses, which needs a membership: an admin who is not a
  // member joins as manager first (the spec lets admins add themselves).
  const edit = (drive: AdminDriveRecord) => {
    if (mine.data?.find((candidate) => candidate.id === drive.id)?.role === 'manager') return open(drive.id)
    setConfirm({
      title: `Join “${drive.name ?? 'this drive'}” as manager?`,
      description: 'To change the settings of a drive you must be one of its managers. You will also be able to open its files.',
      confirmLabel: 'Join as manager',
      onConfirm: () => {
        // the drives list must show the new membership before the settings screen reads it
        join.mutateAsync({ driveId: drive.id, userId: user.id, role: 'manager' }).then(
          async () => {
            await mine.refetch()
            open(drive.id)
          },
          (error: unknown) => Alert.alert(driveErrorMessage(error, 'You were not added to the drive.')),
        )
      },
    })
  }

  return (
    <SettingsShell title="Settings" nav={WORKSPACE_NAV} onRefresh={() => mine.refetch()}>
      <SharedDrives onEdit={edit} />
      <Orphans confirmAction={setConfirm} />
      <ConfirmDialog request={confirm} onClose={() => setConfirm(null)} />
    </SettingsShell>
  )
}
