import { useState } from 'react'
import { View } from 'react-native'

import { ConfirmDialog, type ConfirmRequest } from '../../../../components/settings/Dialog'
import { ModelForm } from '../../../../components/settings/ModelForm'
import { AdminShell, Note, SettingsCard } from '../../../../components/settings/Shell'
import type { AssistantInstanceSettings } from '../../../../data/assistant-api'
import { useInstanceAI, useSaveInstanceAI, useTestInstanceAI } from '../../../../hooks/assistant'
import { errorMessage } from '../../../../session-context'
import { Button, Input } from '../../../../ui'

/** The web's Admin → AI: the model every workspace uses unless it sets its own, and the limits of the assistant. */
export default function AdminAIScreen() {
  const settings = useInstanceAI()
  return (
    <AdminShell onRefresh={() => settings.refetch()}>
      {settings.isPending ? <SettingsCard title="AI model"><Note loading>Loading settings…</Note></SettingsCard> : null}
      {settings.isError ? (
        <SettingsCard title="AI model">
          <View className="flex-row items-center gap-2">
            <Note error>{errorMessage(settings.error) || 'Settings could not be loaded.'}</Note>
            <Button label="Retry" variant="ghost" onPress={() => void settings.refetch()} />
          </View>
        </SettingsCard>
      ) : null}
      {settings.data ? (
        <>
          {/* remount on save, so the form shows what the server stored */}
          <InstanceModelCard key={`${settings.data.provider}:${settings.data.model}:${settings.data.key_hint}`} settings={settings.data} />
          <LimitsCard key={settings.data.step_cap} settings={settings.data} />
        </>
      ) : null}
    </AdminShell>
  )
}

function InstanceModelCard({ settings }: { settings: AssistantInstanceSettings }) {
  const save = useSaveInstanceAI()
  const test = useTestInstanceAI()
  const [confirm, setConfirm] = useState<ConfirmRequest | null>(null)
  const [notice, setNotice] = useState<{ text: string; error?: boolean } | null>(null)
  const done = (text: string) => ({ onSuccess: () => setNotice({ text }), onError: (error: Error) => setNotice({ text: errorMessage(error), error: true }) })
  const configured = settings.provider !== ''
  return (
    <SettingsCard
      title="AI model"
      description="The model of the assistant in every workspace that does not set its own. Messages, page context and tool results go to this provider."
      actions={
        configured ? (
          <Button
            label="Remove model"
            variant="destructive"
            size="sm"
            onPress={() =>
              setConfirm({
                title: 'Remove the AI model?',
                description: 'Workspaces without a model of their own can no longer use the assistant.',
                confirmLabel: 'Remove',
                danger: true,
                onConfirm: () => save.mutate({ provider: '' }, done('AI model removed')),
              })
            }
          />
        ) : null
      }
    >
      <ModelForm
        saved={settings}
        saving={save.isPending}
        submitLabel="Save model"
        onTest={(body) => test.mutateAsync(body)}
        onSave={(body) => save.mutate(body, done('AI model saved'))}
        onRemoveKey={() => save.mutate({ provider: settings.provider, base_url: settings.base_url, model: settings.model, api_key: null }, done('Key removed'))}
      >
        {notice ? <Note error={notice.error}>{notice.text}</Note> : null}
      </ModelForm>
      <ConfirmDialog request={confirm} onClose={() => setConfirm(null)} />
    </SettingsCard>
  )
}

// Run quotas and the upload limit are stored, but nothing counts them before M3; only the step limit shows here.
function LimitsCard({ settings }: { settings: AssistantInstanceSettings }) {
  const save = useSaveInstanceAI()
  const [stepCap, setStepCap] = useState(String(settings.step_cap))
  const steps = Number(stepCap)
  const valid = Number.isInteger(steps) && steps >= 1 && steps <= 100
  return (
    <SettingsCard title="Limits" description="How far one answer of the assistant may go.">
      <View className="gap-4">
        <Input
          label="Steps per answer"
          required
          help="The most model calls one answer may make, from 1 to 100. An answer that reaches it stops and says so."
          keyboardType="number-pad"
          value={stepCap}
          onChangeText={(value) => {
            save.reset()
            setStepCap(value)
          }}
        />
        {!valid ? <Note error>Enter a whole number from 1 to 100.</Note> : null}
        {save.isError ? <Note error>{errorMessage(save.error)}</Note> : null}
        {save.isSuccess ? <Note>Limits saved.</Note> : null}
        <View className="flex-row justify-end">
          <Button
            label={save.isPending ? 'Saving…' : 'Save limits'}
            disabled={save.isPending || !valid}
            // the model goes back as it is saved: an empty provider would remove it
            onPress={() => save.mutate({ provider: settings.provider, base_url: settings.base_url, model: settings.model, step_cap: steps })}
          />
        </View>
      </View>
    </SettingsCard>
  )
}
