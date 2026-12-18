import { useState, type FormEvent } from 'react'
import { toast } from 'sonner'
import type { AssistantInstanceSettings } from '@orbit/api/generated/types.gen'
import { confirmAction } from '@/components/common/confirmAction'
import { InfoTip } from '@/components/common/InfoTip'
import { SettingsCard } from '@/components/common/SettingsCard'
import { Button } from '@/components/ui/button'
import { Field, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { LoadingText } from '@/components/ui/spinner'
import { ModelForm, problemText } from '@/features/assistant/ModelForm'
import { messageCount } from '@orbit/assistant'
import { useInstanceAI, useSaveInstanceAI, useTestInstanceAI, useWorkspaceLimits } from '@/features/assistant/settingsApi'
import { WorkspaceLimitForm } from '@/features/assistant/WorkspaceLimitForm'
import { FieldGrid } from '@/features/settings/components/SettingsParts'

/** Admin → AI: the model every workspace uses unless it sets its own, and the limits of the assistant. */
export function AdminAIPage() {
  const settings = useInstanceAI()
  if (settings.isPending) return <SettingsCard title="AI model"><p><LoadingText>Loading settings…</LoadingText></p></SettingsCard>
  if (settings.isError) return <SettingsCard title="AI model"><p role="alert">{problemText(settings.error, 'Settings could not be loaded.')} <Button variant="ghost" onClick={() => void settings.refetch()}>Retry</Button></p></SettingsCard>
  return (
    <>
      {/* remount on save, so the form shows what the server stored */}
      <InstanceModelCard key={`${settings.data.provider}:${settings.data.model}:${settings.data.key_hint}`} settings={settings.data} />
      <LimitsCard key={`${settings.data.step_cap}:${settings.data.upload_limit_bytes}:${settings.data.user_runs_per_month}:${settings.data.workspace_runs_per_month}`} settings={settings.data} />
      <WorkspacesCard instanceLimit={settings.data.workspace_runs_per_month ?? null} />
    </>
  )
}

/** Each workspace's messages on the instance model this month, with an installation admin's limit for it. */
function WorkspacesCard({ instanceLimit }: { instanceLimit: number | null }) {
  const limits = useWorkspaceLimits()
  const [editing, setEditing] = useState<string | null>(null)
  return (
    <SettingsCard title="Workspaces" description="Each workspace's messages on the instance model this month, the busiest first. Set a limit for one workspace in place of Messages per workspace each month." flush>
      {limits.isPending ? <p className="m-0 p-4 text-sm text-muted-foreground"><LoadingText>Loading workspaces…</LoadingText></p> : null}
      {limits.isError ? (
        <p role="alert" className="m-0 p-4 text-sm text-destructive">
          {problemText(limits.error, 'The workspaces could not be loaded.')} <Button variant="ghost" onClick={() => void limits.refetch()}>Retry</Button>
        </p>
      ) : null}
      <ul className="m-0 flex list-none flex-col divide-y p-0">
        {limits.data?.items.map((item) => {
          const own = item.runs_per_month_override
          const limitLine = own !== null ? `Limit ${own} for this workspace` : instanceLimit !== null ? `Instance limit, ${instanceLimit}` : 'No limit'
          return (
            <li key={item.workspace_id} aria-label={item.workspace_name} className="flex flex-col gap-3 px-4 py-3">
              <div className="flex items-start gap-3">
                <div className="flex min-w-0 flex-1 flex-col gap-0.5">
                  <span className="truncate text-[0.8125rem] font-medium text-foreground">{item.workspace_name}</span>
                  <span className="text-xs text-muted-foreground tabular-nums">{messageCount(item.used)} this month</span>
                  <span className="text-xs text-muted-foreground tabular-nums">{limitLine}</span>
                </div>
                {editing !== item.workspace_id ? (
                  <Button type="button" variant="ghost" size="sm" aria-label={`Set limit for ${item.workspace_name}`} onClick={() => setEditing(item.workspace_id)}>Set limit</Button>
                ) : null}
              </div>
              {editing === item.workspace_id ? (
                <WorkspaceLimitForm workspaceId={item.workspace_id} workspaceName={item.workspace_name} saved={own} onSaved={() => setEditing(null)} />
              ) : null}
            </li>
          )
        })}
      </ul>
    </SettingsCard>
  )
}

function InstanceModelCard({ settings }: { settings: AssistantInstanceSettings }) {
  const save = useSaveInstanceAI()
  const test = useTestInstanceAI()
  const configured = settings.provider !== ''
  const remove = async () => {
    const confirmed = await confirmAction({
      title: 'Remove the AI model?',
      description: 'Workspaces without a model of their own can no longer use the assistant.',
      confirmLabel: 'Remove',
      danger: true,
    })
    if (!confirmed) return
    save.mutate({ provider: '' }, {
      onSuccess: () => toast('AI model removed'),
      onError: (error) => toast.error(problemText(error, 'The model could not be removed.')),
    })
  }
  return (
    <SettingsCard
      title="AI model"
      description="The model of the assistant in every workspace that does not set its own. Messages, page context and tool results go to this provider."
      actions={configured ? <Button variant="ghost" size="sm" className="text-destructive" onClick={() => void remove()}>Remove model</Button> : null}
    >
      <ModelForm
        idPrefix="instance-ai"
        saved={settings}
        saving={save.isPending}
        submitLabel="Save model"
        onTest={(body) => test.mutateAsync(body)}
        onSave={(body) =>
          save.mutate(body, {
            onSuccess: () => toast('AI model saved'),
            onError: (error) => toast.error(problemText(error, 'The model could not be saved.')),
          })
        }
        onRemoveKey={() =>
          save.mutate({ provider: settings.provider, base_url: settings.base_url, model: settings.model, api_key: null }, {
            onSuccess: () => toast('Key removed'),
            onError: (error) => toast.error(problemText(error, 'The key could not be removed.')),
          })
        }
      />
    </SettingsCard>
  )
}

/** A monthly limit field's value: empty is no limit. */
const limitValue = (text: string): number | null => (text.trim() === '' ? null : Number(text))
const limitText = (limit: number | null | undefined) => (limit === null || limit === undefined ? '' : String(limit))

const MB = 1024 * 1024

function LimitsCard({ settings }: { settings: AssistantInstanceSettings }) {
  const save = useSaveInstanceAI()
  const [stepCap, setStepCap] = useState(String(settings.step_cap))
  const [fileMB, setFileMB] = useState(String(Math.max(1, Math.round(settings.upload_limit_bytes / MB))))
  const [userRuns, setUserRuns] = useState(limitText(settings.user_runs_per_month))
  const [workspaceRuns, setWorkspaceRuns] = useState(limitText(settings.workspace_runs_per_month))
  const submit = (event: FormEvent) => {
    event.preventDefault()
    // the model goes back as it is saved: an empty provider would remove it
    save.mutate(
      {
        provider: settings.provider, base_url: settings.base_url, model: settings.model, step_cap: Number(stepCap), upload_limit_bytes: Number(fileMB) * MB,
        user_runs_per_month: limitValue(userRuns), workspace_runs_per_month: limitValue(workspaceRuns),
      },
      {
        onSuccess: () => toast('Limits saved'),
        onError: (error) => toast.error(problemText(error, 'The limits could not be saved.')),
      },
    )
  }
  return (
    <form onSubmit={submit}>
      <SettingsCard title="Limits" description="How far one answer of the assistant may go, how large a file members may attach, and how many messages members may send on the instance model each month.">
        <FieldGrid>
          <Field>
            <FieldLabel htmlFor="ai-step-cap">Steps per answer <InfoTip text="The most model calls one answer may make, from 1 to 100. An answer that reaches it stops and says so." /></FieldLabel>
            <Input id="ai-step-cap" type="number" min={1} max={100} required value={stepCap} onChange={(event) => setStepCap(event.target.value)} />
          </Field>
          <Field>
            <FieldLabel htmlFor="ai-file-mb">Largest file (MB) <InfoTip text="The largest image, PDF or text file a member may attach to a message, from 1 to 100 MB. Files also count toward the workspace's storage." /></FieldLabel>
            <Input id="ai-file-mb" type="number" min={1} max={100} step={1} required value={fileMB} onChange={(event) => setFileMB(event.target.value)} />
          </Field>
          <Field>
            <FieldLabel htmlFor="ai-user-runs">Messages per member each month <InfoTip text="How many messages one member may send to the assistant in a workspace each calendar month (UTC). Only the instance model counts; a workspace's own model has no limit. Empty: no limit." /></FieldLabel>
            <Input id="ai-user-runs" type="number" min={0} placeholder="No limit" value={userRuns} onChange={(event) => setUserRuns(event.target.value)} />
          </Field>
          <Field>
            <FieldLabel htmlFor="ai-workspace-runs">Messages per workspace each month <InfoTip text="How many messages all members of one workspace may send together each calendar month (UTC), on the instance model. Set another limit for one workspace under Workspaces below. Empty: no limit." /></FieldLabel>
            <Input id="ai-workspace-runs" type="number" min={0} placeholder="No limit" value={workspaceRuns} onChange={(event) => setWorkspaceRuns(event.target.value)} />
          </Field>
        </FieldGrid>
        <div className="mt-4 flex justify-end">
          <Button type="submit" disabled={save.isPending}>{save.isPending ? 'Saving…' : 'Save limits'}</Button>
        </div>
      </SettingsCard>
    </form>
  )
}
