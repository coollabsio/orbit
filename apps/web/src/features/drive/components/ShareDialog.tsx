import { useMemo, useState } from 'react'
import { Xmark } from 'reicon-react'
import { toast } from 'sonner'
import type { DriveItem } from '@orbit/api/generated/types.gen'
import { Button } from '@/components/ui/button'
import { Field, FieldLabel } from '@/components/ui/field'
import { Spinner } from '@/components/ui/spinner'
import { DialogClose, DialogFooter } from '@/components/ui/dialog'
import { Modal } from '@/components/common/Modal'
import { InfoTip } from '@/components/common/InfoTip'
import { UserAvatar } from '@/components/common/UserAvatar'
import { useCurrentUser } from '@/features/auth/api'
import { MemberPicker } from '@/features/chat/components/dialogs/MemberPicker'
import { pickablePeople } from '@/features/chat/components/dialogs/channelLib'
import { useTeamMembers } from '@/features/workspaces/api'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useItem } from '../api/items'
import { useAccess, useRemoveShare, useSetShare } from '../api/shares'
import { accessGroups, driveErrorMessage, roleLabel, shareRoleOptions } from '../shareLib'
import { RoleSelect } from './RoleSelect'

const COMMENTER_TIP = 'Can view now; comments arrive with Documents, Sheets and Slides.'

/**
 * Share an item with workspace members (never guests) and see who has access and through what: a direct share, a
 * folder above, the drive's members or the linked project. Someone who cannot edit the item only reads the list.
 */
export function ShareDialog({ item, onClose }: { item: DriveItem; onClose: () => void }) {
  const { workspace } = useWorkspace()
  const workspaceId = workspace.id
  const view = useItem(workspaceId, item.id)
  const access = useAccess(workspaceId, item.id)
  const members = useTeamMembers(workspaceId)
  const currentUserId = useCurrentUser().data?.id ?? null
  const setShare = useSetShare(workspaceId)
  const removeShare = useRemoveShare(workspaceId)
  const [chosen, setChosen] = useState<string[]>([])
  const [role, setRole] = useState('viewer')
  const [error, setError] = useState<string | null>(null)

  const ownRole = view.data?.role ?? item.role
  const roles = shareRoleOptions(ownRole)
  const canShare = roles.length > 0
  const person = useMemo(() => new Map((members.data ?? []).map((member) => [member.id, member])), [members.data])
  const folders = useMemo(() => new Map((view.data?.path ?? []).map((crumb) => [crumb.id, crumb.name])), [view.data])
  const groups = access.data ? accessGroups(access.data, (id) => folders.get(id) ?? 'a folder') : []
  const direct = new Set(access.data?.shares.map((share) => share.user_id))
  const people = pickablePeople(members.data ?? [], currentUserId, [...direct])
  const busy = setShare.isPending || removeShare.isPending

  const share = async () => {
    setError(null)
    const failed: string[] = []
    for (const userId of chosen) {
      try {
        await setShare.mutateAsync({ itemId: item.id, userId, role: role as 'viewer' })
      } catch (reason) {
        failed.push(userId)
        setError(driveErrorMessage(reason, 'The item was not shared. Try again.'))
      }
    }
    setChosen(failed)
    if (failed.length === 0) toast.success(`Shared “${item.name}”`)
  }

  const changeRole = (userId: string, next: string) =>
    setShare.mutate({ itemId: item.id, userId, role: next as 'viewer' }, { onError: (reason) => toast.error(driveErrorMessage(reason, 'The role was not changed.')) })

  const nameOf = (userId: string) => person.get(userId)?.name ?? 'Former member'

  return (
    <Modal title={`Share “${item.name}”`} onClose={onClose} className="sm:max-w-lg">
      <div className="grid gap-5">
        {canShare ? (
          <div className="grid gap-3">
            <Field>
              <FieldLabel>
                Add people <InfoTip text="Workspace members only; guests cannot open Drive files. Whoever you add also reaches everything inside a folder." />
              </FieldLabel>
              <MemberPicker label="Add people" people={people} selectedIds={chosen} onChange={setChosen} />
            </Field>
            <div className="flex items-end gap-2">
              <Field className="w-40">
                <FieldLabel>
                  Role{role === 'commenter' ? <InfoTip text={COMMENTER_TIP} /> : null}
                </FieldLabel>
                <RoleSelect label="Role for new people" value={role} roles={roles} onChange={setRole} className="w-full" />
              </Field>
              <Button type="button" disabled={chosen.length === 0 || busy} onClick={() => void share()}>
                {setShare.isPending ? 'Sharing…' : 'Share'}
              </Button>
            </div>
            {error ? <p role="alert" className="text-xs text-destructive">{error}</p> : null}
          </div>
        ) : null}

        <section aria-label="Who has access" className="grid gap-3">
          <h3 className="text-sm font-medium">Who has access</h3>
          {access.isPending ? <Spinner className="text-muted-foreground" /> : null}
          {access.isError ? <p role="alert" className="text-xs text-destructive">The list could not be loaded.</p> : null}
          {groups.map((group) => (
            <div key={group.key} data-slot="access-group" className="grid gap-1">
              <h4 className="text-xs font-medium text-muted-foreground">{group.label}</h4>
              {group.key === 'project' ? <p className="text-[0.8125rem] text-muted-foreground">Everyone who can see the project is an editor.</p> : null}
              <ul className="grid gap-1">
                {group.rows.map((row) => {
                  const user = person.get(row.userId)
                  return (
                    <li key={row.userId} className="flex min-h-8 items-center gap-2 text-[0.8125rem]">
                      {user ? <UserAvatar user={user} size={24} /> : <span aria-hidden="true" className="size-6 shrink-0 rounded-full bg-muted" />}
                      <span className="min-w-0 flex-1 truncate">{nameOf(row.userId)}</span>
                      {group.direct && canShare ? (
                        <>
                          <RoleSelect label={`Role of ${nameOf(row.userId)}`} value={row.role} roles={roles} disabled={busy} onChange={(next) => changeRole(row.userId, next)} />
                          {row.userId === currentUserId ? null : <Button
                            type="button"
                            variant="ghost"
                            size="icon-xs"
                            aria-label={`Remove ${nameOf(row.userId)}`}
                            disabled={busy}
                            onClick={() => removeShare.mutate({ itemId: item.id, userId: row.userId }, { onError: (reason) => toast.error(driveErrorMessage(reason, 'The share was not removed.')) })}
                          >
                            <Xmark />
                          </Button>}
                        </>
                      ) : (
                        <span className="text-xs text-muted-foreground">{roleLabel(row.role)}</span>
                      )}
                    </li>
                  )
                })}
              </ul>
            </div>
          ))}
        </section>

        <DialogFooter>
          <DialogClose render={<Button type="button" variant="outline" />}>Done</DialogClose>
        </DialogFooter>
      </div>
    </Modal>
  )
}
