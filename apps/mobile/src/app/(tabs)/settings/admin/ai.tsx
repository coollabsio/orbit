import { messageCount } from '@orbit/assistant'
import { useState } from 'react'
import { View } from 'react-native'

import { ConfirmDialog, type ConfirmRequest } from '../../../../components/settings/Dialog'
import { ModelForm } from '../../../../components/settings/ModelForm'
import { WorkspaceLimitForm } from '../../../../components/assistant/WorkspaceLimitForm'
import { AdminShell, Note, RowText, SettingsCard, SettingsRow } from '../../../../components/settings/Shell'
import type { AssistantInstanceSettings } from '../../../../data/assistant-api'
import { useInstanceAI, useSaveInstanceAI, useTestInstanceAI, useWorkspaceLimits } from '../../../../hooks/assistant'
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
          <LimitsCard key={`${settings.data.step_cap}:${settings.data.upload_limit_bytes}:${settings.data.user_runs_per_month}:${settings.data.workspace_runs_per_month}`} settings={settings.data} />
          <WorkspacesCard instanceLimit={settings.data.workspace_runs_per_month ?? null} />
        </>
      ) : null}
    </AdminShell>
  )
}

/** Each workspace's messages on the instance model this month, with an installation admin's limit for it. */
function WorkspacesCard({ instanceLimit }: { instanceLimit: number | null }) {
  const limits = useWorkspaceLimits()
  const [editing, setEditing] = useState<string | null>(null)
  return (
    <SettingsCard title="Workspaces" description="Each workspace's messages on the instance model this month, the busiest first. Set a limit for one workspace in place of Messages per workspace each month." flush>
      {limits.isPending ? <View className="px-4 py-3"><Note loading>Loading workspaces…</Note></View> : null}
      {limits.isError ? (
        <View className="flex-row items-center gap-2 px-4 py-3">
          <Note error>{errorMessage(limits.error) || 'The workspaces could not be loaded.'}</Note>
          <Button label="Retry" variant="ghost" onPress={() => void limits.refetch()} />
        </View>
      ) : null}
      {limits.data?.items.map((item, index) => {
        const own = item.runs_per_month_override
        const limitLine = own !== null ? `Limit ${own} for this workspace` : instanceLimit !== null ? `Instance limit, ${instanceLimit}` : 'No limit'
        return (
          <View key={item.workspace_id}>
            <SettingsRow first={index === 0}>
              <RowText title={item.workspace_name} subtitle={`${messageCount(item.used)} this month. ${limitLine}.`} />
              {editing !== item.workspace_id ? <Button label="Set limit" variant="ghost" size="sm" onPress={() => setEditing(item.workspace_id)} /> : null}
            </SettingsRow>
            {editing === item.workspace_id ? (
              <View className="px-4 pb-3">
                <WorkspaceLimitForm workspaceId={item.workspace_id} workspaceName={item.workspace_name} saved={own} onSaved={() => setEditing(null)} />
              </View>
            ) : null}
          </View>
        )
      })}
    </SettingsCard>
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

/** A monthly limit field's value: empty is no limit. */
const limitValue = (text: string): number | null => (text.trim() === '' ? null : Number(text))
const limitText = (limit: number | null | undefined) => (limit === null || limit === undefined ? '' : String(limit))
const validLimit = (text: string) => {
  const limit = limitValue(text)
  return limit === null || (Number.isInteger(limit) && limit >= 0)
}

const MB = 1024 * 1024

function LimitsCard({ settings }: { settings: AssistantInstanceSettings }) {
  const save = useSaveInstanceAI()
  const [stepCap, setStepCap] = useState(String(settings.step_cap))
  const [fileMB, setFileMB] = useState(String(Math.max(1, Math.round(settings.upload_limit_bytes / MB))))
  const [userRuns, setUserRuns] = useState(limitText(settings.user_runs_per_month))
  const [workspaceRuns, setWorkspaceRuns] = useState(limitText(settings.workspace_runs_per_month))
  const steps = Number(stepCap)
  const stepsValid = Number.isInteger(steps) && steps >= 1 && steps <= 100
  const mb = Number(fileMB)
  const fileValid = Number.isInteger(mb) && mb >= 1 && mb <= 100
  const valid = stepsValid && fileValid && validLimit(userRuns) && validLimit(workspaceRuns)
  return (
    <SettingsCard title="Limits" description="How far one answer of the assistant may go, how large a file members may attach, and how many messages members may send on the instance model each month.">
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
        {!stepsValid ? <Note error>Enter a whole number from 1 to 100.</Note> : null}
        <Input
          label="Largest file (MB)"
          required
          help="The largest image, PDF or text file a member may attach to a message, from 1 to 100 MB. Files also count toward the workspace's storage."
          keyboardType="number-pad"
          value={fileMB}
          onChangeText={(value) => {
            save.reset()
            setFileMB(value)
          }}
        />
        {!fileValid ? <Note error>Enter a whole number of MB from 1 to 100.</Note> : null}
        <Input
          label="Messages per member each month"
          help="How many messages one member may send to the assistant in a workspace each calendar month (UTC). Only the instance model counts; a workspace's own model has no limit. Empty: no limit."
          keyboardType="number-pad"
          placeholder="No limit"
          value={userRuns}
          onChangeText={(value) => {
            save.reset()
            setUserRuns(value)
          }}
        />
        <Input
          label="Messages per workspace each month"
          help="How many messages all members of one workspace may send together each calendar month (UTC), on the instance model. Set another limit for one workspace under Workspaces below. Empty: no limit."
          keyboardType="number-pad"
          placeholder="No limit"
          value={workspaceRuns}
          onChangeText={(value) => {
            save.reset()
            setWorkspaceRuns(value)
          }}
        />
        {!validLimit(userRuns) || !validLimit(workspaceRuns) ? <Note error>Enter a whole number, or leave the field empty for no limit.</Note> : null}
        {save.isError ? <Note error>{errorMessage(save.error)}</Note> : null}
        {save.isSuccess ? <Note>Limits saved.</Note> : null}
        <View className="flex-row justify-end">
          <Button
            label={save.isPending ? 'Saving…' : 'Save limits'}
            disabled={save.isPending || !valid}
            // the model goes back as it is saved: an empty provider would remove it
            onPress={() =>
              save.mutate({
                provider: settings.provider, base_url: settings.base_url, model: settings.model, step_cap: steps, upload_limit_bytes: mb * MB,
                user_runs_per_month: limitValue(userRuns), workspace_runs_per_month: limitValue(workspaceRuns),
              })
            }
          />
        </View>
      </View>
    </SettingsCard>
  )
}
