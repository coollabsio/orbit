import { useProjectStatuses } from '@/features/tasks/api/projects'
import { TaskStatusIcon } from '@/features/tasks/components/TaskStatusIcon'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { shortDate } from '@/lib/format'
import { LabelRef, PersonRef, ProjectRef } from '../refs'
import { taskLink } from './TaskList'
import { Link } from 'react-router'
import { ResultCard, asRecord, text, type RendererProps } from './shared'

const priorityNames: Record<string, string> = { none: 'No priority', urgent: 'Urgent', high: 'High', medium: 'Medium', low: 'Low' }

export function TaskCard({ output }: RendererProps) {
  const task = asRecord(output)
  const { workspace } = useWorkspace()
  const statuses = useProjectStatuses(workspace.id, text(task.project_id) || undefined).data
  const status = statuses?.find((s) => s.id === task.status_id)
  const assignees = Array.isArray(task.assignee_ids) ? task.assignee_ids.map(text) : []
  const labels = Array.isArray(task.label_ids) ? task.label_ids.map(text) : []
  const due = text(task.due_at)
  return (
    <ResultCard>
      <Link to={taskLink(task)} className="block px-3 pt-2.5 pb-2 outline-none hover:text-primary focus-visible:text-primary">
        <span className="font-mono text-xs text-muted-foreground">{text(task.identifier)}</span>
        <span className="mt-0.5 block font-medium text-foreground">{text(task.title)}</span>
      </Link>
      <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1.5 border-t border-border px-3 py-2 text-xs">
        <dt className="text-muted-foreground">Status</dt>
        <dd className="flex min-w-0 items-center gap-1.5"><TaskStatusIcon status={status} size={12} /><span className="truncate">{status?.name ?? '…'}</span></dd>
        {text(task.project_id) ? (<><dt className="text-muted-foreground">Project</dt><dd className="min-w-0"><ProjectRef id={text(task.project_id)} /></dd></>) : null}
        <dt className="text-muted-foreground">Priority</dt>
        <dd>{priorityNames[text(task.priority)] ?? text(task.priority)}</dd>
        {assignees.length ? (<><dt className="text-muted-foreground">Assignees</dt><dd className="flex min-w-0 flex-wrap gap-x-3 gap-y-1">{assignees.map((id) => <PersonRef key={id} id={id} />)}</dd></>) : null}
        {labels.length ? (<><dt className="text-muted-foreground">Labels</dt><dd className="flex min-w-0 flex-wrap gap-x-3 gap-y-1">{labels.map((id) => <LabelRef key={id} id={id} />)}</dd></>) : null}
        {due ? (<><dt className="text-muted-foreground">Due</dt><dd>{shortDate(due)}</dd></>) : null}
      </dl>
    </ResultCard>
  )
}
