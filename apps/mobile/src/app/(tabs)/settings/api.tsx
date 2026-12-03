import type { ApiTokenRecord, ApiTokenScope } from '@orbit/api/generated/types.gen'
import * as Clipboard from 'expo-clipboard'
import { type ReactNode, useState } from 'react'
import { Pressable, View } from 'react-native'

import { McpCards, ConnectedApps } from '../../../components/settings/Agentic'
import { ConfirmDialog, type ConfirmRequest, Dialog } from '../../../components/settings/Dialog'
import { Checkbox, CheckRow, ProjectPicker } from '../../../components/settings/ProjectPicker'
import { Badge, FieldLabel, RowIcon, Select, SettingsCard, SettingsRow, SettingsShell, WORKSPACE_NAV } from '../../../components/settings/Shell'
import { Toggles } from '../../../components/settings/Toggles'
import { relativeTime, shortDate } from '../../../data/format'
import { type AccessLevel, accessLevel, EXPIRATION_OPTIONS, type ExpirationValue, isExpired, levelEnabled, type ScopeResource, TOKEN_KINDS, type TokenKind, tokenResources, tokenSummary, withAccessLevel } from '../../../data/workspace-settings-api'
import { useOAuthConnections } from '../../../hooks/account'
import { useApiTokens, useApiTokenWrites } from '../../../hooks/workspace-settings'
import { useOrbit } from '../../../orbit-context'
import { useProjects } from '../../../queries'
import { Button, Input, LabelTip, Text } from '../../../ui'

const LEVELS: { value: AccessLevel; label: string }[] = [
  { value: 'none', label: 'No access' },
  { value: 'read', label: 'Read' },
  { value: 'write', label: 'Write' },
]

/** Workspace settings → API & MCP: the MCP address, client setup, this workspace's API tokens and the connected apps. */
export default function ApiMcpScreen() {
  const { workspace } = useOrbit()
  const canManage = workspace.permissions.includes('api_tokens.manage')
  const canCreate = canManage || workspace.permissions.includes('workspace.export_personal')
  const tokens = useApiTokens(canCreate)
  const connections = useOAuthConnections()
  return (
    <SettingsShell title="Settings" nav={WORKSPACE_NAV} onRefresh={() => Promise.all([connections.refetch(), ...(canCreate ? [tokens.refetch()] : [])])}>
      <McpCards tokens="A client that cannot sign in with OAuth can send an API token with selected permissions instead. Create one under API tokens below." />
      {canCreate ? (
        <ApiTokens canManage={canManage} />
      ) : (
        <SettingsCard title="API tokens">
          <Text className="text-[14px] leading-[20px] text-muted-foreground">Only workspace owners and administrators can manage API tokens.</Text>
        </SettingsCard>
      )}
      <ConnectedApps />
    </SettingsShell>
  )
}

/** Personal and service account tokens: Create token opens the form in a dialog, the new secret shows once above the list. */
function ApiTokens({ canManage }: { canManage: boolean }) {
  const tokens = useApiTokens(true)
  const projectsQuery = useProjects()
  const projects = projectsQuery.data ?? []
  const projectNames = new Map(projects.map((project) => [project.id, project.name]))
  const { revoke } = useApiTokenWrites()
  const [confirm, setConfirm] = useState<ConfirmRequest | null>(null)
  const [creating, setCreating] = useState(false)
  const [issuedToken, setIssuedToken] = useState<string>()
  const [copied, setCopied] = useState(false)
  const status = tokens.isPending ? 'Loading API tokens…' : tokens.isError ? 'API tokens could not be loaded.' : tokens.data.length === 0 ? 'No active API tokens.' : null
  return (
    <SettingsCard
      title="API tokens"
      description={canManage ? 'Personal tokens, and tokens of non-login service accounts for integrations. A secret is shown only once.' : 'Personal export tokens let another Orbit instance import your private docs, private channels and DMs. A secret is shown only once.'}
      actions={<Button label="Create token" onPress={() => setCreating(true)} />}
      flush
    >
      {issuedToken ? (
        <View accessibilityLiveRegion="polite" className="m-4 gap-2.5 rounded-lg border border-primary bg-primary/10 p-3">
          <Text className="font-noto-semibold text-[12px] leading-[16px]">Copy this token now. You cannot see it again.</Text>
          <View className="flex-row items-center gap-2">
            <Text selectable className="min-w-0 flex-1 font-mono text-[12px] leading-[16px]">
              {issuedToken}
            </Text>
            <Button
              label={copied ? 'Copied' : 'Copy'}
              icon="copy"
              variant="outline"
              onPress={() => void Clipboard.setStringAsync(issuedToken).then((done) => setCopied(done), () => setCopied(false))}
            />
          </View>
        </View>
      ) : null}
      <View className={issuedToken ? 'border-t border-border' : ''}>
        {status ? (
          <SettingsRow first>
            <Text className={`text-[14px] leading-[20px] ${tokens.isError ? 'text-destructive' : 'text-foreground'}`}>{status}</Text>
          </SettingsRow>
        ) : null}
        {tokens.data?.map((token, index) => (
          <TokenRow
            key={token.id}
            token={token}
            first={index === 0}
            projectNames={projectNames}
            disabled={revoke.isPending}
            onRevoke={() => setConfirm({ title: `Revoke ${token.name}?`, description: 'The integration will lose access immediately.', confirmLabel: 'Revoke', danger: true, onConfirm: () => revoke.mutate(token.id) })}
          />
        ))}
      </View>
      <ConfirmDialog request={confirm} onClose={() => setConfirm(null)} />
      {creating ? (
        <CreateTokenDialog
          canManage={canManage}
          projects={projects}
          projectsLoading={projectsQuery.isPending}
          onClose={() => setCreating(false)}
          onCreated={(token) => {
            setIssuedToken(token)
            setCopied(false)
          }}
        />
      ) : null}
    </SettingsCard>
  )
}

function CreateTokenDialog({ canManage, projects, projectsLoading, onClose, onCreated }: { canManage: boolean; projects: { id: string; name: string }[]; projectsLoading: boolean; onClose: () => void; onCreated: (token: string) => void }) {
  const { create } = useApiTokenWrites()
  const [name, setName] = useState('')
  const [projectIds, setProjectIds] = useState<string[]>([])
  const [allProjects, setAllProjects] = useState(false)
  const [scopes, setScopes] = useState<ApiTokenScope[]>(['tasks:read'])
  const [chosenKind, setKind] = useState<TokenKind>('access')
  // members may create only a personal export token
  const kind: TokenKind = canManage ? chosenKind : 'workspace:export:personal'
  const access = kind === 'access'
  const kindDescription = TOKEN_KINDS.find((option) => option.value === kind)?.description
  const [serviceAccount, setServiceAccount] = useState(false)
  const [expiration, setExpiration] = useState<ExpirationValue>('never')

  // projects only limit task access, so a token without a task scope needs none
  const taskScope = access && scopes.some((scope) => scope.startsWith('tasks:'))
  const ready = name.trim() !== '' && (!access || (scopes.length > 0 && (!taskScope || allProjects || projectIds.length > 0)))

  // a service account has task access only, so selecting it drops the docs, chat, mail and webhook scopes
  const selectServiceAccount = (checked: boolean) => {
    setServiceAccount(checked)
    if (!checked) return
    const taskScopes = scopes.filter((scope) => scope.startsWith('tasks:'))
    setScopes(taskScopes.length ? taskScopes : ['tasks:read'])
  }

  const submit = () => {
    if (!ready || create.isPending) return
    create.mutate(
      { name: name.trim(), projectIds: taskScope && !allProjects ? projectIds : [], allProjects: taskScope && allProjects, scopes: access ? scopes : [kind], serviceAccount: access && serviceAccount, expiresInDays: expiration === 'never' ? null : Number(expiration) },
      {
        onSuccess: (issued) => {
          onCreated(issued.token)
          onClose()
        },
      },
    )
  }

  const projectPicker = taskScope ? (
    <ProjectPicker
      projects={projects}
      selected={projectIds}
      onChange={setProjectIds}
      all={allProjects}
      onAllChange={setAllProjects}
      empty={projectsLoading ? 'Loading projects…' : projects.length ? undefined : 'This workspace has no active projects.'}
    />
  ) : null

  const importMode = scopes.includes('tasks:write') ? (
    <CheckRow
      label="Import mode"
      hint="Keeps original dates, numbers and authors. Sends no notifications."
      checked={scopes.includes('tasks:import')}
      onPress={() => setScopes(scopes.includes('tasks:import') ? scopes.filter((scope) => scope !== 'tasks:import') : [...scopes, 'tasks:import'])}
    />
  ) : null

  return (
    <Dialog
      visible
      title="Create API token"
      description={canManage ? 'Create a personal token, or select a non-login service account for an integration. The secret is shown only once.' : `${kindDescription} Paste it with this workspace's URL in the other instance. The secret is shown only once.`}
      onClose={onClose}
      footer={
        <>
          <Button label="Cancel" variant="outline" onPress={onClose} />
          <Button label="Create token" disabled={create.isPending || !ready} onPress={submit} />
        </>
      }
    >
      <View className="gap-4">
        <Input label="Name" required value={name} maxLength={100} onChangeText={setName} placeholder={access ? 'Discord bot' : 'Orbit import'} autoCorrect={false} returnKeyType="done" onSubmitEditing={submit} />
        <View className="gap-2">
          <FieldLabel>Expiration</FieldLabel>
          <Select label="Expiration" value={expiration} options={EXPIRATION_OPTIONS} onChange={setExpiration} />
        </View>
        {canManage ? (
          <View className="gap-2">
            {kindDescription ? <LabelTip label="Token type" text={kindDescription} /> : <FieldLabel>Token type</FieldLabel>}
            <Select label="Token type" value={kind} options={TOKEN_KINDS} onChange={setKind} />
          </View>
        ) : null}
        {access ? (
          <>
            {/* a choice card: the whole card toggles the checkbox and tints while checked */}
            <Pressable
              accessibilityRole="checkbox"
              accessibilityLabel="Use a service account"
              accessibilityState={{ checked: serviceAccount }}
              onPress={() => selectServiceAccount(!serviceAccount)}
              className={`flex-row gap-2 rounded-lg border p-2.5 ${serviceAccount ? 'border-primary/20 bg-primary/10' : 'border-border active:bg-muted/50'}`}
            >
              <View className="pt-0.5">
                <Checkbox checked={serviceAccount} />
              </View>
              <View className="flex-1">
                <LabelTip label="Use a service account" text="For bots, such as a Discord bot. Changes show as made by this account, not by you. Tokens with the same name share one account." />
              </View>
            </Pressable>
            <AccessPicker resources={tokenResources(serviceAccount)} scopes={scopes} onChange={(next) => setScopes(next.includes('tasks:write') ? next : next.filter((scope) => scope !== 'tasks:import'))} details={{ Tasks: projectPicker || importMode ? <View className="gap-3">{projectPicker}{importMode}</View> : null }} />
            {serviceAccount ? null : (
              <Pressable
                accessibilityRole="checkbox"
                accessibilityLabel="Manage webhooks"
                accessibilityState={{ checked: scopes.includes('webhooks:manage') }}
                onPress={() => setScopes(scopes.includes('webhooks:manage') ? scopes.filter((scope) => scope !== 'webhooks:manage') : [...scopes, 'webhooks:manage'])}
                className="flex-row items-center gap-2"
              >
                <Checkbox checked={scopes.includes('webhooks:manage')} />
                <View className="flex-1">
                  <LabelTip label="Manage webhooks" text="Lists, creates, changes and deletes the workspace's outgoing webhooks through the REST API. Works only while you are a workspace owner or admin." />
                </View>
              </Pressable>
            )}
          </>
        ) : null}
        {create.isError ? <Text className="text-[14px] leading-[20px] text-destructive">The API token could not be created.</Text> : null}
      </View>
    </Dialog>
  )
}

function TokenRow({ token, first, projectNames, disabled, onRevoke }: { token: ApiTokenRecord; first: boolean; projectNames: ReadonlyMap<string, string>; disabled: boolean; onRevoke: () => void }) {
  const expired = isExpired(token.expires_at)
  const expiry = token.expires_at ? `${expired ? 'expired' : 'expires'} ${shortDate(token.expires_at)}` : 'never expires'
  return (
    <SettingsRow first={first}>
      <RowIcon icon="key" />
      <View className="min-w-0 flex-1 gap-0.5">
        <View className="flex-row flex-wrap items-center gap-2">
          <Text className="font-noto-medium text-[13px] text-foreground">{token.name}</Text>
          {expired ? <Badge label="Expired" tone="destructive" /> : null}
        </View>
        <Text className="text-[12px] text-muted-foreground/70">{tokenSummary(token, projectNames, relativeTime(token.created_at), expiry)}</Text>
        {/* the web's scope badges sit beside the text; a phone row has no room, so they wrap under it */}
        <View className="mt-1 flex-row flex-wrap gap-1">
          {token.scopes.map((scope) => (
            <Badge key={scope} label={scope} tone="secondary" />
          ))}
        </View>
      </View>
      <Button label="Revoke" variant="ghost" disabled={disabled} onPress={onRevoke} />
    </SettingsRow>
  )
}

/** The web `AccessPicker`: one row per resource with No access / Read / Write; `details` shows under a row, such as the project list of Tasks. */
function AccessPicker({ resources, scopes, onChange, details }: { resources: ScopeResource[]; scopes: ApiTokenScope[]; onChange: (scopes: ApiTokenScope[]) => void; details: Record<string, ReactNode> }) {
  return (
    <View accessibilityLabel="Access" className="gap-3">
      {resources.map((resource) => (
        <View key={resource.name} className="gap-3">
          <View className="flex-row items-center justify-between gap-3">
            <View className="min-w-0 flex-1">
              <LabelTip label={resource.name} text={resource.hint} className="font-noto-medium text-[14px] leading-[20px]" />
            </View>
            <Toggles
              filled
              label={resource.name}
              value={accessLevel(resource, scopes)}
              options={LEVELS.map((level) => ({ ...level, disabled: !levelEnabled(resource, level.value) }))}
              onChange={(level) => onChange(withAccessLevel(resource, scopes, level))}
            />
          </View>
          {details[resource.name] ? <View className="border-l border-border pl-4">{details[resource.name]}</View> : null}
        </View>
      ))}
    </View>
  )
}
