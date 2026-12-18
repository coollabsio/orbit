import { initialAnswer, priorities, priorityNames, submitAnswer, type AskUserAnswer, type AskUserField, type AskUserInput } from '@orbit/assistant'
import { useState } from 'react'
import { Pressable, View } from 'react-native'

import { useLabels, usePages, usePeople, useProjects, useStatuses } from '../../queries'
import { useTheme } from '../../theme'
import { Button, Icon, Input, PickerSheet, Text } from '../../ui'
import { Toggle } from '../settings/Shell'
import { DayPicker } from '../tasks/DayPicker'
import { TaskChoices } from '../tasks/pickers'
import { Sheet } from '../tasks/Sheet'
import { TaskRef } from './refs'

type Option = { value: string; label: string }
type FieldProps = { field: AskUserField; value: unknown; onChange: (value: unknown) => void; disabled: boolean }

const asList = (value: unknown): string[] => (Array.isArray(value) ? value.filter((v): v is string => typeof v === 'string') : [])
const asText = (value: unknown): string => (typeof value === 'string' ? value : '')

/** The field's trigger: what is picked, or its placeholder. */
function Trigger({ label, text, placeholder, disabled, onPress, children }: { label: string; text?: string; placeholder: string; disabled: boolean; onPress: () => void; children?: React.ReactNode }) {
  const { colors } = useTheme()
  return (
    <Pressable
      accessibilityRole="button"
      accessibilityLabel={label}
      accessibilityState={{ disabled }}
      disabled={disabled}
      onPress={onPress}
      className={`h-10 flex-row items-center justify-between gap-1.5 rounded-lg border border-input pr-2 pl-2.5 active:bg-input/50 ${disabled ? 'opacity-60' : ''}`}
    >
      {children ?? <Text numberOfLines={1} className={`shrink text-[14px] ${text ? 'text-foreground' : 'text-muted-foreground'}`}>{text || placeholder}</Text>}
      <Icon name="chevronDown" size={16} color={colors.mutedForeground} />
    </Pressable>
  )
}

/** A picker of options on a `PickerSheet`: one value (the sheet closes), or several with `multiple` (it stays open). */
function Picker({ field, value, onChange, disabled, options, multiple = false }: FieldProps & { options: Option[]; multiple?: boolean }) {
  const [open, setOpen] = useState(false)
  const selected = multiple ? asList(value) : asText(value) ? [asText(value)] : []
  const names = selected.map((v) => options.find((o) => o.value === v)?.label ?? v)
  return (
    <>
      <Trigger label={field.label} text={names.join(', ')} placeholder={field.placeholder ?? 'Choose…'} disabled={disabled} onPress={() => setOpen(true)} />
      <PickerSheet
        visible={open}
        title={field.label}
        options={options.map((o) => ({ key: o.value, label: o.label, selected: selected.includes(o.value) }))}
        onSelect={(picked) => {
          if (!multiple) {
            setOpen(false)
            return onChange(picked)
          }
          onChange(selected.includes(picked) ? selected.filter((v) => v !== picked) : [...selected, picked])
        }}
        onClose={() => setOpen(false)}
      />
    </>
  )
}

function ProjectField(props: FieldProps) {
  const projects = useProjects().data ?? []
  return <Picker {...props} options={projects.map((p) => ({ value: p.id, label: p.name }))} />
}

function MemberField(props: FieldProps) {
  const people = usePeople()
  return <Picker {...props} options={people.map((p) => ({ value: p.id, label: p.name }))} />
}

function LabelField(props: FieldProps) {
  const labels = (useLabels().data ?? []).filter((l) => !props.field.projectId || l.project_id === props.field.projectId)
  return <Picker {...props} multiple options={labels.map((l) => ({ value: l.id, label: l.name }))} />
}

function StatusField(props: FieldProps) {
  const statuses = (useStatuses().data ?? []).filter((s) => !props.field.projectId || s.project_id === props.field.projectId)
  return <Picker {...props} options={statuses.map((s) => ({ value: s.id, label: s.name }))} />
}

function DocField(props: FieldProps) {
  const pages = usePages().data ?? []
  return <Picker {...props} options={pages.map((p) => ({ value: p.id, label: p.title || 'Untitled doc' }))} />
}

function TaskField({ field, value, onChange, disabled }: FieldProps) {
  const [open, setOpen] = useState(false)
  const picked = asText(value)
  return (
    <>
      <Trigger label={field.label} placeholder={field.placeholder ?? 'Choose a task…'} disabled={disabled} onPress={() => setOpen(true)}>
        {picked ? <TaskRef id={picked} plain /> : undefined}
      </Trigger>
      <Sheet visible={open} title={field.label} onClose={() => setOpen(false)}>
        <TaskChoices
          excludeIds={[]}
          onSelect={(task) => {
            setOpen(false)
            onChange(task.id)
          }}
        />
      </Sheet>
    </>
  )
}

const isoDay = (day: Date) => `${day.getFullYear()}-${String(day.getMonth() + 1).padStart(2, '0')}-${String(day.getDate()).padStart(2, '0')}`

function DateField({ field, value, onChange, disabled }: FieldProps) {
  const [open, setOpen] = useState(false)
  const day = asText(value)
  return (
    <>
      <Trigger label={field.label} text={day} placeholder={field.placeholder ?? 'Choose a day…'} disabled={disabled} onPress={() => setOpen(true)} />
      <Sheet visible={open} title={field.label} onClose={() => setOpen(false)}>
        <DayPicker
          value={day ? new Date(`${day}T12:00:00`) : new Date()}
          onPick={(picked) => {
            setOpen(false)
            onChange(isoDay(picked))
          }}
          onCancel={() => setOpen(false)}
        />
      </Sheet>
    </>
  )
}

function FieldInput(props: FieldProps) {
  const { field, value, onChange, disabled } = props
  switch (field.kind) {
    case 'text':
    case 'textarea':
      return <Input value={asText(value)} placeholder={field.placeholder ?? undefined} multiline={field.kind === 'textarea'} editable={!disabled} accessibilityLabel={field.label} onChangeText={onChange} />
    case 'date':
      return <DateField {...props} />
    case 'confirm':
      return null
    case 'select':
      return <Picker {...props} options={(field.options ?? []).map((o) => ({ value: o.value, label: o.label }))} />
    case 'multiselect':
      return <Picker {...props} multiple options={(field.options ?? []).map((o) => ({ value: o.value, label: o.label }))} />
    case 'priority':
      return <Picker {...props} options={priorities.map((p) => ({ value: p, label: priorityNames[p] ?? p }))} />
    case 'project':
      return <ProjectField {...props} />
    case 'member':
      return <MemberField {...props} />
    case 'label':
      return <LabelField {...props} />
    case 'status':
      return <StatusField {...props} />
    case 'task':
      return <TaskField {...props} />
    case 'doc':
      return <DocField {...props} />
  }
}

/**
 * The questions of an ask_user call, with the app's own pickers. The answer goes back as the call's output; until
 * then the run waits. Sent, the form stays as a record of the answer.
 */
export function AskUserForm({
  input,
  answered,
  closed = false,
  onSubmit,
}: {
  input: AskUserInput
  answered?: AskUserAnswer | null
  /** The run ended without an answer: the form stays unanswered. */
  closed?: boolean
  onSubmit: (answer: AskUserAnswer) => void
}) {
  const [values, setValues] = useState<AskUserAnswer>(() => answered ?? initialAnswer(input))
  const [problem, setProblem] = useState<string | null>(null)
  const done = answered !== undefined && answered !== null
  const locked = done || closed
  const send = () => {
    if (locked) return
    const result = submitAnswer(input, values)
    setProblem('problem' in result ? result.problem : null)
    if ('answer' in result) onSubmit(result.answer)
  }
  return (
    <View accessibilityLabel={input.title} className="min-w-0 gap-3 rounded-lg border border-border bg-card p-3">
      <View className="gap-0.5">
        <Text className="font-noto-medium text-[14px]">{input.title}</Text>
        {input.message ? <Text className="text-[12px] text-muted-foreground">{input.message}</Text> : null}
      </View>
      {input.fields.map((field) => {
        const set = (value: unknown) => {
          setProblem(null)
          setValues((current) => ({ ...current, [field.name]: value }))
        }
        if (field.kind === 'confirm') {
          return (
            <View key={field.name} className="flex-row items-center justify-between gap-3">
              <Text className="min-w-0 flex-1 text-[13px]">{field.label}</Text>
              <Toggle label={field.label} value={values[field.name] === true} disabled={locked} onChange={set} />
            </View>
          )
        }
        return (
          <View key={field.name} className="min-w-0 gap-1.5">
            <Text className="font-noto-medium text-[13px]">
              {field.label}
              {field.required ? null : <Text className="text-[13px] text-muted-foreground"> (optional)</Text>}
            </Text>
            <FieldInput field={field} value={values[field.name]} onChange={set} disabled={locked} />
          </View>
        )
      })}
      {problem ? <Text accessibilityRole="alert" className="text-[12px] text-destructive">{`${problem}.`}</Text> : null}
      {locked ? <Text className="text-[12px] text-muted-foreground">{done ? 'Sent' : 'Not answered'}</Text> : <View className="self-start"><Button label="Send" size="sm" onPress={send} /></View>}
    </View>
  )
}
