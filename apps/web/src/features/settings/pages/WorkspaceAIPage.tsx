import { useState, type FormEvent } from 'react'
import { toast } from 'sonner'
import { limitsText, messageCount, usageLine } from '@orbit/assistant'
import type { AssistantModelBody, AssistantUsage, AssistantWorkspaceSettings } from '@orbit/api/generated/types.gen'
import { UserAvatar } from '@/components/common/UserAvatar'
import { InfoTip } from '@/components/common/InfoTip'
import { SettingsCard } from '@/components/common/SettingsCard'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { LoadingText } from '@/components/ui/spinner'
import { Switch } from '@/components/ui/switch'
import { ModelForm, problemText } from '@/features/assistant/ModelForm'
import { useAssistantUsage, useSaveWorkspaceAI, useSaveWorkspaceLimit, useTestWorkspaceAI, useWorkspaceAI } from '@/features/assistant/settingsApi'
import { userColor } from '@/features/workspaces/api'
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
  return (
    <>
      <WorkspaceAISettings workspaceId={workspace.id} settings={settings.data} />
      <UsageCard workspaceId={workspace.id} />
    </>
  )
}

const monthName = (at: number) => new Date(at).toLocaleString('en-US', { month: 'long', timeZone: 'UTC' })

/** This month's messages and tokens per member, the limits, and an installation admin's limit for this workspace. */
function UsageCard({ workspaceId }: { workspaceId: string }) {
  const usage = useAssistantUsage(workspaceId)
  return (
    <SettingsCard
      title="Usage this month"
      description="Messages members sent to the assistant since the first of the month (UTC), and the tokens the model used. Limits count only messages on the instance model; a workspace model has none."
      flush
      actions={usage.data ? <span className="text-xs text-muted-foreground tabular-nums">{messageCount(usage.data.runs)}</span> : null}
    >
      <div className="flex flex-col divide-y">
        {usage.isPending ? <SettingsRow><LoadingText>Loading usage…</LoadingText></SettingsRow> : null}
        {usage.isError ? <SettingsRow role="alert">Usage could not be loaded. <Button variant="ghost" onClick={() => void usage.refetch()}>Retry</Button></SettingsRow> : null}
        {usage.data ? <UsageRows workspaceId={workspaceId} usage={usage.data} /> : null}
      </div>
    </SettingsCard>
  )
}

function UsageRows({ workspaceId, usage }: { workspaceId: string; usage: AssistantUsage }) {
  return (
    <>
      {usage.members.length === 0 ? (
        <SettingsRow><span className="text-[0.8125rem] text-muted-foreground">No messages since {monthName(usage.month_start)} 1.</span></SettingsRow>
      ) : null}
      {usage.members.map((m) => (
        <SettingsRow key={m.user_id} className="flex-nowrap">
          <UserAvatar user={{ name: m.display_name, color: userColor(m.user_id) }} size={24} />
          <span className="min-w-0 flex-1 truncate text-[0.8125rem] font-medium text-foreground">{m.display_name}</span>
          <span className="shrink-0 text-xs text-muted-foreground tabular-nums">{usageLine(m.runs, m.input_tokens + m.output_tokens)}</span>
        </SettingsRow>
      ))}
      <SettingsRow className="flex-col items-stretch gap-3">
        <span className="text-xs text-muted-foreground">{limitsText(usage.user_limit, usage.workspace_limit)}</span>
        {usage.can_override ? <LimitForm workspaceId={workspaceId} saved={usage.override} /> : null}
      </SettingsRow>
    </>
  )
}

/** An installation admin's monthly limit for this workspace, in place of the instance's; empty uses the instance's. */
function LimitForm({ workspaceId, saved }: { workspaceId: string; saved: number | null }) {
  const save = useSaveWorkspaceLimit(workspaceId)
  const [value, setValue] = useState(saved === null ? '' : String(saved))
  const limit = value.trim() === '' ? null : Number(value)
  const valid = limit === null || (Number.isInteger(limit) && limit >= 0)
  function submit(event: FormEvent) {
    event.preventDefault()
    if (!valid) return
    save.mutate(limit, {
      onSuccess: () => toast(limit === null ? 'Using the instance limit' : 'Limit saved'),
      onError: (error) => toast.error(problemText(error, 'The limit could not be saved.')),
    })
  }
  return (
    <form className="flex flex-wrap items-end gap-2" onSubmit={submit}>
      <label className="flex min-w-0 flex-col gap-1.5 text-[0.8125rem] font-medium" htmlFor="assistant-workspace-limit">
        <span className="inline-flex items-center gap-1.5">
          Monthly limit for this workspace <InfoTip text="Messages a month on the instance model, in place of the limit in Admin → AI. Only installation administrators see this. Leave empty to use the instance limit." />
        </span>
        <Input id="assistant-workspace-limit" inputMode="numeric" className="w-40" placeholder="Instance limit" value={value} aria-invalid={!valid} onChange={(event) => setValue(event.target.value)} />
      </label>
      <Button type="submit" variant="outline" size="sm" disabled={!valid || save.isPending}>Save limit</Button>
    </form>
  )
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
