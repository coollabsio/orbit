import { Link } from 'react-router'
import { shortDate } from '@/lib/format'
import { taskPath } from '@/lib/taskLinks'
import { Capped, Empty, ResultCard, itemsOf, rowClass, text, type RendererProps, type Row } from './shared'

/** The task's link, from the identifier the tool returns (`ENG-12`). */
export function taskLink(task: Row): string {
  const identifier = text(task.identifier)
  const key = identifier.includes('-') ? identifier.slice(0, identifier.lastIndexOf('-')) : undefined
  return taskPath({ id: text(task.id), number: typeof task.number === 'number' ? task.number : undefined, projectKey: key })
}

export function TaskRow({ task }: { task: Row }) {
  const due = text(task.due_at)
  return (
    <Link to={taskLink(task)} className={`${rowClass} outline-none hover:bg-muted/60 focus-visible:bg-muted/60`}>
      <span className="shrink-0 font-mono text-xs text-muted-foreground">{text(task.identifier)}</span>
      <span className="min-w-0 flex-1 truncate">{text(task.title)}</span>
      {due ? <span className="shrink-0 text-xs text-muted-foreground">{shortDate(due)}</span> : null}
    </Link>
  )
}

export function TaskList({ output }: RendererProps) {
  const tasks = itemsOf(output)
  return (
    <ResultCard title={tasks.length === 1 ? '1 task' : `${tasks.length} tasks`}>
      {tasks.length ? <Capped items={tasks} render={(task) => <TaskRow task={task} />} /> : <Empty>No tasks match.</Empty>}
    </ResultCard>
  )
}
