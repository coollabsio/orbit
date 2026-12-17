import { useState } from 'react'
import { View } from 'react-native'

import { ModelForm } from '../../../components/settings/ModelForm'
import { Note, OptionHint, OptionText, SettingsCard, SettingsRow, SettingsShell, Toggle, WORKSPACE_NAV } from '../../../components/settings/Shell'
import { type AssistantWorkspaceSettings, savedOverride } from '../../../data/assistant-api'
import { useSaveWorkspaceAI, useTestWorkspaceAI, useWorkspaceAI } from '../../../hooks/assistant'
import { useOrbit } from '../../../orbit-context'
import { errorMessage } from '../../../session-context'
import { Button } from '../../../ui'

const TITLE = 'AI assistant'

/** The web's Workspace settings → AI assistant: whether members have the assistant, and which model it uses. Owners and admins only. */
export default function WorkspaceAIScreen() {
  const { workspace } = useOrbit()
  const canManage = workspace.permissions.includes('workspace.update')
  const settings = useWorkspaceAI(canManage)
  return (
    <SettingsShell title="Settings" nav={WORKSPACE_NAV} onRefresh={canManage ? () => settings.refetch() : undefined}>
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
        <WorkspaceAISettings settings={settings.data} />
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
