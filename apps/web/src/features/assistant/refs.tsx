import type { ReactNode } from 'react'
import { Link } from 'react-router'
import type { EntityRef } from '@orbit/assistant'
import { cn } from 'cn'
import { ProjectMark } from '@/components/common/ProjectMark'
import { UserAvatar } from '@/components/common/UserAvatar'
import { usePage } from '@/features/docs/api/pages'
import { mailThreadPath } from '@/features/mail/mailLib'
import { useThread } from '@/features/mail/api/queries'
import { useLabels } from '@/features/tasks/api/labels'
import { useProjects } from '@/features/tasks/api/projects'
import { useTask } from '@/features/tasks/api/tasks'
import { useMembers } from '@/features/workspaces/api'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { taskPath } from '@/lib/taskLinks'

// Entities the assistant names by id, shown live: the client loads the title, so a view never shows a stale or
// invented name. Until the data arrives, the id stands in.

const chip = 'inline-flex max-w-full min-w-0 items-center gap-1.5 rounded-md align-middle text-foreground'
const linkChip = cn(chip, 'outline-none hover:text-primary focus-visible:underline')

function Shown({ to, children, className }: { to?: string; children: ReactNode; className?: string }) {
  if (!to) return <span className={cn(chip, className)}>{children}</span>
  return (
    <Link to={to} className={cn(linkChip, className)}>
      {children}
    </Link>
  )
}

const truncate = 'min-w-0 truncate'

export function TaskRef({ id, className }: { id: string; className?: string }) {
  const { workspace } = useWorkspace()
  const task = useTask(workspace.id, id).data
  const key = useProjects(workspace.id).data?.find((p) => p.id === task?.project_id)?.key
  const identifier = key && task ? `${key}-${task.number}` : null
  return (
    <Shown to={taskPath({ id, number: task?.number, projectKey: key })} className={className}>
      {identifier ? <span className="shrink-0 font-mono text-xs text-muted-foreground">{identifier}</span> : null}
      <span className={truncate}>{task?.title ?? 'Task'}</span>
    </Shown>
  )
}

export function DocRef({ id, className }: { id: string; className?: string }) {
  const { workspace } = useWorkspace()
  const page = usePage(workspace.id, id).data
  return (
    <Shown to={`/docs/${encodeURIComponent(id)}`} className={className}>
      {page?.icon ? <span className="shrink-0">{page.icon}</span> : null}
      <span className={truncate}>{page?.title || 'Untitled doc'}</span>
    </Shown>
  )
}

export function PersonRef({ id, className }: { id: string; className?: string }) {
  const { workspace } = useWorkspace()
  const person = useMembers(workspace.id).data?.find((member) => member.id === id)
  return (
    <Shown className={className}>
      <UserAvatar user={person} size={18} name={person?.name} />
      <span className={truncate}>{person?.name ?? 'Someone'}</span>
    </Shown>
  )
}

export function ProjectRef({ id, className }: { id: string; className?: string }) {
  const { workspace } = useWorkspace()
  const project = useProjects(workspace.id).data?.find((p) => p.id === id)
  return (
    <Shown to={`/tasks?project=${encodeURIComponent(id)}`} className={className}>
      <ProjectMark project={project} className="size-2.5" iconClassName="size-4" />
      <span className={truncate}>{project?.name ?? 'Project'}</span>
    </Shown>
  )
}

export function LabelRef({ id, className }: { id: string; className?: string }) {
  const { workspace } = useWorkspace()
  const label = useLabels(workspace.id).data?.find((l) => l.id === id)
  return (
    <Shown className={className}>
      <span aria-hidden className="size-2 shrink-0 rounded-full" style={{ background: label?.color ?? 'var(--muted-foreground)' }} />
      <span className={truncate}>{label?.name ?? 'Label'}</span>
    </Shown>
  )
}

export function MailThreadRef({ id, className }: { id: string; className?: string }) {
  const thread = useThread(id).data?.thread
  return (
    <Shown to={mailThreadPath({ kind: 'folder', folder: 'inbox' }, id)} className={className}>
      <span className={truncate}>{thread?.subject || 'Mail thread'}</span>
    </Shown>
  )
}

/** The live entity of an id argument, or the id itself for a kind the client does not load. */
export function EntityRefView({ kind, id }: { kind: EntityRef; id: string }) {
  switch (kind) {
    case 'task':
      return <TaskRef id={id} />
    case 'doc':
      return <DocRef id={id} />
    case 'person':
      return <PersonRef id={id} />
    case 'project':
      return <ProjectRef id={id} />
    case 'label':
      return <LabelRef id={id} />
    case 'mail':
      return <MailThreadRef id={id} />
    default:
      return <span className="font-mono text-xs">{id}</span>
  }
}
