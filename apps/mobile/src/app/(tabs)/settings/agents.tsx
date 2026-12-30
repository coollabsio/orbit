import * as Clipboard from 'expo-clipboard'
import { useState } from 'react'
import { View } from 'react-native'

import { CreateTokenDialog } from '../../../components/settings/CreateTokenDialog'
import { Integrations } from '../../../components/settings/Integrations'
import { ActionSheet, ConfirmDialog, type ConfirmRequest, Dialog, type SheetAction } from '../../../components/settings/Dialog'
import { Note, SettingsCard, SettingsRow, SettingsShell, WORKSPACE_NAV } from '../../../components/settings/Shell'
import { agentBody } from '../../../data/agents-api'
import type { MemberRecord } from '../../../data/orbit'
import { pickImage, useMemberWrites } from '../../../hooks/account'
import { useAgentProfile, useAgentWrites } from '../../../hooks/agents'
import { useOrbit } from '../../../orbit-context'
import { useMembers, useProjects } from '../../../queries'
import { errorMessage } from '../../../session-context'
import { Avatar, Button, IconButton, Input, LabelTip, Text } from '../../../ui'

/** The server refuses a bigger picture. */
const MAX_PICTURE_BYTES = 512 * 1024
const NAME_LIMIT = 100
const TITLE_LIMIT = 80
const BIO_LIMIT = 500

/** The web's Agents page: the workspace's agents, New agent, and per agent Edit, Create token and Remove. */
export default function AgentsScreen() {
  const { workspace } = useOrbit()
  // a workspace switch keeps this screen mounted: the key drops dialogs and tokens of the previous workspace
  return <WorkspaceAgents key={workspace.id} />
}

function WorkspaceAgents() {
  const { workspace } = useOrbit()
  const members = useMembers()
  const canManage = workspace.permissions.includes('members.manage')
  const canCreateToken = workspace.permissions.includes('api_tokens.manage')
  const canManageIntegrations = workspace.permissions.includes('integrations.manage')
  const agents = (members.data ?? []).filter((member) => member.agent).sort((a, b) => a.display_name.localeCompare(b.display_name))
  const { remove } = useMemberWrites()
  const [creating, setCreating] = useState(false)
  const [managing, setManaging] = useState<MemberRecord | null>(null)
  const [editing, setEditing] = useState<MemberRecord | null>(null)
  const [tokenFor, setTokenFor] = useState<MemberRecord | null>(null)
  const [issuedToken, setIssuedToken] = useState<string | null>(null)
  const [confirm, setConfirm] = useState<ConfirmRequest | null>(null)

  const integrations = canManageIntegrations ? <Integrations canCreateToken={canCreateToken} onCreated={setIssuedToken} /> : null
  const tokenNote = issuedToken ? <IssuedToken key={issuedToken} token={issuedToken} onDismiss={() => setIssuedToken(null)} /> : null

  if (!canManage) {
    return (
      <SettingsShell title="Settings" nav={WORKSPACE_NAV}>
        {integrations}
        <SettingsCard title="AI agents">
          <Note>Only people who manage members can manage agents.</Note>
          {tokenNote}
        </SettingsCard>
      </SettingsShell>
    )
  }

  const actions: SheetAction[] = managing
    ? [
        { label: 'Edit', icon: 'userEdit', onPress: () => setEditing(managing) },
        ...(canCreateToken ? [{ label: 'Create token', icon: 'key', onPress: () => setTokenFor(managing) } satisfies SheetAction] : []),
        {
          label: 'Remove',
          icon: 'trash',
          destructive: true,
          onPress: () =>
            setConfirm({
              title: `Remove ${managing.display_name}?`,
              description: 'The agent leaves the workspace and its API tokens stop working.',
              confirmLabel: 'Remove agent',
              danger: true,
              onConfirm: () => remove.mutate(managing),
            }),
        },
      ]
    : []

  return (
    <SettingsShell title="Settings" nav={WORKSPACE_NAV} onRefresh={() => members.refetch()}>
      {integrations}
      <SettingsCard
        title="AI agents"
        description="AI companions that work as members, for example a triage bot or a coding assistant. You can assign, mention and message them. They use API tokens and take no seat."
        actions={<Button label="New agent" icon="plus" onPress={() => setCreating(true)} />}
        flush
      >
        {members.isPending ? <View className="p-4"><Note loading>Loading agents…</Note></View> : null}
        {members.isError ? <View className="p-4"><Note error>Agents could not be loaded.</Note></View> : null}
        {members.data && agents.length === 0 ? <View className="p-4"><Note>No agents yet. Add one for an AI agent or a bot.</Note></View> : null}
        {agents.map((agent, index) => (
          <SettingsRow key={agent.id} first={index === 0}>
            <Avatar id={agent.user_id} name={agent.display_name} size={28} />
            <AgentText agent={agent} />
            <IconButton icon="more" label={`Actions for ${agent.display_name}`} onPress={() => setManaging(agent)} />
          </SettingsRow>
        ))}
        {tokenNote}
        {remove.isError ? <View className="p-4"><Note error>{errorMessage(remove.error)}</Note></View> : null}
      </SettingsCard>

      <ActionSheet visible={managing !== null} title={managing?.display_name} actions={actions} onClose={() => setManaging(null)} />
      <ConfirmDialog request={confirm} onClose={() => setConfirm(null)} />
      {creating ? <AgentDialog onClose={() => setCreating(false)} /> : null}
      {editing ? <AgentDialog agent={editing} onClose={() => setEditing(null)} /> : null}
      {tokenFor ? <AgentTokenDialog agent={tokenFor} onClose={() => setTokenFor(null)} onCreated={setIssuedToken} /> : null}
    </SettingsShell>
  )
}

/** The agent's name and title; the title comes from its profile. */
function AgentText({ agent }: { agent: MemberRecord }) {
  const profile = useAgentProfile(agent.user_id)
  const title = profile.data?.title
  return (
    <View className="min-w-0 flex-1 gap-0.5">
      <Text numberOfLines={1} className="font-noto-medium text-[13px] text-foreground">{agent.display_name}</Text>
      {title ? <Text numberOfLines={1} className="text-[12px] text-muted-foreground">{title}</Text> : null}
    </View>
  )
}

/** The new secret, shown once above nothing else: Copy, then Done hides it. */
function IssuedToken({ token, onDismiss }: { token: string; onDismiss: () => void }) {
  const [copied, setCopied] = useState(false)
  return (
    <View accessibilityLiveRegion="polite" className="m-4 gap-2.5 rounded-lg border border-primary bg-primary/10 p-3">
      <Text className="font-noto-semibold text-[12px] leading-[16px]">Copy this token now. You cannot see it again.</Text>
      <Text selectable className="font-mono text-[12px] leading-[16px]">{token}</Text>
      <View className="flex-row gap-2">
        <Button label={copied ? 'Copied' : 'Copy'} icon="copy" variant="outline" onPress={() => void Clipboard.setStringAsync(token).then((done) => setCopied(done), () => setCopied(false))} />
        <Button label="Done" variant="ghost" onPress={onDismiss} />
      </View>
    </View>
  )
}

function AgentTokenDialog({ agent, onClose, onCreated }: { agent: MemberRecord; onClose: () => void; onCreated: (token: string) => void }) {
  const projects = useProjects()
  return (
    <CreateTokenDialog
      canManage
      agent={{ id: agent.user_id, name: agent.display_name }}
      projects={projects.data ?? []}
      projectsLoading={projects.isPending}
      onClose={onClose}
      onCreated={onCreated}
    />
  )
}

/** New agent (without `agent`) or Edit: name, title and bio, and for an existing agent its picture. */
function AgentDialog({ agent, onClose }: { agent?: MemberRecord; onClose: () => void }) {
  const profile = useAgentProfile(agent?.user_id)
  // an existing agent's form waits for its profile, so the title and bio start from what is saved (a blank form would clear them)
  if (agent && !profile.data) {
    return (
      <Dialog
        visible
        title={`Edit ${agent.display_name}`}
        onClose={onClose}
        footer={
          <>
            <Button label="Cancel" variant="outline" onPress={onClose} />
            {profile.isError ? <Button label="Retry" loading={profile.isFetching} onPress={() => void profile.refetch()} /> : null}
          </>
        }
      >
        {profile.isError ? <Note error>{errorMessage(profile.error)}</Note> : <Note loading>Loading the agent…</Note>}
      </Dialog>
    )
  }
  return <AgentForm agent={agent} initial={{ name: agent?.display_name ?? '', title: profile.data?.title ?? '', bio: profile.data?.bio ?? '' }} onClose={onClose} />
}

function AgentForm({ agent, initial, onClose }: { agent?: MemberRecord; initial: { name: string; title: string; bio: string }; onClose: () => void }) {
  const { create, update } = useAgentWrites()
  const [form, setForm] = useState(initial)
  const set = (part: Partial<typeof form>) => setForm((current) => ({ ...current, ...part }))
  const write = agent ? update : create
  const ready = form.name.trim() !== '' && !write.isPending
  const submit = () => {
    if (!ready) return
    const body = agentBody(form)
    if (agent) update.mutate({ userId: agent.user_id, body }, { onSuccess: onClose })
    else create.mutate(body, { onSuccess: onClose })
  }
  return (
    <Dialog
      visible
      title={agent ? `Edit ${agent.display_name}` : 'New agent'}
      description={agent ? undefined : 'After you add it, create an API token for it.'}
      onClose={onClose}
      footer={
        <>
          <Button label="Cancel" variant="outline" onPress={onClose} />
          <Button label={agent ? 'Save' : 'Add agent'} loading={write.isPending} disabled={!ready} onPress={submit} />
        </>
      }
    >
      <View className="gap-4">
        {agent ? <AgentPicture agent={agent} /> : null}
        <Input label="Name" required value={form.name} onChangeText={(name) => set({ name })} maxLength={NAME_LIMIT} placeholder="Release bot" autoFocus={!agent} />
        <Input label="Title" value={form.title} onChangeText={(title) => set({ title })} maxLength={TITLE_LIMIT} placeholder="Triage assistant" />
        <Input label="Bio" help="People see it on the agent's profile." value={form.bio} onChangeText={(bio) => set({ bio })} maxLength={BIO_LIMIT} multiline />
        {write.isError ? <Note error>{errorMessage(write.error)}</Note> : null}
      </View>
    </Dialog>
  )
}

/** The agent's picture: upload or change it, and remove it. */
function AgentPicture({ agent: opened }: { agent: MemberRecord }) {
  // the members list refetches after an upload, so the buttons follow the saved picture
  const agent = useMembers().data?.find((member) => member.user_id === opened.user_id) ?? opened
  const { setAvatar } = useAgentWrites()
  const [pickError, setPickError] = useState<string | null>(null)
  const choose = () => {
    setPickError(null)
    setAvatar.reset()
    pickImage({ square: true, maxBytes: MAX_PICTURE_BYTES }).then(
      (file) => file && setAvatar.mutate({ userId: agent.user_id, file }),
      (error: unknown) => setPickError(errorMessage(error)),
    )
  }
  const error = pickError ?? (setAvatar.isError ? errorMessage(setAvatar.error) : null)
  return (
    <View className="flex-row items-center gap-4">
      <Avatar id={agent.user_id} name={agent.display_name} size={48} />
      <View className="min-w-0 flex-1 gap-2">
        <LabelTip label="Picture" text="Cropped to a square. PNG, JPEG or WebP up to 512 KB." />
        <View className="flex-row flex-wrap gap-2">
          <Button label={setAvatar.isPending ? 'Saving…' : agent.avatar_url ? 'Change' : 'Upload'} variant="outline" disabled={setAvatar.isPending} onPress={choose} />
          {agent.avatar_url ? <Button label="Remove" variant="ghost" disabled={setAvatar.isPending} onPress={() => setAvatar.mutate({ userId: agent.user_id, file: null })} /> : null}
        </View>
        {error ? <Text className="text-[12px] leading-[16px] text-destructive">{error}</Text> : null}
      </View>
    </View>
  )
}
