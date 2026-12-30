import { Integrations } from './Integrations'
import { useRef, useState, type FormEvent } from 'react'
import { useQuery } from '@tanstack/react-query'
import { ApiProblem } from '@orbit/api/problem'
import { Add as Plus, MoreH } from 'reicon-react'
import { RobotIcon } from '@/components/common/icons/RobotIcon'
import { confirmAction } from '@/components/common/confirmAction'
import { EmptyState } from '@/components/common/EmptyState'
import { InfoTip } from '@/components/common/InfoTip'
import { ProfileTrigger } from '@/components/common/ProfileTrigger'
import { SettingsCard } from '@/components/common/SettingsCard'
import { UserAvatar } from '@/components/common/UserAvatar'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Field, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { LoadingText } from '@/components/ui/spinner'
import { Textarea } from '@/components/ui/textarea'
import { avatarImage } from '@/features/profile/avatarImage'
import { memberProfileQueryOptions } from '@/features/profile/api'
import { useMembers, useRemoveMember } from '@/features/workspaces/api'
import type { User } from '@/features/workspaces/models'
import { useCan } from '@/features/workspaces/permissions'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useCreateAgent, useSetAgentAvatar, useUpdateAgent } from '@/features/settings/api/agents'
import { CreateTokenDialog, IssuedToken, type TokenAgent } from '@/features/settings/components/CreateTokenDialog'
import { RequiredMark, SettingsRow } from '@/features/settings/components/SettingsParts'
import { agentBody, agentsOf } from '@/features/settings/lib/agents'
import { loadFailed } from '@/lib/connection'

const DESCRIPTION = 'AI companions that work as members, for example a triage bot or a coding assistant. You can assign, mention and message them. They use API tokens and take no seat.'

const LIMITS = { name: 100, title: 80, bio: 500 }

type Editing = { kind: 'new' } | { kind: 'edit'; agent: User; title: string; bio: string }

/** Workspace settings → Agents: integrations, and the AI companions that work as members, their profiles and their API tokens. */
export function AgentsPage() {
  const { workspace } = useWorkspace()
  const canManageIntegrations = useCan('integrations.manage')
  const canManageTokens = useCan('api_tokens.manage')
  // a workspace switch keeps this route mounted: the key drops dialogs and tokens of the previous workspace
  return <>
    {canManageIntegrations && <Integrations key={`integrations-${workspace.id}`} workspaceId={workspace.id} canCreateToken={canManageTokens} />}
    <WorkspaceAgents key={workspace.id} />
  </>
}

function WorkspaceAgents() {
  const { workspace } = useWorkspace()
  const canManage = useCan('members.manage')
  const canManageTokens = useCan('api_tokens.manage')
  const membersQuery = useMembers(workspace.id)
  const removeMember = useRemoveMember(workspace.id)
  const [editing, setEditing] = useState<Editing | null>(null)
  const [tokenFor, setTokenFor] = useState<TokenAgent | null>(null)
  const [issued, setIssued] = useState<{ agent: string; token: string } | null>(null)

  if (!canManage) return <SettingsCard title="AI agents" description={DESCRIPTION}><p className="m-0 text-muted-foreground">Only workspace owners and administrators can manage agents.</p></SettingsCard>
  if (membersQuery.isPending) return <SettingsCard title="AI agents" description={DESCRIPTION}><p><LoadingText>Loading agents…</LoadingText></p></SettingsCard>
  if (loadFailed(membersQuery)) return <SettingsCard title="AI agents" description={DESCRIPTION}><p role="alert">The agents could not be loaded.</p></SettingsCard>

  const agents = agentsOf(membersQuery.data ?? [])
  const newAgent = <Button type="button" onClick={() => setEditing({ kind: 'new' })}><Plus className="size-3.5" /> New agent</Button>

  const remove = async (agent: User) => {
    if (!(await confirmAction({ title: `Remove ${agent.name}?`, description: 'The agent leaves the workspace and its API tokens stop working at once.', confirmLabel: 'Remove', danger: true }))) return
    removeMember.mutate({ membershipId: agent.membershipId, version: agent.version })
  }

  return (
    <SettingsCard title="AI agents" description={DESCRIPTION} actions={agents.length > 0 ? newAgent : null} flush>
    {issued ? <div className="m-4 grid gap-2"><p className="m-0 text-xs text-muted-foreground">New token for {issued.agent}</p><IssuedToken key={issued.token} token={issued.token} className="m-0" /></div> : null}
    {agents.length === 0 ? <div className="p-4"><EmptyState size="sm" icon={RobotIcon} title="No agents yet" description="Add an agent for an AI agent or a bot, then create an API token for it." action={newAgent} /></div> : (
      <div className={issued ? 'flex flex-col divide-y border-t' : 'flex flex-col divide-y'}>
        {agents.map((agent) => <AgentRow key={agent.id} agent={agent} canManageTokens={canManageTokens} removing={removeMember.isPending} onEdit={(title, bio) => setEditing({ kind: 'edit', agent, title, bio })} onCreateToken={() => setTokenFor({ id: agent.id, name: agent.name })} onRemove={() => void remove(agent)} />)}
      </div>
    )}
    {removeMember.isError ? <p role="alert" className="m-4 text-destructive">{removeMember.error instanceof ApiProblem ? removeMember.error.detail : 'The agent could not be removed.'}</p> : null}
    {editing ? <AgentDialog key={editing.kind === 'edit' ? editing.agent.id : 'new'} editing={editing} onClose={() => setEditing(null)} /> : null}
    {tokenFor ? <CreateTokenDialog canManage agent={tokenFor} onClose={() => setTokenFor(null)} onCreated={(token) => setIssued({ agent: tokenFor.name, token })} /> : null}
  </SettingsCard>
  )
}

function AgentRow({ agent, canManageTokens, removing, onEdit, onCreateToken, onRemove }: {
  agent: User
  canManageTokens: boolean
  removing: boolean
  onEdit: (title: string, bio: string) => void
  onCreateToken: () => void
  onRemove: () => void
}) {
  const { workspace } = useWorkspace()
  // the members list has no title or bio: the profile does
  const profile = useQuery(memberProfileQueryOptions(workspace.id, agent.id))
  const title = profile.data?.title ?? ''
  return <SettingsRow className="flex-nowrap" data-agent-row>
    <ProfileTrigger userId={agent.id} name={agent.name} kind="avatar" tabIndex={-1} className="flex shrink-0">
      <UserAvatar user={agent} size={36} />
    </ProfileTrigger>
    <div className="flex min-w-0 flex-1 flex-col gap-0.5">
      <ProfileTrigger userId={agent.id} name={agent.name} className="truncate text-left text-[0.8125rem] font-medium text-foreground">{agent.name}</ProfileTrigger>
      {profile.isError ? (
        <span role="alert" className="flex items-center gap-1 text-xs text-destructive">
          The profile could not be loaded.
          <Button type="button" variant="link" size="sm" className="h-auto p-0 text-xs" disabled={profile.isFetching} onClick={() => void profile.refetch()}>Retry</Button>
        </span>
      ) : title ? <span className="truncate text-xs text-muted-foreground">{title}</span> : null}
    </div>
    <DropdownMenu>
      <DropdownMenuTrigger render={<Button variant="ghost" size="icon-sm" aria-label={`Actions for ${agent.name}`} />}><MoreH /></DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-auto min-w-40">
        {/* the form starts from the saved title and bio, so it waits for them: empty values would clear them on save */}
        <DropdownMenuItem disabled={!profile.data} onClick={() => { if (profile.data) onEdit(profile.data.title ?? '', profile.data.bio ?? '') }}>Edit</DropdownMenuItem>
        {canManageTokens ? <DropdownMenuItem onClick={onCreateToken}>Create token</DropdownMenuItem> : null}
        {agent.can.remove ? <>
          <DropdownMenuSeparator />
          {/* data-danger (not variant="destructive"): the menu popup forces destructive items to the accent colour */}
          <DropdownMenuItem className="text-destructive focus:bg-destructive/10 focus:text-destructive focus:**:text-destructive" data-danger="true" disabled={removing} onClick={onRemove}>Remove</DropdownMenuItem>
        </> : null}
      </DropdownMenuContent>
    </DropdownMenu>
  </SettingsRow>
}

function problemDetail(error: unknown, fallback: string) {
  return error instanceof ApiProblem ? error.detail : fallback
}

/** "New agent" and "Edit agent": name, title and bio; editing also changes the picture, which saves at once. */
function AgentDialog({ editing, onClose }: { editing: Editing; onClose: () => void }) {
  const { workspace } = useWorkspace()
  const createAgent = useCreateAgent(workspace.id)
  const updateAgent = useUpdateAgent(workspace.id)
  const save = editing.kind === 'new' ? createAgent : updateAgent
  const [name, setName] = useState(editing.kind === 'edit' ? editing.agent.name : '')
  const [title, setTitle] = useState(editing.kind === 'edit' ? editing.title : '')
  const [bio, setBio] = useState(editing.kind === 'edit' ? editing.bio : '')

  async function submit(event: FormEvent) {
    event.preventDefault()
    if (!name.trim()) return
    const body = agentBody({ name, title, bio })
    if (editing.kind === 'new') await createAgent.mutateAsync(body)
    else await updateAgent.mutateAsync({ userId: editing.agent.id, body })
    onClose()
  }

  // a pending save closes the dialog when it ends: dismissing first would let it close the next editor
  return <Dialog open onOpenChange={(open) => { if (!open && !save.isPending) onClose() }}>
    <DialogContent className="sm:max-w-lg">
      <DialogHeader>
        <DialogTitle>{editing.kind === 'new' ? 'New agent' : `Edit ${editing.agent.name}`}</DialogTitle>
        <DialogDescription>{editing.kind === 'new' ? 'A member for an AI agent or a bot. Create an API token for it afterwards.' : 'People see this profile when they assign, mention or message the agent.'}</DialogDescription>
      </DialogHeader>
      <form id="agent-form" className="grid gap-4" onSubmit={(event) => void submit(event).catch(() => undefined)}>
        {editing.kind === 'edit' ? <AgentAvatarField agent={editing.agent} /> : null}
        <Field>
          <FieldLabel htmlFor="agent-name">Name <RequiredMark /></FieldLabel>
          <Input id="agent-name" autoFocus required value={name} maxLength={LIMITS.name} onChange={(event) => setName(event.target.value)} placeholder="Triage bot" />
        </Field>
        <Field>
          <FieldLabel htmlFor="agent-title">Title <InfoTip text="Shown under the name, for example what the agent does." /></FieldLabel>
          <Input id="agent-title" value={title} maxLength={LIMITS.title} onChange={(event) => setTitle(event.target.value)} placeholder="Sorts new issues" />
        </Field>
        <Field>
          <FieldLabel htmlFor="agent-bio">Bio</FieldLabel>
          <Textarea id="agent-bio" rows={3} value={bio} maxLength={LIMITS.bio} onChange={(event) => setBio(event.target.value)} />
        </Field>
        {save.isError ? <p className="m-0 text-destructive" role="alert">{problemDetail(save.error, 'The agent could not be saved.')}</p> : null}
      </form>
      <DialogFooter>
        <Button variant="outline" type="button" disabled={save.isPending} onClick={onClose}>Cancel</Button>
        <Button type="submit" form="agent-form" disabled={save.isPending || !name.trim()}>{editing.kind === 'new' ? 'Create agent' : 'Save'}</Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>
}

/** The agent's picture with upload and remove, like the profile picture: cropped and scaled in the browser, saved at once. */
function AgentAvatarField({ agent }: { agent: User }) {
  const { workspace } = useWorkspace()
  const setAvatar = useSetAgentAvatar(workspace.id)
  // the members list refreshes after a change; until then the dialog's copy of the agent is stale
  const current = useMembers(workspace.id).data?.find((member) => member.id === agent.id) ?? agent
  const inputRef = useRef<HTMLInputElement>(null)
  const [readError, setReadError] = useState<string | null>(null)
  // decoding runs before the upload starts: both picture actions wait for it, so a later Remove is not undone
  const [decoding, setDecoding] = useState(false)
  const busy = decoding || setAvatar.isPending

  const pick = async (file: File | undefined) => {
    if (!file) return
    setReadError(null)
    setAvatar.reset()
    setDecoding(true)
    let image: Blob
    try {
      image = await avatarImage(file)
    } catch {
      setReadError('This image could not be read. Use a PNG, JPEG or WebP file.')
      return
    } finally {
      setDecoding(false)
    }
    setAvatar.mutate({ userId: agent.id, image })
  }

  const error = readError ?? (setAvatar.isError ? problemDetail(setAvatar.error, 'The picture could not be saved.') : null)
  return <div className="flex flex-col gap-2">
    <div className="flex flex-wrap items-center gap-3">
      <UserAvatar user={current} size={48} />
      <Button type="button" variant="outline" disabled={busy} onClick={() => inputRef.current?.click()}>
        {busy ? 'Saving…' : current.avatarUrl ? 'Change picture' : 'Upload picture'}
      </Button>
      {current.avatarUrl ? <Button type="button" variant="ghost" disabled={busy} onClick={() => setAvatar.mutate({ userId: agent.id, image: null })}>Remove</Button> : null}
    </div>
    {error ? <p className="m-0 text-xs text-destructive" role="alert">{error}</p> : null}
    <input
      ref={inputRef}
      type="file"
      accept="image/png,image/jpeg,image/webp"
      className="hidden"
      aria-label="Agent picture"
      onChange={(event) => {
        void pick(event.target.files?.[0])
        event.target.value = ''
      }}
    />
  </div>
}
