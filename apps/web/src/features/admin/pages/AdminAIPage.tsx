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
import { useInstanceAI, useSaveInstanceAI, useTestInstanceAI } from '@/features/assistant/settingsApi'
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
      <LimitsCard key={settings.data.step_cap} settings={settings.data} />
    </>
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

// Run quotas and the upload limit are stored, but nothing counts them before M3; only the step limit shows here.
function LimitsCard({ settings }: { settings: AssistantInstanceSettings }) {
  const save = useSaveInstanceAI()
  const [stepCap, setStepCap] = useState(String(settings.step_cap))
  const submit = (event: FormEvent) => {
    event.preventDefault()
    // the model goes back as it is saved: an empty provider would remove it
    save.mutate(
      { provider: settings.provider, base_url: settings.base_url, model: settings.model, step_cap: Number(stepCap) },
      {
        onSuccess: () => toast('Limits saved'),
        onError: (error) => toast.error(problemText(error, 'The limits could not be saved.')),
      },
    )
  }
  return (
    <form onSubmit={submit}>
      <SettingsCard title="Limits" description="How far one answer of the assistant may go.">
        <FieldGrid>
          <Field>
            <FieldLabel htmlFor="ai-step-cap">Steps per answer <InfoTip text="The most model calls one answer may make, from 1 to 100. An answer that reaches it stops and says so." /></FieldLabel>
            <Input id="ai-step-cap" type="number" min={1} max={100} required value={stepCap} onChange={(event) => setStepCap(event.target.value)} />
          </Field>
        </FieldGrid>
        <div className="mt-4 flex justify-end">
          <Button type="submit" disabled={save.isPending}>{save.isPending ? 'Saving…' : 'Save limits'}</Button>
        </div>
      </SettingsCard>
    </form>
  )
}
