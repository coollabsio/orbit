import { useState } from 'react'
import { toast } from 'sonner'
import type { BulkItem, LabelRecord } from '@orbit/api/generated/types.gen'
import { showsTaskProperty } from '@orbit/api/taskProperties'
import { ProjectLock } from '@/features/tasks/components/ProjectLock'
import { ProjectMark } from '@/components/common/ProjectMark'
import { UserAvatar } from '@/components/common/UserAvatar'
import { Command, CommandDialog, CommandEmpty, CommandGroup, CommandInput, CommandItem, CommandList } from '@/components/ui/command'
import type { Cycle, Task, TaskStatusDef } from '@/features/tasks/api/models'
import { useProjects } from '@/features/tasks/api/projects'
import { useCycles } from '@/features/tasks/api/cycles'
import { useMilestones } from '@/features/tasks/api/milestones'
import { useBulkTasks } from '@/features/tasks/api/tasks'
import { assignUpdates, assigneeToggleUpdates, cycleUpdates, dueUpdates, estimateUpdates, everyTaskHasLabel, labelChoices, labelToggleUpdates, milestoneUpdates, priorityUpdates, sharedProjectId, statusUpdates } from '@/features/tasks/bulkUpdates'
import { cycleDates, cycleName, cyclePickerGroups, cycleTiming, ESTIMATE_OPTIONS, estimateLabel, parseEstimate } from '@/features/tasks/planningLib'
import { DueDateDialog } from '@/features/tasks/components/DueDateDialog'
import { PriorityIcon } from '@/features/tasks/components/PriorityIcon'
import { LabelPill } from '@/features/tasks/components/TaskLabels'
import { PRIORITY_LABEL, PRIORITY_ORDER } from '@/features/tasks/taskMeta'
import { useMoveToProject } from '@/features/tasks/useMoveToProject'
import { useTrashTasks } from '@/features/tasks/useTrashTasks'
import { GroupIcon } from '@/features/views/components/GroupIcon'
import { groupTasks, type GroupContext } from '@/features/views/grouping'
import type { User } from '@/features/workspaces/models'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { taskPath } from '@/lib/taskLinks'
import { focusTaskRow, focusedTaskId, useTaskTarget } from '@/shortcuts/taskTarget'
import { useCommand } from '@/shortcuts/useCommand'
import { writeClipboard } from '@/lib/clipboard'
import { switchWorkspaceHref } from '@/features/workspaces/navigation'
import { linkOrigin } from '@/lib/orbitApp'

type TaskField = 'status' | 'priority' | 'assignee' | 'labels' | 'dueDate' | 'project' | 'milestone' | 'cycle' | 'estimate'

const FIELD_TITLE: Record<TaskField, string> = {
  status: 'Change status',
  priority: 'Change priority',
  assignee: 'Change assignee',
  labels: 'Change labels',
  dueDate: 'Set due date',
  project: 'Move to project',
  milestone: 'Change milestone',
  cycle: 'Change cycle',
  estimate: 'Set estimate',
}

interface TaskCommandsProps {
  /** The tasks in view, or the open task. */
  tasks: Task[]
  users: User[]
  labels: LabelRecord[]
  statuses: TaskStatusDef[]
  groupContext: GroupContext
  currentUserId: string
}

/** The task commands of the keyboard and the command menu. They act on the target tasks: the selection, the focused
 *  row, the row under the pointer, or the open task. A property command opens one list of options for all of them. */
export function TaskCommands({ tasks, users, labels, statuses, groupContext, currentUserId }: TaskCommandsProps) {
  const { workspace } = useWorkspace()
  const { getTargetIds, openTaskId, setSelected, pointer } = useTaskTarget()
  const bulkTasks = useBulkTasks(workspace.id)
  const trashTasks = useTrashTasks(workspace.id)
  const moveToProject = useMoveToProject(workspace.id)
  // every project: a project page's group context knows only its own
  const projects = useProjects(workspace.id).data ?? []
  // `focused`: the row that had the keyboard focus, to give it back when the list closes
  const [menu, setMenu] = useState<{ field: TaskField; ids: string[]; focused: string | null } | null>(null)
  // the estimate list offers what is typed as a value of its own
  const [search, setSearch] = useState('')

  const targets = () => {
    const ids = getTargetIds()
    return tasks.filter((task) => ids.includes(task.id))
  }
  const available = () => targets().length > 0
  const mutate = (updates: BulkItem[]) => {
    if (updates.length > 0) bulkTasks.mutate(updates)
  }
  const open = (field: TaskField) => () => {
    setSearch('')
    setMenu({ field, ids: targets().map((task) => task.id), focused: focusedTaskId() })
  }
  // milestones and cycles belong to one project
  const oneProject = () => available() && sharedProjectId(targets()) !== null
  // one task only: these have no form for several tasks
  const single = () => targets().length === 1
  const copy = (text: string, done: string) => void writeClipboard(text).then(() => toast(done), () => toast.error('Could not copy to the clipboard.'))

  useCommand('task.setStatus', open('status'), { available })
  useCommand('task.setPriority', open('priority'), { available })
  useCommand('task.setAssignee', open('assignee'), { available })
  useCommand('task.setLabels', open('labels'), { available })
  useCommand('task.setDueDate', open('dueDate'), { available })
  // a built-in property the workspace hides (Settings, Task fields) has no command
  useCommand('task.setMilestone', showsTaskProperty(workspace, 'milestone') ? open('milestone') : null, { available: oneProject })
  useCommand('task.setCycle', showsTaskProperty(workspace, 'cycle') ? open('cycle') : null, { available: oneProject })
  useCommand('task.setEstimate', showsTaskProperty(workspace, 'estimate') ? open('estimate') : null, { available })
  useCommand('task.moveToProject', open('project'), { available: () => available() && projects.length > 1 })
  useCommand('task.assignMe', () => mutate(assignUpdates(targets(), currentUserId)), { available })
  useCommand('task.copyId', () => copy(targets()[0].identifier, 'Copied task ID'), { available: single })
  useCommand('task.copyLink', () => copy(`${linkOrigin()}${switchWorkspaceHref(taskPath(targets()[0]), '', workspace.id)}`, 'Copied task link'), { available: single })
  // the open task has its own trash action, which also closes the page
  useCommand('task.trash', openTaskId ? null : async () => {
    if (await trashTasks(targets())) setSelected([])
  }, { available })

  // the live tasks, so that a second choice in the same list sends the current versions
  const menuTasks = menu ? tasks.filter((task) => menu.ids.includes(task.id)) : []
  const menuProjectId = menu?.field === 'milestone' || menu?.field === 'cycle' ? sharedProjectId(menuTasks) : null
  const milestones = useMilestones(workspace.id, menu?.field === 'milestone' ? menuProjectId ?? undefined : undefined).data ?? []
  const cycles = useCycles(workspace.id, menu?.field === 'cycle' ? menuProjectId ?? undefined : undefined).data ?? []
  if (!menu || menuTasks.length === 0) return null
  const close = () => {
    setMenu(null)
    // a change can move the row to another group, which mounts it again: the keyboard stays on the task
    const row = menu.focused
    if (row) setTimeout(() => {
      if (focusedTaskId() !== row) focusTaskRow(row, pointer)
    }, 50)
  }
  const scope = menuTasks.length === 1 ? menuTasks[0].identifier : `${menuTasks.length} tasks`

  if (menu.field === 'dueDate') {
    return (
      <DueDateDialog
        tasks={menuTasks}
        onClose={close}
        onPick={(start, end) => {
          mutate(dueUpdates(menuTasks, start, end))
          close()
        }}
      />
    )
  }

  const statusOptions = groupTasks([], 'status', { ...groupContext, showEmpty: true }).filter((group) => !group.value?.startsWith('duplicate:'))
  const statusKeys = new Set(statusOptions.filter((group) => statusUpdates(menuTasks, statuses, group.value).length === 0).map((group) => group.key))
  /** One choice is the answer: send it and close. */
  const choose = (updates: BulkItem[]) => {
    mutate(updates)
    close()
  }
  const cycleGroups = cyclePickerGroups(cycles)
  const cycleItem = (cycle: Cycle) => (
    <CommandItem key={cycle.id} value={`${cycleName(cycle)} ${cycle.number}`} data-checked={menuTasks.every((task) => task.cycleId === cycle.id)} onSelect={() => choose(cycleUpdates(menuTasks, cycle))}>
      <span className="flex-1 truncate">{cycleName(cycle)}{cycleTiming(cycle) === 'current' ? ' · Current' : ''}</span>
      <span className="text-xs text-muted-foreground tabular-nums">{cycleDates(cycle)}</span>
    </CommandItem>
  )
  const typedEstimate = parseEstimate(search)

  return (
    <CommandDialog open onOpenChange={(next) => { if (!next) close() }} title={FIELD_TITLE[menu.field]} description={scope} className="flex max-h-[60vh] flex-col sm:max-w-md">
      <Command className="min-h-0 bg-transparent p-0">
        <div className="px-3 pt-2.5 pb-1">
          <span className="rounded-sm bg-muted px-1.5 py-0.5 text-xs text-muted-foreground">{scope}</span>
        </div>
        <CommandInput autoFocus placeholder={menu.field === 'estimate' ? 'Points…' : `${FIELD_TITLE[menu.field]}…`} value={search} onValueChange={setSearch} />
        <CommandList className="mx-1.5 mt-1 mb-1.5 max-h-none min-h-0 flex-1 rounded-lg bg-background p-1 ring-1 ring-border">
          <CommandEmpty className="p-6 text-[0.8125rem] text-muted-foreground">No match</CommandEmpty>
          {menu.field === 'status' ? statusOptions.map((group) => (
            <CommandItem key={group.key} value={group.label} data-checked={statusKeys.has(group.key)} onSelect={() => choose(statusUpdates(menuTasks, statuses, group.value))}>
              <GroupIcon group={group} context={groupContext} />
              {group.label}
            </CommandItem>
          )) : null}
          {menu.field === 'priority' ? PRIORITY_ORDER.map((priority) => (
            <CommandItem key={priority} value={PRIORITY_LABEL[priority]} data-checked={menuTasks.every((task) => task.priority === priority)} onSelect={() => choose(priorityUpdates(menuTasks, priority))}>
              <PriorityIcon priority={priority} />
              {PRIORITY_LABEL[priority]}
            </CommandItem>
          )) : null}
          {/* assignees and labels are sets: the list stays open so several can be flipped in a row */}
          {menu.field === 'assignee' ? users.map((user) => (
            <CommandItem key={user.id} value={user.name} data-checked={menuTasks.every((task) => task.assigneeIds.includes(user.id))} onSelect={() => mutate(assigneeToggleUpdates(menuTasks, user.id))}>
              <UserAvatar user={user} size={16} />
              {user.name}
            </CommandItem>
          )) : null}
          {menu.field === 'labels' ? labelChoices(menuTasks, labels).map((label) => (
            <CommandItem key={label.id} value={label.name} data-checked={everyTaskHasLabel(menuTasks, labels, label)} onSelect={() => mutate(labelToggleUpdates(menuTasks, labels, label))}>
              <LabelPill label={label} />
            </CommandItem>
          )) : null}
          {menu.field === 'milestone' ? (
            <>
              <CommandItem value="No milestone" data-checked={menuTasks.every((task) => !task.milestoneId)} onSelect={() => choose(milestoneUpdates(menuTasks, null))}>No milestone</CommandItem>
              {milestones.map((milestone) => (
                <CommandItem key={milestone.id} value={milestone.name} data-checked={menuTasks.every((task) => task.milestoneId === milestone.id)} onSelect={() => choose(milestoneUpdates(menuTasks, milestone))}>
                  {milestone.name}
                </CommandItem>
              ))}
            </>
          ) : null}
          {menu.field === 'cycle' ? (
            <>
              <CommandItem value="No cycle" data-checked={menuTasks.every((task) => !task.cycleId)} onSelect={() => choose(cycleUpdates(menuTasks, null))}>No cycle</CommandItem>
              {cycleGroups.open.map(cycleItem)}
              {cycleGroups.past.length > 0 ? <CommandGroup heading="Past cycles">{cycleGroups.past.map(cycleItem)}</CommandGroup> : null}
            </>
          ) : null}
          {menu.field === 'estimate' ? (
            <>
              {typedEstimate !== null && !(ESTIMATE_OPTIONS as readonly number[]).includes(typedEstimate) ? (
                <CommandItem value={search} onSelect={() => choose(estimateUpdates(menuTasks, typedEstimate))}>{estimateLabel(typedEstimate)}</CommandItem>
              ) : null}
              <CommandItem value="No estimate" data-checked={menuTasks.every((task) => task.estimate == null)} onSelect={() => choose(estimateUpdates(menuTasks, null))}>No estimate</CommandItem>
              {ESTIMATE_OPTIONS.map((points) => (
                <CommandItem key={points} value={`${points} ${estimateLabel(points)}`} data-checked={menuTasks.every((task) => task.estimate === points)} onSelect={() => choose(estimateUpdates(menuTasks, points))}>
                  {estimateLabel(points)}
                </CommandItem>
              ))}
            </>
          ) : null}
          {menu.field === 'project' ? projects.map((project) => (
            <CommandItem key={project.id} value={`${project.name} ${project.key}`} data-checked={menuTasks.every((task) => task.projectId === project.id)} onSelect={() => {
              moveToProject(menuTasks, project)
              close()
            }}>
              <ProjectMark project={project} className="size-2" />
              <span className="flex-1 truncate">{project.name}</span>
              <ProjectLock project={project} />
              <span className="text-xs text-muted-foreground tabular-nums">{project.key}</span>
            </CommandItem>
          )) : null}
        </CommandList>
      </Command>
    </CommandDialog>
  )
}
