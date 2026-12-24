import { errorMessage } from '../../session-context'
import type { ApiTokenScope } from '@orbit/api/generated/types.gen'
import { type ReactNode, useState } from 'react'
import { Pressable, View } from 'react-native'

import { type AccessLevel, accessLevel, EXPIRATION_OPTIONS, type ExpirationValue, levelEnabled, type ScopeResource, TOKEN_KINDS, type TokenKind, tokenResources, withAccessLevel } from '../../data/workspace-settings-api'
import { useApiTokenWrites } from '../../hooks/workspace-settings'
import { Button, Input, LabelTip, Text } from '../../ui'
import { Dialog } from './Dialog'
import { Checkbox, CheckRow, ProjectPicker } from './ProjectPicker'
import { FieldLabel, Select } from './Shell'
import { Toggles } from './Toggles'

const LEVELS: { value: AccessLevel; label: string }[] = [
  { value: 'none', label: 'No access' },
  { value: 'read', label: 'Read' },
  { value: 'write', label: 'Write' },
]

/**
 * The web's Create API token dialog. With `agent`, the token acts as that agent: access scopes only, no service account
 * and no webhook management.
 */
export function CreateTokenDialog({ canManage, integration, agent, projects, projectsLoading, onClose, onCreated }: { canManage: boolean; integration?: string; agent?: { id: string; name: string }; projects: { id: string; name: string }[]; projectsLoading: boolean; onClose: () => void; onCreated: (token: string) => void }) {
  const { create } = useApiTokenWrites()
  const [name, setName] = useState(integration ?? '')
  const [projectIds, setProjectIds] = useState<string[]>([])
  const [allProjects, setAllProjects] = useState(false)
  const [scopes, setScopes] = useState<ApiTokenScope[]>(['tasks:read'])
  const [chosenKind, setKind] = useState<TokenKind>('access')
  // members may create only a personal export token
  // an agent's token has access scopes only
  const kind: TokenKind = agent ? 'access' : canManage ? chosenKind : 'workspace:export:personal'
  const access = kind === 'access'
  const kindDescription = TOKEN_KINDS.find((option) => option.value === kind)?.description
  const [serviceAccount, setServiceAccount] = useState(Boolean(integration))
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
      { name: name.trim(), projectIds: taskScope && !allProjects ? projectIds : [], allProjects: taskScope && allProjects, scopes: access ? scopes : [kind], serviceAccount: !agent && access && serviceAccount, expiresInDays: expiration === 'never' ? null : Number(expiration), agentId: agent?.id ?? null },
      {
        onSuccess: (issued) => {
          onCreated(issued.token)
          onClose()
        },
      },
    )
  }

  // the secret reaches the parent only through this dialog's onSuccess, so the dialog stays open until creation settles
  const close = () => {
    if (!create.isPending) onClose()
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

  const importMode = scopes.includes('tasks:write') && !agent ? (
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
      title={agent ? `Create token for ${agent.name}` : integration ? `Create token for ${integration}` : 'Create API token'}
      description={agent ? `The token acts as ${agent.name}: changes show as made by the agent. The secret is shown only once.` : integration ? 'This token gives the integration access to tasks. Copy the secret when it appears.' : canManage ? 'Create a personal token or an integration token. The secret is shown only once.' : `${kindDescription} Paste it with this workspace's URL in the other instance. The secret is shown only once.`}
      onClose={close}
      footer={
        <>
          <Button label="Cancel" variant="outline" disabled={create.isPending} onPress={close} />
          <Button label="Create token" disabled={create.isPending || !ready} onPress={submit} />
        </>
      }
    >
      <View className="gap-4">
        <Input editable={!integration} label="Name" required value={name} maxLength={100} onChangeText={setName} placeholder={access ? 'GitHub sync' : 'Orbit import'} autoCorrect={false} returnKeyType="done" onSubmitEditing={submit} />
        <View className="gap-2">
          <FieldLabel>Expiration</FieldLabel>
          <Select label="Expiration" value={expiration} options={EXPIRATION_OPTIONS} onChange={setExpiration} />
        </View>
        {canManage && !agent && !integration ? (
          <View className="gap-2">
            {kindDescription ? <LabelTip label="Token type" text={kindDescription} /> : <FieldLabel>Token type</FieldLabel>}
            <Select label="Token type" value={kind} options={TOKEN_KINDS} onChange={setKind} />
          </View>
        ) : null}
        {access ? (
          <>
            {/* a choice card: the whole card toggles the checkbox and tints while checked */}
            {agent || integration ? null : (
              <Pressable
                accessibilityRole="checkbox"
                accessibilityLabel="Use an integration"
                accessibilityState={{ checked: serviceAccount }}
                onPress={() => selectServiceAccount(!serviceAccount)}
                className={`flex-row gap-2 rounded-lg border p-2.5 ${serviceAccount ? 'border-primary/20 bg-primary/10' : 'border-border active:bg-muted/50'}`}
              >
                <View className="pt-0.5">
                  <Checkbox checked={serviceAccount} />
                </View>
                <View className="flex-1">
                  <LabelTip label="Use an integration" text="The token name identifies the integration. Use the same name to reuse an existing integration. Integration tokens can access tasks only and do not send notifications." />
                </View>
              </Pressable>
            )}
            <AccessPicker resources={tokenResources(serviceAccount, Boolean(agent))} scopes={scopes} onChange={(next) => setScopes(next.includes('tasks:write') ? next : next.filter((scope) => scope !== 'tasks:import'))} details={{ Tasks: projectPicker || importMode ? <View className="gap-3">{projectPicker}{importMode}</View> : null }} />
            {serviceAccount || agent ? null : (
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
        {create.isError ? <Text className="text-[14px] leading-[20px] text-destructive">{errorMessage(create.error)}</Text> : null}
      </View>
    </Dialog>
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
