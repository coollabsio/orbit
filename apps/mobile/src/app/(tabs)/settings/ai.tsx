import { limitsText, messageCount, usageLine } from '@orbit/assistant'
import { useState } from 'react'
import { View } from 'react-native'

import { ModelForm } from '../../../components/settings/ModelForm'
import { Note, OptionHint, OptionText, SettingsCard, SettingsRow, SettingsShell, Toggle, WORKSPACE_NAV } from '../../../components/settings/Shell'
import { type AssistantUsage, type AssistantWorkspaceSettings, savedOverride } from '../../../data/assistant-api'
import { useAssistantUsage, useSaveWorkspaceAI, useSaveWorkspaceLimit, useTestWorkspaceAI, useWorkspaceAI } from '../../../hooks/assistant'
import { useOrbit } from '../../../orbit-context'
import { errorMessage } from '../../../session-context'
import { Avatar, Button, Input, Text } from '../../../ui'

const TITLE = 'AI assistant'

/** The web's Workspace settings → AI assistant: whether members have the assistant, and which model it uses. Owners and admins only. */
export default function WorkspaceAIScreen() {
  const { workspace } = useOrbit()
  const canManage = workspace.permissions.includes('workspace.update')
  const settings = useWorkspaceAI(canManage)
  const usage = useAssistantUsage(canManage)
  return (
    <SettingsShell title="Settings" nav={WORKSPACE_NAV} onRefresh={canManage ? () => Promise.all([settings.refetch(), usage.refetch()]) : undefined}>
      {!canManage ? (
        <SettingsCard title={TITLE}><Note>Only workspace owners and admins can change the AI settings.</Note></SettingsCard>
      ) : settings.isPending ? (
        <SettingsCard title={TITLE}><Note loading>Loading settings…</Note></SettingsCard>
      ) : settings.isError ? (
        <SettingsCard title={TITLE}>
          <View className="flex-row items-center gap-2">
            <Note error>{errorMessage(settings.error) || 'Settings could not be loaded.'}</Note>
            <Button label="Retry" variant="ghost" onPress={() => void settings.refetch()} />
          </View>
        </SettingsCard>
      ) : (
        <>
          <WorkspaceAISettings settings={settings.data} />
          <UsageCard />
        </>
      )}
    </SettingsShell>
  )
}

function WorkspaceAISettings({ settings }: { settings: AssistantWorkspaceSettings }) {
  const save = useSaveWorkspaceAI()
  const test = useTestWorkspaceAI()
  const [notice, setNotice] = useState<{ text: string; error?: boolean } | null>(null)
  const done = (text: string) => ({ onSuccess: () => setNotice({ text }), onError: (error: Error) => setNotice({ text: errorMessage(error), error: true }) })
  // without an instance model the workspace must bring its own
  const useInstance = settings.use_instance && settings.instance_configured
  const hasModel = useInstance || !settings.use_instance
  // switched off and not saved yet: the form for the workspace's own model shows
  const [ownModelRequested, setOwnModel] = useState(false)
  return (
    <>
      <SettingsCard title={TITLE} description="The assistant works across tasks, docs and mail for each member, with that member's access. Risky changes wait for their approval." flush>
        <SettingsRow first>
          <OptionText title="Enabled">{settings.enabled && !hasModel ? <OptionHint>Choose a model below to turn it on.</OptionHint> : null}</OptionText>
          <Toggle
            label="Enabled"
            value={settings.enabled}
            disabled={save.isPending}
            onChange={(enabled) => save.mutate({ enabled, override: savedOverride(settings) }, done(enabled ? 'Assistant turned on' : 'Assistant turned off'))}
          />
        </SettingsRow>
        <SettingsRow>
          <OptionText title="Use the instance model" help="The model the server's administrator set in Admin → AI. Off: this workspace uses its own provider and key.">
            {settings.instance_configured ? null : <OptionHint>This server has no model of its own. Add one below.</OptionHint>}
          </OptionText>
          <Toggle
            label="Use the instance model"
            value={useInstance && !ownModelRequested}
            disabled={save.isPending || !settings.instance_configured}
            onChange={(checked) => {
              // off shows the form; the workspace's model is saved from there
              if (checked) save.mutate({ enabled: settings.enabled, override: null }, done('Using the instance model'))
              setOwnModel(!checked)
            }}
          />
        </SettingsRow>
      </SettingsCard>
      {notice ? <Note error={notice.error}>{notice.text}</Note> : null}
      {!useInstance || ownModelRequested ? (
        <SettingsCard title="Workspace model" description="This workspace's own provider and key. Its members' messages and tool results go to this provider.">
          <ModelForm
            key={`${settings.provider}:${settings.model}:${settings.key_hint}`}
            saved={settings.use_instance ? { provider: '', base_url: '', model: '', has_key: false, key_hint: '' } : settings}
            saving={save.isPending}
            submitLabel="Save model"
            publicOnly
            onTest={(body) => test.mutateAsync(body)}
            onSave={(body) => save.mutate({ enabled: settings.enabled, override: body }, done('Workspace model saved'))}
          />
        </SettingsCard>
      ) : null}
    </>
  )
}

const monthName = (at: number) => new Date(at).toLocaleString('en-US', { month: 'long', timeZone: 'UTC' })

/** The web's Usage this month: messages and tokens per member, the limits, and an installation admin's limit here. */
function UsageCard() {
  const usage = useAssistantUsage()
  return (
    <SettingsCard
      title="Usage this month"
      description="Messages members sent to the assistant since the first of the month (UTC), and the tokens the model used. Limits count only messages on the instance model; a workspace model has none."
      flush
      actions={usage.data ? <Text className="text-[12px] text-muted-foreground">{messageCount(usage.data.runs)}</Text> : undefined}
    >
      {usage.isPending ? <View className="p-4"><Note loading>Loading usage…</Note></View> : null}
      {usage.isError ? <View className="p-4"><Note error>Usage could not be loaded.</Note></View> : null}
      {usage.data ? <UsageRows usage={usage.data} /> : null}
    </SettingsCard>
  )
}

function UsageRows({ usage }: { usage: AssistantUsage }) {
  return (
    <>
      {usage.members.length === 0 ? <View className="p-4"><Note>No messages since {monthName(usage.month_start)} 1.</Note></View> : null}
      {usage.members.map((m, index) => (
        <SettingsRow key={m.user_id} first={index === 0}>
          <Avatar id={m.user_id} name={m.display_name} size={24} />
          <Text numberOfLines={1} className="flex-1 min-w-0 font-noto-medium text-[13px]">{m.display_name}</Text>
          <Text className="text-[12px] text-muted-foreground">{usageLine(m.runs, m.input_tokens + m.output_tokens)}</Text>
        </SettingsRow>
      ))}
      <SettingsRow first={usage.members.length === 0}>
        <View className="flex-1 min-w-0 gap-3">
          <Text className="text-[12px] leading-[17px] text-muted-foreground">{limitsText(usage.user_limit, usage.workspace_limit)}</Text>
          {usage.can_override ? <LimitForm saved={usage.override} /> : null}
        </View>
      </SettingsRow>
    </>
  )
}

/** An installation admin's monthly limit for this workspace, in place of the instance's; empty uses the instance's. */
function LimitForm({ saved }: { saved: number | null }) {
  const save = useSaveWorkspaceLimit()
  const [value, setValue] = useState(saved === null ? '' : String(saved))
  const limit = value.trim() === '' ? null : Number(value)
  const valid = limit === null || (Number.isInteger(limit) && limit >= 0)
  return (
    <View className="gap-2">
      <Input
        label="Monthly limit for this workspace"
        help="Messages a month on the instance model, in place of the limit in Admin → AI. Only installation administrators see this. Leave empty to use the instance limit."
        keyboardType="number-pad"
        placeholder="Instance limit"
        value={value}
        onChangeText={(text) => {
          save.reset()
          setValue(text)
        }}
      />
      {!valid ? <Note error>Enter a whole number, or leave the field empty.</Note> : null}
      {save.isError ? <Note error>{errorMessage(save.error)}</Note> : null}
      {save.isSuccess ? <Note>{limit === null ? 'Using the instance limit.' : 'Limit saved.'}</Note> : null}
      <View className="flex-row justify-end">
        <Button label="Save limit" variant="outline" size="sm" loading={save.isPending} disabled={!valid} onPress={() => save.mutate(limit)} />
      </View>
    </View>
  )
}
