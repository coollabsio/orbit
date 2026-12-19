import { useState, type FormEvent } from 'react'
import { History, MoreH as MoreHorizontal, Edit as Pencil, Play, Add as Plus, Timer, Trash } from 'reicon-react'
import { toast } from 'sonner'
import {
  defaultPlan,
  runAt,
  scheduleCron,
  scheduleKinds,
  schedulePlan,
  weekdayLabels,
  type ScheduleKind,
  type SchedulePlan,
} from '@orbit/assistant'
import type { AssistantAutomation, AssistantAutomationRun } from '@orbit/api/generated/types.gen'
import { confirmAction } from '@/components/common/confirmAction'
import { EmptyState } from '@/components/common/EmptyState'
import { InfoTip } from '@/components/common/InfoTip'
import { SettingsCard } from '@/components/common/SettingsCard'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Field, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { LoadingText } from '@/components/ui/spinner'
import { Switch } from '@/components/ui/switch'
import { Textarea } from '@/components/ui/textarea'
import { ToggleGroup, ToggleGroupItem } from '@/components/ui/toggle-group'
import { TimeZonePicker } from '@/features/profile/components/TimeZonePicker'
import { currentTimeZone } from '@/features/profile/profileLib'
import { RequiredMark, SettingsRow } from '@/features/settings/components/SettingsParts'
import { problemText } from './ModelForm'
import { useAssistantAutomations, useAutomationRuns, useAutomationWrites } from './settingsApi'
import { openAssistant } from './useAssistantContext'

const MAX_NAME = 80
const MAX_INSTRUCTION = 2000

const runStatusText: Record<AssistantAutomationRun['status'], string> = {
  running: 'Running',
  awaiting_approval: 'Waiting for your approval',
  awaiting_input: 'Waiting for your answer',
  done: 'Done',
  failed: 'Failed',
  interrupted: 'Interrupted',
  cancelled: 'Stopped',
}

/** When an automation runs next, or why it does not. */
export function automationState(automation: AssistantAutomation): string {
  if (automation.enabled && automation.next_run_at) return `Next run ${runAt(automation.next_run_at, automation.timezone)}`
  if (automation.failures >= 3) return 'Turned off after 3 failed runs'
  return 'Paused'
}

/** Account → Assistant → Automations: what the assistant runs on a schedule, as the member. */
export function Automations({ workspaceId }: { workspaceId: string }) {
  const automations = useAssistantAutomations(workspaceId)
  const writes = useAutomationWrites(workspaceId)
  const [editing, setEditing] = useState<AssistantAutomation | 'new' | null>(null)
  const [history, setHistory] = useState<AssistantAutomation | null>(null)
  const list = automations.data?.automations ?? []
  const limit = automations.data?.limit ?? 20

  function toggle(automation: AssistantAutomation, enabled: boolean) {
    writes.update.mutate({ id: automation.id, body: { enabled } }, {
      onError: (error) => toast.error(problemText(error, 'The automation could not be saved.')),
    })
  }

  function runNow(automation: AssistantAutomation) {
    writes.run.mutate(automation.id, {
      onSuccess: (started) => {
        toast.success(`${automation.name} is running`, { action: { label: 'Open', onClick: () => openAssistant(started.conversation_id) } })
      },
      onError: (error) => toast.error(problemText(error, 'The automation could not start.')),
    })
  }

  async function remove(automation: AssistantAutomation) {
    const confirmed = await confirmAction({
      title: `Delete ${automation.name}?`,
      description: 'It stops running. The conversations of its past runs stay in the assistant.',
      confirmLabel: 'Delete',
      danger: true,
    })
    if (confirmed) writes.remove.mutate(automation.id, { onError: (error) => toast.error(problemText(error, 'The automation could not be deleted.')) })
  }

  return (
    <SettingsCard
      title="Automations"
      description="Instructions the assistant runs for you on a schedule, as you. You get the answer in your inbox, and risky changes wait for your approval there."
      flush
      actions={automations.data ? (
        <>
          <span className="text-xs text-muted-foreground tabular-nums">{list.length} of {limit}</span>
          <Button type="button" variant="outline" size="sm" disabled={list.length >= limit} onClick={() => setEditing('new')}>
            <Plus /> New automation
          </Button>
        </>
      ) : null}
    >
      <div className="flex flex-col divide-y">
        {automations.isPending ? <SettingsRow><LoadingText>Loading automations…</LoadingText></SettingsRow> : null}
        {automations.isError ? <SettingsRow role="alert">Automations could not be loaded. <Button variant="ghost" onClick={() => void automations.refetch()}>Retry</Button></SettingsRow> : null}
        {automations.data && list.length === 0 ? (
          <EmptyState size="sm" icon={Timer} title="No automations yet"
            description="Ask the assistant to do something on a schedule, such as “every Monday at 9, summarize my week”, or add one here." />
        ) : null}
        {list.map((automation) => (
          <SettingsRow key={automation.id} className="flex-nowrap items-center">
            <div className="flex min-w-0 flex-1 flex-col gap-0.5">
              <span className="truncate text-[0.8125rem] font-medium text-foreground">{automation.name}</span>
              <span className="truncate text-xs text-muted-foreground">{automation.schedule_text}</span>
              <span className={`truncate text-xs ${automation.failures >= 3 && !automation.enabled ? 'text-destructive' : 'text-muted-foreground/70'}`}>
                {automationState(automation)}
              </span>
            </div>
            <Switch
              aria-label={`Run ${automation.name} on its schedule`}
              checked={automation.enabled}
              disabled={writes.update.isPending}
              onCheckedChange={(enabled: boolean) => toggle(automation, enabled)}
            />
            <DropdownMenu>
              <DropdownMenuTrigger render={<Button variant="ghost" size="icon-sm" aria-label={`${automation.name} actions`}><MoreHorizontal /></Button>} />
              <DropdownMenuContent align="end" className="w-auto min-w-45">
                <DropdownMenuItem disabled={writes.run.isPending} onClick={() => runNow(automation)}><Play className="size-3.5" />Run now</DropdownMenuItem>
                <DropdownMenuItem onClick={() => setHistory(automation)}><History className="size-3.5" />Past runs</DropdownMenuItem>
                <DropdownMenuItem onClick={() => setEditing(automation)}><Pencil className="size-3.5" />Edit</DropdownMenuItem>
                <DropdownMenuSeparator />
                <DropdownMenuItem className="text-destructive focus:bg-destructive/10 focus:text-destructive *:[svg]:text-destructive" data-danger="true"
                  disabled={writes.remove.isPending} onClick={() => void remove(automation)}>
                  <Trash className="size-3.5" />Delete
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </SettingsRow>
        ))}
      </div>
      {editing ? <AutomationDialog workspaceId={workspaceId} automation={editing === 'new' ? null : editing} onClose={() => setEditing(null)} /> : null}
      {history ? <AutomationHistory workspaceId={workspaceId} automation={history} onClose={() => setHistory(null)} /> : null}
    </SettingsCard>
  )
}

/** Create or edit an automation: its name, what it does and when. */
export function AutomationDialog({ workspaceId, automation, onClose }: { workspaceId: string; automation: AssistantAutomation | null; onClose: () => void }) {
  const writes = useAutomationWrites(workspaceId)
  const [name, setName] = useState(automation?.name ?? '')
  const [instruction, setInstruction] = useState(automation?.instruction ?? '')
  const [plan, setPlan] = useState<SchedulePlan>(() => (automation ? schedulePlan(automation.schedule) : defaultPlan()))
  const [timezone, setTimezone] = useState(automation?.timezone ?? currentTimeZone() ?? 'UTC')
  const [error, setError] = useState<string | null>(null)
  const cron = scheduleCron(plan)
  const pending = writes.create.isPending || writes.update.isPending
  const ready = name.trim() !== '' && instruction.trim() !== '' && cron !== '' && timezone !== ''
  const set = (change: Partial<SchedulePlan>) => setPlan((current) => ({ ...current, ...change }))

  function submit(event: FormEvent) {
    event.preventDefault()
    if (!ready) return
    const body = { name: name.trim(), instruction: instruction.trim(), schedule: cron, timezone }
    const done = { onSuccess: onClose, onError: (failure: unknown) => setError(problemText(failure, 'The automation could not be saved.')) }
    setError(null)
    if (automation) writes.update.mutate({ id: automation.id, body }, done)
    else writes.create.mutate(body, done)
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose() }}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{automation ? `Edit ${automation.name}` : 'New automation'}</DialogTitle>
          <DialogDescription>The assistant runs it as you, with your access, and each run counts toward your messages.</DialogDescription>
        </DialogHeader>
        <form id="automation-form" className="flex flex-col gap-4" onSubmit={submit}>
          <Field>
            <FieldLabel htmlFor="automation-name">Name <RequiredMark /></FieldLabel>
            <Input id="automation-name" autoFocus value={name} maxLength={MAX_NAME} placeholder="Weekly summary" onChange={(event) => setName(event.target.value)} />
          </Field>
          <Field>
            <FieldLabel htmlFor="automation-instruction">
              Instruction <RequiredMark />
              <InfoTip text="Write it as you would ask the assistant. Say where the result goes, such as a doc, a comment or a channel; otherwise the answer comes to your inbox." />
            </FieldLabel>
            <Textarea id="automation-instruction" rows={4} value={instruction} maxLength={MAX_INSTRUCTION}
              placeholder="Summarize the tasks I finished this week and what is due next week."
              onChange={(event) => setInstruction(event.target.value)} />
          </Field>
          <SchedulePicker plan={plan} onChange={set} />
          <Field>
            <FieldLabel htmlFor="automation-timezone">Time zone <RequiredMark /></FieldLabel>
            <TimeZonePicker id="automation-timezone" value={timezone} onChange={(zone) => setTimezone(zone || 'UTC')} />
          </Field>
          {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
        </form>
        <DialogFooter>
          <Button type="button" variant="ghost" onClick={onClose}>Cancel</Button>
          <Button type="submit" form="automation-form" disabled={!ready || pending}>{automation ? 'Save' : 'Create automation'}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

const kindItems = scheduleKinds.map(({ kind, label }) => ({ value: kind, label }))

function SchedulePicker({ plan, onChange }: { plan: SchedulePlan; onChange: (change: Partial<SchedulePlan>) => void }) {
  const timed = plan.kind !== 'hourly' && plan.kind !== 'custom'
  return (
    <div className="flex flex-col gap-3">
      <div className="grid grid-cols-[1fr_auto] gap-3">
        <Field>
          <FieldLabel htmlFor="automation-repeat">Repeat <RequiredMark /></FieldLabel>
          <Select items={kindItems} value={plan.kind} onValueChange={(value) => onChange({ kind: value as ScheduleKind })}>
            <SelectTrigger id="automation-repeat" className="w-full"><SelectValue /></SelectTrigger>
            <SelectContent>{kindItems.map((item) => <SelectItem key={item.value} value={item.value}>{item.label}</SelectItem>)}</SelectContent>
          </Select>
        </Field>
        {timed ? (
          <Field>
            <FieldLabel htmlFor="automation-time">At</FieldLabel>
            <Input id="automation-time" type="time" className="w-32 tabular-nums" value={plan.time} required onChange={(event) => onChange({ time: event.target.value || '09:00' })} />
          </Field>
        ) : null}
        {plan.kind === 'hourly' ? (
          <Field>
            <FieldLabel htmlFor="automation-minute">Minutes past</FieldLabel>
            <Input id="automation-minute" type="number" min={0} max={59} className="w-32 tabular-nums" value={plan.minute}
              onChange={(event) => onChange({ minute: Math.min(59, Math.max(0, Math.trunc(Number(event.target.value) || 0))) })} />
          </Field>
        ) : null}
      </div>
      {plan.kind === 'weekly' ? (
        <Field>
          <FieldLabel id="automation-days">On</FieldLabel>
          <ToggleGroup multiple variant="outline" size="sm" spacing={1} aria-labelledby="automation-days"
            value={plan.days.map(String)} onValueChange={(value) => onChange({ days: value.map(Number) })}>
            {weekdayLabels.map((label, day) => <ToggleGroupItem key={label} value={String(day)} aria-label={label} className="w-11">{label}</ToggleGroupItem>)}
          </ToggleGroup>
        </Field>
      ) : null}
      {plan.kind === 'monthly' ? (
        <Field>
          <FieldLabel htmlFor="automation-day">Day of the month <InfoTip text="In a month without that day, such as the 31st in April, it does not run." /></FieldLabel>
          <Input id="automation-day" type="number" min={1} max={31} className="w-32 tabular-nums" value={plan.dayOfMonth}
            onChange={(event) => onChange({ dayOfMonth: Math.min(31, Math.max(1, Math.trunc(Number(event.target.value) || 1))) })} />
        </Field>
      ) : null}
      {plan.kind === 'custom' ? (
        <Field>
          <FieldLabel htmlFor="automation-cron">
            Cron <RequiredMark />
            <InfoTip text="Five fields: minute, hour, day of the month, month and day of the week (0 is Sunday). The minute is one number, so it runs at most hourly. “0 9 1-7 * 1” is 9:00 on the first Monday of the month." />
          </FieldLabel>
          <Input id="automation-cron" className="font-mono" value={plan.cron} placeholder="0 9 * * 1" onChange={(event) => onChange({ cron: event.target.value })} />
        </Field>
      ) : null}
    </div>
  )
}

/** The latest runs of an automation; each opens its conversation in the assistant. */
function AutomationHistory({ workspaceId, automation, onClose }: { workspaceId: string; automation: AssistantAutomation; onClose: () => void }) {
  const runs = useAutomationRuns(workspaceId, automation.id)
  const list = runs.data?.runs ?? []
  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose() }}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Past runs of {automation.name}</DialogTitle>
          <DialogDescription>The last 20 runs. Open one to read it in the assistant.</DialogDescription>
        </DialogHeader>
        <div className="-mx-2 flex max-h-80 flex-col overflow-y-auto">
          {runs.isPending ? <LoadingText>Loading runs…</LoadingText> : null}
          {runs.isError ? <p role="alert" className="px-2 text-sm text-muted-foreground">Runs could not be loaded.</p> : null}
          {runs.data && list.length === 0 ? <p className="px-2 py-3 text-sm text-muted-foreground">It has not run yet.</p> : null}
          {list.map((run) => (
            <button key={run.conversation_id} type="button"
              className="flex items-center justify-between gap-3 rounded-md px-2 py-2 text-left text-[0.8125rem] outline-none hover:bg-muted focus-visible:bg-muted"
              onClick={() => { openAssistant(run.conversation_id); onClose() }}>
              <span className="tabular-nums">{runAt(run.started_at, automation.timezone)}</span>
              <span className={run.status === 'failed' || run.status === 'interrupted' ? 'text-destructive' : 'text-muted-foreground'}>
                {runStatusText[run.status]}
              </span>
            </button>
          ))}
        </div>
      </DialogContent>
    </Dialog>
  )
}
