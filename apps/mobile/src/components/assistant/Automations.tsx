import { automationState, clockTime, defaultPlan, runAt, runStatusText, scheduleCron, scheduleKinds, schedulePlan, weekdayLabels, type ScheduleKind, type SchedulePlan } from '@orbit/assistant'
import { useState } from 'react'
import { Alert, Pressable, View } from 'react-native'

import type { AssistantAutomation } from '../../data/assistant-api'
import { useAutomationRuns, useAutomations, useAutomationWrites } from '../../hooks/assistant'
import { errorMessage } from '../../session-context'
import { Button, Input, Text } from '../../ui'
import { openInAssistant } from '../chat/Orbit'
import { ConfirmDialog, type ConfirmRequest, Dialog } from '../settings/Dialog'
import { FieldLabel, Note, Select, SettingsCard, SettingsRow, Toggle } from '../settings/Shell'

const MAX_NAME = 80
const MAX_INSTRUCTION = 2000
const kindOptions = scheduleKinds.map(({ kind, label }) => ({ value: kind, label }))

const failed = (title: string) => (error: Error) => Alert.alert(title, errorMessage(error))

/** Account → Assistant → Automations (the web's card): what the assistant runs on a schedule, as the member. */
export function Automations() {
  const automations = useAutomations()
  const writes = useAutomationWrites()
  const [editing, setEditing] = useState<AssistantAutomation | 'new' | null>(null)
  const [history, setHistory] = useState<AssistantAutomation | null>(null)
  const [confirm, setConfirm] = useState<ConfirmRequest | null>(null)
  const list = automations.data?.automations ?? []
  const limit = automations.data?.limit ?? 20

  const runNow = (automation: AssistantAutomation) =>
    writes.run.mutate(automation.id, {
      onSuccess: (started) =>
        Alert.alert(`${automation.name} is running`, 'The answer comes to your inbox.', [
          { text: 'Close', style: 'cancel' },
          { text: 'Open', onPress: () => openInAssistant(started.conversation_id) },
        ]),
      onError: failed('The automation could not start.'),
    })

  const remove = (automation: AssistantAutomation) =>
    setConfirm({
      title: `Delete ${automation.name}?`,
      description: 'It stops running. The conversations of its past runs stay in the assistant.',
      confirmLabel: 'Delete',
      danger: true,
      onConfirm: () => writes.remove.mutate(automation.id, { onError: failed('The automation could not be deleted.') }),
    })

  return (
    <SettingsCard
      title="Automations"
      description="Instructions the assistant runs for you on a schedule, as you. You get the answer in your inbox, and risky changes wait for your approval there."
      flush
      actions={automations.data ? (
        <View className="flex-row items-center gap-2">
          <Text className="text-[12px] text-muted-foreground">{list.length} of {limit}</Text>
          <Button label="New" variant="outline" size="sm" disabled={list.length >= limit} onPress={() => setEditing('new')} />
        </View>
      ) : undefined}
    >
      {automations.isPending ? <View className="p-4"><Note loading>Loading automations…</Note></View> : null}
      {automations.isError ? <View className="p-4"><Note error>Automations could not be loaded.</Note></View> : null}
      {automations.isSuccess && list.length === 0 ? (
        <View className="p-4">
          <Note>No automations yet. Ask the assistant to do something on a schedule, such as “every Monday at 9, summarize my week”, or add one here.</Note>
        </View>
      ) : null}
      {list.map((automation, index) => {
        const off = automation.failures >= 3 && !automation.enabled
        return (
          <View key={automation.id} className={index === 0 ? '' : 'border-t border-border'}>
            <SettingsRow first>
              <View className="min-w-0 flex-1 gap-0.5">
                <Text numberOfLines={1} className="font-noto-medium text-[13px] text-foreground">{automation.name}</Text>
                <Text numberOfLines={1} className="text-[12px] text-muted-foreground">{automation.schedule_text}</Text>
                <Text numberOfLines={1} className={`text-[12px] ${off ? 'text-destructive' : 'text-muted-foreground/70'}`}>{automationState(automation)}</Text>
              </View>
              <Toggle
                label={`Run ${automation.name} on its schedule`}
                value={automation.enabled}
                disabled={writes.update.isPending}
                onChange={(enabled) => writes.update.mutate({ id: automation.id, body: { enabled } }, { onError: failed('The automation could not be saved.') })}
              />
            </SettingsRow>
            {/* the web's row menu: a phone row has no room for a menu beside the switch, so the actions wrap under it */}
            <View className="flex-row flex-wrap gap-1 px-3 pb-2">
              <Button label="Run now" variant="ghost" disabled={writes.run.isPending} onPress={() => runNow(automation)} />
              <Button label="Past runs" variant="ghost" onPress={() => setHistory(automation)} />
              <Button label="Edit" variant="ghost" onPress={() => setEditing(automation)} />
              <Button label="Delete" variant="ghost" disabled={writes.remove.isPending} onPress={() => remove(automation)} />
            </View>
          </View>
        )
      })}
      <ConfirmDialog request={confirm} onClose={() => setConfirm(null)} />
      {editing ? <AutomationDialog automation={editing === 'new' ? null : editing} onClose={() => setEditing(null)} /> : null}
      {history ? <AutomationHistory automation={history} onClose={() => setHistory(null)} /> : null}
    </SettingsCard>
  )
}

/** Create or edit an automation: its name, what it does and when. */
function AutomationDialog({ automation, onClose }: { automation: AssistantAutomation | null; onClose: () => void }) {
  const writes = useAutomationWrites()
  const [name, setName] = useState(automation?.name ?? '')
  const [instruction, setInstruction] = useState(automation?.instruction ?? '')
  const [plan, setPlan] = useState<SchedulePlan>(() => (automation ? schedulePlan(automation.schedule) : defaultPlan()))
  // the typed time; the plan takes it once it reads as a time of day
  const [timeText, setTimeText] = useState(plan.time)
  const [minuteText, setMinuteText] = useState(String(plan.minute))
  const [dayText, setDayText] = useState(String(plan.dayOfMonth))
  const [timezone, setTimezone] = useState(automation?.timezone ?? Intl.DateTimeFormat().resolvedOptions().timeZone ?? 'UTC')
  const [error, setError] = useState<string>()
  const set = (change: Partial<SchedulePlan>) => setPlan((current) => ({ ...current, ...change }))
  const timed = plan.kind !== 'hourly' && plan.kind !== 'custom'
  const time = clockTime(timeText)
  const minute = wholeNumber(minuteText, 0, 59)
  const day = wholeNumber(dayText, 1, 31)
  const cron = scheduleCron({ ...plan, time: time ?? plan.time, minute: minute ?? 0, dayOfMonth: day ?? 1 })
  const scheduleReady = (!timed || time !== null) && (plan.kind !== 'hourly' || minute !== null) && (plan.kind !== 'monthly' || day !== null) && cron !== ''
  const ready = name.trim() !== '' && instruction.trim() !== '' && timezone.trim() !== '' && scheduleReady
  const pending = writes.create.isPending || writes.update.isPending

  const submit = () => {
    if (!ready || pending) return
    const body = { name: name.trim(), instruction: instruction.trim(), schedule: cron, timezone: timezone.trim() }
    const done = { onSuccess: onClose, onError: (failure: Error) => setError(errorMessage(failure)) }
    setError(undefined)
    if (automation) writes.update.mutate({ id: automation.id, body }, done)
    else writes.create.mutate(body, done)
  }

  return (
    <Dialog
      visible
      title={automation ? `Edit ${automation.name}` : 'New automation'}
      description="The assistant runs it as you, with your access, and each run counts toward your messages."
      onClose={onClose}
      footer={
        <>
          <Button label="Cancel" variant="outline" onPress={onClose} />
          <Button label={automation ? 'Save' : 'Create automation'} disabled={!ready || pending} onPress={submit} />
        </>
      }
    >
      <View className="gap-4">
        <Input label="Name" required value={name} maxLength={MAX_NAME} onChangeText={setName} placeholder="Weekly summary" />
        <Input
          label="Instruction"
          required
          multiline
          value={instruction}
          maxLength={MAX_INSTRUCTION}
          onChangeText={setInstruction}
          placeholder="Summarize the tasks I finished this week and what is due next week."
          help="Write it as you would ask the assistant. Say where the result goes, such as a doc, a comment or a channel; otherwise the answer comes to your inbox."
        />
        <View className="gap-1.5">
          <FieldLabel>Repeat</FieldLabel>
          <Select label="Repeat" value={plan.kind} options={kindOptions} onChange={(kind: ScheduleKind) => set({ kind })} />
        </View>
        {timed ? (
          <Input label="At" required value={timeText} onChangeText={setTimeText} placeholder="09:00" keyboardType="numbers-and-punctuation" maxLength={5}
            error={timeText.trim() !== '' && time === null ? 'Type a time such as 09:00 or 17:30.' : undefined} />
        ) : null}
        {plan.kind === 'hourly' ? (
          <Input label="Minutes past" required value={minuteText} onChangeText={setMinuteText} keyboardType="number-pad" maxLength={2}
            error={minuteText !== '' && minute === null ? 'Type a minute from 0 to 59.' : undefined} />
        ) : null}
        {plan.kind === 'weekly' ? <DayPicker days={plan.days} onChange={(days) => set({ days })} /> : null}
        {plan.kind === 'monthly' ? (
          <Input label="Day of the month" required value={dayText} onChangeText={setDayText} keyboardType="number-pad" maxLength={2}
            help="In a month without that day, such as the 31st in April, it does not run."
            error={dayText !== '' && day === null ? 'Type a day from 1 to 31.' : undefined} />
        ) : null}
        {plan.kind === 'custom' ? (
          <Input label="Cron" required value={plan.cron} onChangeText={(text) => set({ cron: text })} placeholder="0 9 * * 1" autoCapitalize="none" autoCorrect={false}
            help="Five fields: minute, hour, day of the month, month and day of the week (0 is Sunday). The minute is one number, so it runs at most hourly. “0 9 * * 1-5” is 9:00 on weekdays. When both day fields are set, it runs on the days that match either." />
        ) : null}
        <Input label="Time zone" required value={timezone} onChangeText={setTimezone} placeholder="Europe/Berlin" autoCapitalize="none" autoCorrect={false} />
        {error ? <Note error>{error}</Note> : null}
      </View>
    </Dialog>
  )
}

/** A whole number typed in a field, within its bounds; null otherwise. */
function wholeNumber(text: string, min: number, max: number): number | null {
  if (!/^\d+$/.test(text.trim())) return null
  const value = Number(text.trim())
  return value >= min && value <= max ? value : null
}

/** The web's day toggles: one chip a weekday, any number on. */
function DayPicker({ days, onChange }: { days: number[]; onChange: (days: number[]) => void }) {
  return (
    <View className="gap-1.5">
      <FieldLabel>On</FieldLabel>
      <View accessibilityLabel="On" className="flex-row flex-wrap gap-1">
        {weekdayLabels.map((label, day) => {
          const on = days.includes(day)
          return (
            <Pressable
              key={label}
              accessibilityRole="checkbox"
              accessibilityLabel={label}
              accessibilityState={{ checked: on }}
              onPress={() => onChange(on ? days.filter((other) => other !== day) : [...days, day])}
              className={`h-8 w-11 items-center justify-center rounded-md border ${on ? 'border-primary bg-primary/12' : 'border-input active:bg-muted'}`}
            >
              <Text className={`font-noto-medium text-[13px] ${on ? 'text-primary' : 'text-muted-foreground'}`}>{label}</Text>
            </Pressable>
          )
        })}
      </View>
      {days.length === 0 ? <Text className="text-[12px] text-muted-foreground">Choose at least one day.</Text> : null}
    </View>
  )
}

/** The latest runs of an automation; each opens its conversation in the assistant. */
function AutomationHistory({ automation, onClose }: { automation: AssistantAutomation; onClose: () => void }) {
  const runs = useAutomationRuns(automation.id)
  const list = runs.data ?? []
  return (
    <Dialog visible title={`Past runs of ${automation.name}`} description="The last 20 runs. Open one to read it in the assistant." onClose={onClose}
      footer={<Button label="Close" variant="outline" onPress={onClose} />}>
      <View>
        {runs.isPending ? <Note loading>Loading runs…</Note> : null}
        {runs.isError ? <Note error>Runs could not be loaded.</Note> : null}
        {runs.isSuccess && list.length === 0 ? <Note>It has not run yet.</Note> : null}
        {list.map((run) => (
          <Pressable
            key={run.conversation_id}
            accessibilityRole="button"
            accessibilityLabel={`${runAt(run.started_at, automation.timezone)}, ${runStatusText[run.status]}`}
            onPress={() => {
              onClose()
              openInAssistant(run.conversation_id)
            }}
            className="min-h-10 flex-row items-center justify-between gap-3 rounded-md px-2 active:bg-muted"
          >
            <Text className="text-[13px] text-foreground">{runAt(run.started_at, automation.timezone)}</Text>
            <Text className={`text-[13px] ${run.status === 'failed' || run.status === 'interrupted' ? 'text-destructive' : 'text-muted-foreground'}`}>{runStatusText[run.status]}</Text>
          </Pressable>
        ))}
      </View>
    </Dialog>
  )
}
