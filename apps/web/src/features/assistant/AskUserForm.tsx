import { useId, useState, type ReactNode } from 'react'
import { priorities, validateAnswer, type AskUserAnswer, type AskUserField, type AskUserInput } from '@orbit/assistant'
import { cn } from 'cn'
import { SearchPicker, type SearchPickerOption } from '@/components/common/SearchPicker'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import { usePageTree } from '@/features/docs/api/pages'
import { useLabels } from '@/features/tasks/api/labels'
import { useAllStatuses, useProjects, useProjectStatuses } from '@/features/tasks/api/projects'
import { TaskPickerDialog } from '@/features/tasks/components/TaskPickerDialog'
import { useTeamMembers } from '@/features/workspaces/api'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { TaskRef } from './refs'

const priorityNames: Record<string, string> = { none: 'No priority', urgent: 'Urgent', high: 'High', medium: 'Medium', low: 'Low' }

type FieldProps = { field: AskUserField; value: unknown; onChange: (value: unknown) => void; id: string }

const asList = (value: unknown): string[] => (Array.isArray(value) ? value.filter((v): v is string => typeof v === 'string') : [])
const asText = (value: unknown): string => (typeof value === 'string' ? value : '')

/** A picker of options: one value, or several with `multiple`. The trigger names what is picked. */
function Picker({ field, value, onChange, id, options, multiple = false }: FieldProps & { options: SearchPickerOption[]; multiple?: boolean }) {
  const selected = multiple ? asList(value) : asText(value) ? [asText(value)] : []
  const names = selected.map((v) => options.find((o) => o.value === v)?.label ?? v)
  return (
    <SearchPicker
      label={field.label}
      placeholder={field.placeholder ?? 'Search…'}
      emptyText="Nothing matches."
      options={options}
      selected={selected}
      multiple={multiple}
      onSelect={(picked) => {
        if (!multiple) return onChange(picked)
        onChange(selected.includes(picked) ? selected.filter((v) => v !== picked) : [...selected, picked])
      }}
      trigger={
        <Button id={id} type="button" variant="outline" size="sm" className="w-full justify-start font-normal">
          <span className={cn('truncate', !names.length && 'text-muted-foreground')}>{names.length ? names.join(', ') : (field.placeholder ?? 'Choose…')}</span>
        </Button>
      }
    />
  )
}

function ProjectField(props: FieldProps) {
  const { workspace } = useWorkspace()
  const projects = useProjects(workspace.id).data ?? []
  return <Picker {...props} options={projects.map((p) => ({ value: p.id, label: p.name, keywords: [p.key] }))} />
}

function MemberField(props: FieldProps) {
  const { workspace } = useWorkspace()
  const members = useTeamMembers(workspace.id).data ?? []
  return <Picker {...props} options={members.map((m) => ({ value: m.id, label: m.name, keywords: [m.handle, m.email] }))} />
}

function LabelField(props: FieldProps) {
  const { workspace } = useWorkspace()
  const labels = (useLabels(workspace.id).data ?? []).filter((l) => !props.field.projectId || l.project_id === props.field.projectId)
  return <Picker {...props} multiple options={labels.map((l) => ({ value: l.id, label: l.name }))} />
}

function StatusField(props: FieldProps) {
  const { workspace } = useWorkspace()
  const statuses = useProjectStatuses(workspace.id, props.field.projectId ?? undefined).data ?? []
  return <Picker {...props} options={statuses.map((s) => ({ value: s.id, label: s.name }))} />
}

function DocField(props: FieldProps) {
  const { workspace } = useWorkspace()
  const pages = usePageTree(workspace.id).data ?? []
  return <Picker {...props} options={pages.map((p) => ({ value: p.id, label: p.title || 'Untitled doc' }))} />
}

function TaskField({ field, value, onChange, id }: FieldProps) {
  const { workspace } = useWorkspace()
  const projects = useProjects(workspace.id).data ?? []
  const statuses = useAllStatuses(workspace.id, projects).data
  const [open, setOpen] = useState(false)
  const picked = asText(value)
  return (
    <>
      <Button id={id} type="button" variant="outline" size="sm" className="w-full justify-start font-normal" onClick={() => setOpen(true)}>
        {picked ? <TaskRef id={picked} className="pointer-events-none" /> : <span className="text-muted-foreground">{field.placeholder ?? 'Choose a task…'}</span>}
      </Button>
      {open ? <TaskPickerDialog open onOpenChange={setOpen} title={field.label} statuses={statuses} onSelect={(task) => onChange(task.id)} /> : null}
    </>
  )
}

function FieldInput(props: FieldProps) {
  const { field, value, onChange, id } = props
  switch (field.kind) {
    case 'text':
      return <Input id={id} value={asText(value)} placeholder={field.placeholder ?? undefined} onChange={(e) => onChange(e.target.value)} />
    case 'textarea':
      return <Textarea id={id} value={asText(value)} placeholder={field.placeholder ?? undefined} rows={3} onChange={(e) => onChange(e.target.value)} />
    case 'date':
      return <Input id={id} type="date" value={asText(value)} onChange={(e) => onChange(e.target.value)} />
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

function Row({ field, id, children }: { field: AskUserField; id: string; children: ReactNode }) {
  if (field.kind === 'confirm') return <>{children}</>
  return (
    <div className="flex min-w-0 flex-col gap-1.5">
      <label htmlFor={id} className="text-xs font-medium">
        {field.label}
        {field.required ? null : <span className="font-normal text-muted-foreground"> (optional)</span>}
      </label>
      {children}
    </div>
  )
}

// A confirm starts unchecked, which is an answer (no) of its own.
const initial = (input: AskUserInput): AskUserAnswer =>
  Object.fromEntries(
    input.fields.flatMap((f) => (f.default !== undefined ? [[f.name, f.default]] : f.kind === 'confirm' ? [[f.name, false]] : [])),
  )

/** Drops empty values, so an optional field left blank is not in the answer. */
const compact = (answer: AskUserAnswer): AskUserAnswer =>
  Object.fromEntries(Object.entries(answer).filter(([, v]) => !(v === '' || v === null || v === undefined || (Array.isArray(v) && v.length === 0))))

/**
 * The questions of an ask_user call, with Orbit's own pickers. The answer goes back as the call's output; until
 * then the run waits. Sent, the form stays as a record of the answer.
 */
export function AskUserForm({ input, answered, onSubmit }: { input: AskUserInput; answered?: AskUserAnswer | null; onSubmit: (answer: AskUserAnswer) => void }) {
  const base = useId()
  const [values, setValues] = useState<AskUserAnswer>(() => answered ?? initial(input))
  const [problem, setProblem] = useState<string | null>(null)
  const done = answered !== undefined && answered !== null
  return (
    <form
      data-assistant-card
      aria-label={input.title}
      className="flex min-w-0 flex-col gap-3 rounded-lg border border-border bg-card p-3 text-[13px]"
      onSubmit={(event) => {
        event.preventDefault()
        if (done) return
        const answer = compact(values)
        const error = validateAnswer(input, answer)
        setProblem(error)
        if (!error) onSubmit(answer)
      }}
    >
      <div>
        <h3 className="font-medium">{input.title}</h3>
        {input.message ? <p className="mt-0.5 text-xs text-muted-foreground">{input.message}</p> : null}
      </div>
      <fieldset disabled={done} className="flex min-w-0 flex-col gap-3">
        {input.fields.map((field, i) => {
          const id = `${base}-${i}`
          const set = (value: unknown) => {
            setProblem(null)
            setValues((current) => ({ ...current, [field.name]: value }))
          }
          return (
            <Row key={field.name} field={field} id={id}>
              {field.kind === 'confirm' ? (
                <label className="flex items-center gap-2 text-xs">
                  <Checkbox id={id} checked={values[field.name] === true} onCheckedChange={(checked) => set(checked === true)} />
                  {field.label}
                </label>
              ) : (
                <FieldInput field={field} value={values[field.name]} onChange={set} id={id} />
              )}
            </Row>
          )
        })}
      </fieldset>
      {problem ? <p role="alert" className="text-xs text-destructive">{problem}.</p> : null}
      {done ? <p className="text-xs text-muted-foreground">Sent</p> : <Button type="submit" size="sm" className="w-fit">Send</Button>}
    </form>
  )
}
