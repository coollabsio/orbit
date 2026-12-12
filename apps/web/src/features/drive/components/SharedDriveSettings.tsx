import { useEffect, useId, useRef, useState } from 'react'
import { useNavigate } from 'react-router'
import { Xmark } from 'reicon-react'
import { toast } from 'sonner'
import { ApiProblem } from '@orbit/api/problem'
import type { Drive, DriveMember } from '@orbit/api/generated/types.gen'
import { Button } from '@/components/ui/button'
import { DialogClose, DialogFooter } from '@/components/ui/dialog'
import { Field, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Spinner } from '@/components/ui/spinner'
import { Modal } from '@/components/common/Modal'
import { InfoTip } from '@/components/common/InfoTip'
import { SettingsCard } from '@/components/common/SettingsCard'
import { UserAvatar } from '@/components/common/UserAvatar'
import { confirmAction } from '@/components/common/confirmAction'
import { useCurrentUser } from '@/features/auth/api'
import { MemberPicker } from '@/features/chat/components/dialogs/MemberPicker'
import { pickablePeople } from '@/features/chat/components/dialogs/channelLib'
import { useProjects } from '@/features/tasks/api/projects'
import { useTeamMembers } from '@/features/workspaces/api'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useDriveMembers, useDrives, useRemoveMember, useSetMember, useTrashDrive, useUpdateDrive } from '../api/drives'
import { driveErrorMessage, memberRoleOptions, roleLabel } from '../shareLib'
import { RoleSelect } from './RoleSelect'

const NO_PROJECT = 'none'

function General({ drive, manager }: { drive: Drive; manager: boolean }) {
  const { workspace } = useWorkspace()
  const projects = useProjects(workspace.id)
  const drives = useDrives(workspace.id)
  const update = useUpdateDrive(workspace.id)
  const [name, setName] = useState(drive.name ?? '')
  const [icon, setIcon] = useState(drive.icon ?? '')
  const [projectId, setProjectId] = useState(drive.project_id ?? NO_PROJECT)
  const nameId = useId()
  const iconId = useId()
  // A project links to one drive: the ones another drive holds stay in the list but cannot be picked.
  const held = new Set((drives.data ?? []).flatMap((other) => (other.id !== drive.id && other.project_id ? [other.project_id] : [])))
  const projectItems = [{ value: NO_PROJECT, label: 'No project' }, ...(projects.data ?? []).map((project) => ({ value: project.id, label: held.has(project.id) ? `${project.name} (linked to another drive)` : project.name }))]
  const dirty = name.trim() !== (drive.name ?? '') || icon.trim() !== (drive.icon ?? '') || projectId !== (drive.project_id ?? NO_PROJECT)
  // The drive reloads after a change (and after a version conflict). Edits that are still unsaved stay; a form
  // with no edits follows the new values.
  const baseline = useRef({ name: drive.name ?? '', icon: drive.icon ?? '', projectId: drive.project_id ?? NO_PROJECT })
  useEffect(() => {
    const next = { name: drive.name ?? '', icon: drive.icon ?? '', projectId: drive.project_id ?? NO_PROJECT }
    const before = baseline.current
    baseline.current = next
    setName((current) => (current.trim() === before.name ? next.name : current))
    setIcon((current) => (current.trim() === before.icon ? next.icon : current))
    setProjectId((current) => (current === before.projectId ? next.projectId : current))
  }, [drive.name, drive.icon, drive.project_id])

  const save = (event: React.FormEvent) => {
    event.preventDefault()
    if (!dirty || !name.trim() || update.isPending) return
    update.mutate(
      { driveId: drive.id, expected_version: drive.version, name: name.trim(), icon: icon.trim() || null, project_id: projectId === NO_PROJECT ? null : projectId },
      { onSuccess: () => toast.success('Drive saved') },
    )
  }

  return (
    <SettingsCard title="Drive" description="The name and icon show in the sidebar. A linked project gives everyone who can see it the editor role on every file.">
      <form className="grid gap-3" onSubmit={save}>
        <Field>
          <FieldLabel htmlFor={nameId}>Name</FieldLabel>
          <Input id={nameId} value={name} maxLength={100} disabled={!manager || update.isPending} onChange={(event) => setName(event.target.value)} />
        </Field>
        <Field>
          <FieldLabel htmlFor={iconId}>
            Icon <InfoTip text="One emoji or a few characters. Leave it empty for the folder icon." />
          </FieldLabel>
          <Input id={iconId} value={icon} maxLength={8} disabled={!manager || update.isPending} onChange={(event) => setIcon(event.target.value)} />
        </Field>
        <Field>
          <FieldLabel>
            Linked project <InfoTip text="A project links to at most one shared drive." />
          </FieldLabel>
          <Select items={projectItems} value={projectId} disabled={!manager || update.isPending} onValueChange={(value) => value && setProjectId(value)}>
            <SelectTrigger aria-label="Linked project">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {projectItems.map((item) => (
                <SelectItem key={item.value} value={item.value} disabled={held.has(item.value)}>
                  {item.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </Field>
        {update.isError ? <p role="alert" className="text-xs text-destructive">{driveErrorMessage(update.error, 'The drive was not saved. Reload and try again.')}</p> : null}
        {manager ? (
          <div>
            <Button type="submit" disabled={!dirty || !name.trim() || update.isPending}>
              {update.isPending ? 'Saving…' : 'Save'}
            </Button>
          </div>
        ) : null}
      </form>
    </SettingsCard>
  )
}

function Members({ drive, manager, onLeft }: { drive: Drive; manager: boolean; onLeft: () => void }) {
  const { workspace } = useWorkspace()
  const list = useDriveMembers(workspace.id, drive.id)
  const team = useTeamMembers(workspace.id)
  const currentUserId = useCurrentUser().data?.id ?? null
  const setMember = useSetMember(workspace.id)
  const removeMember = useRemoveMember(workspace.id)
  const [chosen, setChosen] = useState<string[]>([])
  const [role, setRole] = useState('editor')
  const [error, setError] = useState<string | null>(null)
  const roles = memberRoleOptions(drive.role)
  const person = new Map((team.data ?? []).map((member) => [member.id, member]))
  const present: DriveMember[] = list.data ?? []
  const people = pickablePeople(team.data ?? [], currentUserId, present.map((member) => member.user_id))
  const busy = setMember.isPending || removeMember.isPending
  const nameOf = (userId: string) => person.get(userId)?.name ?? 'Former member'
  const fail = (reason: unknown, fallback: string) => setError(driveErrorMessage(reason, fallback))

  const add = async () => {
    setError(null)
    const failed: string[] = []
    for (const userId of chosen) {
      try {
        await setMember.mutateAsync({ driveId: drive.id, userId, role: role as 'editor' })
      } catch (reason) {
        failed.push(userId)
        fail(reason, 'The member was not added. Try again.')
      }
    }
    setChosen(failed)
  }

  return (
    <SettingsCard title="Members" description="Members open every file in the drive. Managers also change the settings, the members and delete the drive.">
      <div className="grid gap-4">
        {list.isPending ? <Spinner className="text-muted-foreground" /> : null}
        <ul aria-label="Drive members" className="grid gap-1">
          {present.map((member) => {
            const user = person.get(member.user_id)
            return (
              <li key={member.user_id} className="flex min-h-8 items-center gap-2 text-[0.8125rem]">
                {user ? <UserAvatar user={user} size={24} /> : <span aria-hidden="true" className="size-6 shrink-0 rounded-full bg-muted" />}
                <span className="min-w-0 flex-1 truncate">{nameOf(member.user_id)}</span>
                {manager ? (
                  <>
                    <RoleSelect
                      label={`Role of ${nameOf(member.user_id)}`}
                      value={member.role}
                      roles={roles}
                      disabled={busy}
                      onChange={(next) => {
                        setError(null)
                        setMember.mutate({ driveId: drive.id, userId: member.user_id, role: next as 'editor' }, { onError: (reason) => fail(reason, 'The role was not changed.') })
                      }}
                    />
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon-xs"
                      aria-label={`Remove ${nameOf(member.user_id)}`}
                      disabled={busy}
                      onClick={() => {
                        setError(null)
                        removeMember.mutate(
                          { driveId: drive.id, userId: member.user_id },
                          { onSuccess: () => (member.user_id === currentUserId ? onLeft() : undefined), onError: (reason) => fail(reason, 'The member was not removed.') },
                        )
                      }}
                    >
                      <Xmark />
                    </Button>
                  </>
                ) : (
                  <span className="text-xs text-muted-foreground">{roleLabel(member.role)}</span>
                )}
              </li>
            )
          })}
        </ul>
        {manager ? (
          <div className="grid gap-3">
            <Field>
              <FieldLabel>Add people</FieldLabel>
              <MemberPicker label="Add members" people={people} selectedIds={chosen} onChange={setChosen} />
            </Field>
            <div className="flex items-end gap-2">
              <Field className="w-40">
                <FieldLabel>Role</FieldLabel>
                <RoleSelect label="Role for new members" value={role} roles={roles} onChange={setRole} className="w-full" />
              </Field>
              <Button type="button" disabled={chosen.length === 0 || busy} onClick={() => void add()}>
                Add
              </Button>
            </div>
          </div>
        ) : null}
        {error ? <p role="alert" className="text-xs text-destructive">{error}</p> : null}
      </div>
    </SettingsCard>
  )
}

/** A shared drive's name, icon, linked project and members, and its deletion. Only a manager changes them. */
export function SharedDriveSettings({ driveId, onClose }: { driveId: string; onClose: () => void }) {
  const { workspace } = useWorkspace()
  const navigate = useNavigate()
  const drives = useDrives(workspace.id)
  const trash = useTrashDrive(workspace.id)
  const drive = drives.data?.find((candidate) => candidate.id === driveId)
  const manager = drive?.role === 'manager'

  const remove = async () => {
    if (!drive) return
    const ok = await confirmAction({
      title: `Delete “${drive.name ?? 'this drive'}”?`,
      description: 'The drive disappears for everyone now. It and all its files are deleted for good after 30 days, and they cannot be restored.',
      confirmLabel: 'Delete drive',
      danger: true,
    })
    if (!ok) return
    trash.mutate({ driveId: drive.id, version: drive.version }, {
      onSuccess: () => {
        onClose()
        void navigate('/drive')
      },
      onError: (reason) => toast.error(driveErrorMessage(reason, 'The drive was not deleted.'), reason instanceof ApiProblem && reason.code === 'conflict' ? { description: 'The drive was reloaded. Try Delete drive again.' } : undefined),
    })
  }

  return (
    <Modal title={drive?.name ? `${drive.name} settings` : 'Shared drive settings'} onClose={onClose} className="sm:max-w-xl">
      {drives.isPending ? <Spinner className="m-auto text-muted-foreground" /> : null}
      {!drives.isPending && !drive ? <p className="text-sm text-muted-foreground">This drive was not found, or you cannot open it.</p> : null}
      {drive ? (
        <div className="grid max-h-[70vh] gap-4 overflow-y-auto">
          <General drive={drive} manager={manager} />
          <Members
            drive={drive}
            manager={manager}
            onLeft={() => {
              // Removing yourself ends your access to the drive (unless a project still gives it): leave it.
              onClose()
              void navigate('/drive')
            }}
          />
          {manager ? (
            <SettingsCard title="Delete drive" description="Deletes the drive and all its files for good after 30 days. A deleted drive cannot be restored, and its linked project is free for another drive at once.">
              <Button type="button" variant="destructive" disabled={trash.isPending} onClick={() => void remove()}>
                Delete drive
              </Button>
            </SettingsCard>
          ) : null}
        </div>
      ) : null}
      <DialogFooter>
        <DialogClose render={<Button type="button" variant="outline" />}>Done</DialogClose>
      </DialogFooter>
    </Modal>
  )
}
