import { useState } from 'react'
import { toast } from 'sonner'
import type { AssistantModelBody, AssistantWorkspaceSettings } from '@orbit/api/generated/types.gen'
import { InfoTip } from '@/components/common/InfoTip'
import { SettingsCard } from '@/components/common/SettingsCard'
import { Button } from '@/components/ui/button'
import { LoadingText } from '@/components/ui/spinner'
import { Switch } from '@/components/ui/switch'
import { ModelForm, problemText } from '@/features/assistant/ModelForm'
import { useSaveWorkspaceAI, useTestWorkspaceAI, useWorkspaceAI } from '@/features/assistant/settingsApi'
import { SettingsRow } from '@/features/settings/components/SettingsParts'
import { useCan } from '@/features/workspaces/permissions'
import { useWorkspace } from '@/features/workspaces/workspaceContext'

/** The workspace's own model as the server has it, to send back unchanged (the key stays when left out). */
const savedOverride = (settings: AssistantWorkspaceSettings): AssistantModelBody | null =>
  settings.use_instance ? null : { provider: settings.provider, base_url: settings.base_url, model: settings.model }

/** Workspace settings → AI: whether members have the assistant, and which model it uses. Owners and admins only. */
export function WorkspaceAIPage() {
  const { workspace } = useWorkspace()
  const canManage = useCan('workspace.update')
  const settings = useWorkspaceAI(workspace.id, canManage)
  if (!canManage) return <SettingsCard title="AI assistant"><p className="text-[0.8125rem] text-muted-foreground">Only workspace owners and admins can change the AI settings.</p></SettingsCard>
  if (settings.isPending) return <SettingsCard title="AI assistant"><p><LoadingText>Loading settings…</LoadingText></p></SettingsCard>
  if (settings.isError) return <SettingsCard title="AI assistant"><p role="alert">{problemText(settings.error, 'Settings could not be loaded.')} <Button variant="ghost" onClick={() => void settings.refetch()}>Retry</Button></p></SettingsCard>
  return <WorkspaceAISettings workspaceId={workspace.id} settings={settings.data} />
}

function WorkspaceAISettings({ workspaceId, settings }: { workspaceId: string; settings: AssistantWorkspaceSettings }) {
  const save = useSaveWorkspaceAI(workspaceId)
  const test = useTestWorkspaceAI(workspaceId)
  const fail = (fallback: string) => (error: unknown) => toast.error(problemText(error, fallback))
  // without an instance model the workspace must bring its own
  const useInstance = settings.use_instance && settings.instance_configured
  const hasModel = useInstance || !settings.use_instance
  // switched off and not saved yet: the form for the workspace's own model shows
  const [ownModelRequested, setOwnModel] = useState(false)
  return (
    <>
      <SettingsCard title="AI assistant" description="The assistant works across tasks, docs and mail for each member, with that member's access. Risky changes wait for their approval." flush>
        <SettingsRow className="flex-nowrap">
          <div className="flex min-w-0 flex-1 flex-col gap-0.5 text-[0.8125rem]">
            <span className="font-medium text-foreground">Enabled</span>
            {settings.enabled && !hasModel ? <span className="text-xs text-muted-foreground">Choose a model below to turn it on.</span> : null}
          </div>
          <Switch
            aria-label="Enabled"
            checked={settings.enabled}
            disabled={save.isPending}
            onCheckedChange={(enabled: boolean) =>
              save.mutate({ enabled, override: savedOverride(settings) }, { onSuccess: () => toast(enabled ? 'Assistant turned on' : 'Assistant turned off'), onError: fail('The setting could not be saved.') })
            }
          />
        </SettingsRow>
        <SettingsRow className="flex-nowrap">
          <div className="flex min-w-0 flex-1 flex-col gap-0.5 text-[0.8125rem]">
            <span className="inline-flex items-center gap-1.5 font-medium text-foreground">
              Use the instance model <InfoTip text="The model the server's administrator set in Admin → AI. Off: this workspace uses its own provider and key." />
            </span>
            {settings.instance_configured ? null : <span className="text-xs text-muted-foreground">This server has no model of its own. Add one below.</span>}
          </div>
          <Switch
            aria-label="Use the instance model"
            checked={useInstance && !ownModelRequested}
            disabled={save.isPending || !settings.instance_configured}
            onCheckedChange={(checked: boolean) => {
              // off shows the form; the workspace's model is saved from there
              if (checked) save.mutate({ enabled: settings.enabled, override: null }, { onSuccess: () => toast('Using the instance model'), onError: fail('The setting could not be saved.') })
              setOwnModel(!checked)
            }}
          />
        </SettingsRow>
      </SettingsCard>
      {!useInstance || ownModelRequested ? (
        <SettingsCard title="Workspace model" description="This workspace's own provider and key. Its members' messages and tool results go to this provider.">
          <ModelForm
            key={`${settings.provider}:${settings.model}:${settings.key_hint}`}
            idPrefix="workspace-ai"
            publicOnly
            saved={settings.use_instance ? { provider: '', base_url: '', model: '', has_key: false, key_hint: '' } : settings}
            saving={save.isPending}
            submitLabel="Save model"
            onTest={(body) => test.mutateAsync(body)}
            onSave={(body) => save.mutate({ enabled: settings.enabled, override: body }, { onSuccess: () => toast('Workspace model saved'), onError: fail('The model could not be saved.') })}
          />
        </SettingsCard>
      ) : null}
    </>
  )
}
