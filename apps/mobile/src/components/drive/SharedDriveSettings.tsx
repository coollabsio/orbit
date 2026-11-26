import { router } from 'expo-router'
import { useEffect, useRef, useState } from 'react'
import { Alert, ScrollView, View } from 'react-native'

import type { Drive, DriveMemberRoleBody } from '@orbit/api/generated/types.gen'

import { driveErrorMessage, drivePeople, heldProjectIds, memberRoleOptions, roleLabel } from '../../drive/shareLib'
import { useDriveMembers, useDrives, useRemoveMember, useSetMember, useTrashDrive, useUpdateDrive } from '../../hooks/drive'
import { useOrbit } from '../../orbit-context'
import { useMembers, useProjects } from '../../queries'
import { alpha, useTheme } from '../../theme'
import { Button, HeaderTitle, IconButton, Input, LabelTip, LoadingView, PaneHeader, SafeAreaView, Text } from '../../ui'
import { MemberPicker } from '../chat/ChannelSheets'
import { ConfirmDialog, type ConfirmRequest } from '../settings/Dialog'
import { InitialAvatar, Note, Select, SettingsCard } from '../settings/Shell'

const NO_PROJECT = 'none'

const back = () => (router.canGoBack() ? router.back() : router.navigate('/drive'))

function General({ drive, manager }: { drive: Drive; manager: boolean }) {
  const projects = useProjects()
  const drives = useDrives()
  const update = useUpdateDrive()
  const [name, setName] = useState(drive.name ?? '')
  const [icon, setIcon] = useState(drive.icon ?? '')
  const [projectId, setProjectId] = useState(drive.project_id ?? NO_PROJECT)
  // A project links to one drive: the ones another drive holds stay in the list but cannot be picked.
  const held = heldProjectIds(drives.data ?? [], drive.id)
  const projectOptions = [
    { value: NO_PROJECT, label: 'No project', disabled: false },
    ...(projects.data ?? []).map((project) => ({ value: project.id, label: held.has(project.id) ? `${project.name} (linked to another drive)` : project.name, disabled: held.has(project.id) })),
  ]
  const dirty = name.trim() !== (drive.name ?? '') || icon.trim() !== (drive.icon ?? '') || projectId !== (drive.project_id ?? NO_PROJECT)
  // The drive reloads after a change (and after a version conflict). Edits that are still unsaved stay; a form with no
  // edits follows the new values.
  const baseline = useRef({ name: drive.name ?? '', icon: drive.icon ?? '', projectId: drive.project_id ?? NO_PROJECT })
  useEffect(() => {
    const next = { name: drive.name ?? '', icon: drive.icon ?? '', projectId: drive.project_id ?? NO_PROJECT }
    const before = baseline.current
    baseline.current = next
    setName((current) => (current.trim() === before.name ? next.name : current))
    setIcon((current) => (current.trim() === before.icon ? next.icon : current))
    setProjectId((current) => (current === before.projectId ? next.projectId : current))
  }, [drive.name, drive.icon, drive.project_id])

  const save = () => {
    if (!dirty || !name.trim() || update.isPending) return
    update.mutate(
      { driveId: drive.id, expected_version: drive.version, name: name.trim(), icon: icon.trim() || null, project_id: projectId === NO_PROJECT ? null : projectId },
      { onSuccess: () => Alert.alert('Drive saved') },
    )
  }

  return (
    <SettingsCard title="Drive" description="The name and icon show in the sidebar. A linked project gives everyone who can see it the editor role on every file.">
      <View className="gap-3">
        <Input label="Name" value={name} maxLength={100} editable={manager && !update.isPending} onChangeText={setName} />
        <Input label="Icon" help="One emoji or a few characters. Leave it empty for the folder icon." value={icon} maxLength={8} editable={manager && !update.isPending} onChangeText={setIcon} />
        <View className="gap-1.5">
          <LabelTip label="Linked project" text="A project links to at most one shared drive." />
          <Select label="Linked project" value={projectId} options={projectOptions} disabled={!manager || update.isPending} onChange={setProjectId} />
        </View>
        {update.isError ? <Text className="text-[12px] text-destructive">{driveErrorMessage(update.error, 'The drive was not saved. Reload and try again.')}</Text> : null}
        {manager ? <Button label={update.isPending ? 'Saving…' : 'Save'} disabled={!dirty || !name.trim() || update.isPending} onPress={save} /> : null}
      </View>
    </SettingsCard>
  )
}

function Members({ drive, manager }: { drive: Drive; manager: boolean }) {
  const { user } = useOrbit()
  const list = useDriveMembers(drive.id)
  const team = useMembers()
  const setMember = useSetMember()
  const removeMember = useRemoveMember()
  const [chosen, setChosen] = useState<string[]>([])
  const [role, setRole] = useState<DriveMemberRoleBody>('editor')
  const [error, setError] = useState<string | null>(null)
  const roles = memberRoleOptions(drive.role)
  const roleOptions = roles.map((value) => ({ value, label: roleLabel(value) }))
  const person = new Map((team.data ?? []).map((member) => [member.user_id, member]))
  const present = list.data ?? []
  const people = drivePeople(team.data ?? [], user.id, present.map((member) => member.user_id))
  const busy = setMember.isPending || removeMember.isPending
  const nameOf = (userId: string) => person.get(userId)?.display_name ?? 'Former member'
  const fail = (reason: unknown, fallback: string) => setError(driveErrorMessage(reason, fallback))

  const add = async () => {
    setError(null)
    const failed: string[] = []
    for (const userId of chosen) {
      try {
        await setMember.mutateAsync({ driveId: drive.id, userId, role })
      } catch (reason) {
        failed.push(userId)
        fail(reason, 'The member was not added. Try again.')
      }
    }
    setChosen(failed)
  }

  return (
    <SettingsCard title="Members" description="Members open every file in the drive. Managers also change the settings, the members and delete the drive.">
      <View className="gap-4">
        {list.isPending ? <Note loading>Loading members…</Note> : null}
        <View className="gap-1">
          {present.map((member) => (
            <View key={member.user_id} className="min-h-11 flex-row items-center gap-2.5">
              <InitialAvatar name={nameOf(member.user_id)} size={28} />
              <Text numberOfLines={1} className="min-w-0 flex-1 text-[14px]">
                {nameOf(member.user_id)}
              </Text>
              {manager ? (
                <>
                  <View className="w-32">
                    <Select
                      size="sm"
                      label={`Role of ${nameOf(member.user_id)}`}
                      value={member.role as DriveMemberRoleBody}
                      options={roleOptions}
                      disabled={busy}
                      onChange={(next) => {
                        setError(null)
                        setMember.mutate({ driveId: drive.id, userId: member.user_id, role: next }, { onError: (reason) => fail(reason, 'The role was not changed.') })
                      }}
                    />
                  </View>
                  <IconButton
                    icon="x"
                    label={`Remove ${nameOf(member.user_id)}`}
                    disabled={busy}
                    onPress={() => {
                      setError(null)
                      removeMember.mutate(
                        { driveId: drive.id, userId: member.user_id },
                        // Removing yourself ends your access to the drive (unless a project still gives it): leave it.
                        { onSuccess: () => (member.user_id === user.id ? router.replace('/drive') : undefined), onError: (reason) => fail(reason, 'The member was not removed.') },
                      )
                    }}
                  />
                </>
              ) : (
                <Text className="text-[12px] text-muted-foreground">{roleLabel(member.role)}</Text>
              )}
            </View>
          ))}
        </View>
        {manager ? (
          <View className="gap-3">
            <Text className="font-noto-medium text-[14px]">Add people</Text>
            <MemberPicker people={people} selectedIds={chosen} onChange={setChosen} />
            <View className="flex-row items-center gap-2">
              <View className="w-40">
                <Select label="Role for new members" value={role} options={roleOptions} onChange={setRole} />
              </View>
              <Button label="Add" disabled={chosen.length === 0 || busy} onPress={() => void add()} />
            </View>
          </View>
        ) : null}
        {error ? <Text className="text-[12px] text-destructive">{error}</Text> : null}
      </View>
    </SettingsCard>
  )
}

/**
 * A shared drive's name, icon, linked project and members, and its deletion (the web's `SharedDriveSettings`). Only a
 * manager changes them; anyone else reads them.
 */
export function SharedDriveSettings({ driveId }: { driveId: string }) {
  const { colors } = useTheme()
  const drives = useDrives()
  const trash = useTrashDrive()
  const [confirm, setConfirm] = useState<ConfirmRequest | null>(null)
  const drive = drives.data?.find((candidate) => candidate.id === driveId)
  const manager = drive?.role === 'manager'

  const askDelete = () => {
    if (!drive) return
    setConfirm({
      title: `Delete “${drive.name ?? 'this drive'}”?`,
      description: 'The drive disappears for everyone now. It and all its files are deleted for good after 30 days, and they cannot be restored.',
      confirmLabel: 'Delete drive',
      danger: true,
      onConfirm: () =>
        // `drive.version` is the version this screen shows; a change since then answers a conflict and the drive reloads
        trash.mutate(
          { driveId: drive.id, version: drive.version },
          {
            onSuccess: () => router.replace('/drive'),
            onError: (reason) => Alert.alert(driveErrorMessage(reason, 'The drive was not deleted.'), 'If the drive changed, it was reloaded: try Delete drive again.'),
          },
        ),
    })
  }

  return (
    <SafeAreaView edges={['left', 'right']} className="flex-1 bg-background">
      <PaneHeader className="min-h-12 px-3">
        <IconButton icon="back" label="Back" color={alpha(colors.mutedForeground, 0.7)} onPress={back} />
        <HeaderTitle>{drive?.name ? `${drive.name} settings` : 'Shared drive settings'}</HeaderTitle>
      </PaneHeader>
      {drives.isPending ? <LoadingView /> : null}
      {!drives.isPending && !drive ? (
        <View className="p-4">
          <Note>This drive was not found, or you cannot open it.</Note>
        </View>
      ) : null}
      {drive ? (
        <ScrollView keyboardShouldPersistTaps="handled" contentContainerClassName="gap-4 p-4 pb-8">
          <General key={drive.id} drive={drive} manager={manager} />
          <Members drive={drive} manager={manager} />
          {manager ? (
            <SettingsCard title="Delete drive" description="Deletes the drive and all its files for good after 30 days. A deleted drive cannot be restored, and its linked project is free for another drive at once.">
              <Button label="Delete drive" variant="destructive" disabled={trash.isPending} onPress={askDelete} />
            </SettingsCard>
          ) : null}
        </ScrollView>
      ) : null}
      <ConfirmDialog request={confirm} onClose={() => setConfirm(null)} />
    </SafeAreaView>
  )
}
