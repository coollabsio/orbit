import { useShortcutTitle } from '@/shortcuts/shortcutText'
import { TaskCommands } from '@/features/tasks/TaskCommands'
import { focusTaskRow, useListNavigation, useTaskTarget, visibleTaskIds } from '@/shortcuts/taskTarget'
import { TaskTargetProvider } from '@/shortcuts/TaskTargetProvider'
import { useEffect, useMemo, useRef, useState } from 'react'
import { useLocation, useNavigate, useParams, useSearchParams } from 'react-router'
import { useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { UNDO_TOAST_DURATION } from '@/lib/toast'
import { loadFailed } from '@/lib/connection'
import { Bookmark, ChevronDown, Import, Add as Plus, Setting2 as Settings, TaskSquare as SquareCheck } from 'reicon-react'
import { cn } from 'cn'
import { ApiProblem } from '@orbit/api/problem'
import { Button } from '@/components/ui/button'
import { Tip } from '@/components/common/Tip'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { EmptyState } from '@/components/common/EmptyState'
import { Pane, PaneHeader, PaneTitle } from '@/components/common/Pane'
import { useCurrentUser } from '@/features/auth/api'
import { useTeamMembers } from '@/features/workspaces/api'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useAllStatuses, useProjects } from '@/features/tasks/api/projects'
import { useLabels } from '@/features/tasks/api/labels'
import { showsTaskProperty } from '@orbit/api/taskProperties'
import { useProjectsMilestones } from '@/features/tasks/api/milestones'
import { useProjectsCycles } from '@/features/tasks/api/cycles'
import { projectLabels } from '@/features/tasks/taskMeta'
import { taskFromRecord } from '@/features/tasks/api/models'
import { taskPath, taskSlug } from '@/lib/taskLinks'
import {
  cachedTaskSlug,
  prefetchTaskDetail,
  primeTaskAlias,
  useCommentAttachments,
  useTask,
  useTaskRouteId,
  useTaskActivity,
  useTaskAttachments,
  useTaskComments,
  useTaskGithubLinks,
  useTaskRelations,
  useTaskWorkspace,
  useSubIssues,
} from '@/features/tasks/api/tasks'
import { TaskBoard } from '@/features/tasks/components/TaskBoard'
import { TaskContextMenu } from '@/features/tasks/components/TaskContextMenu'
import { TaskDetail } from '@/features/tasks/components/TaskDetail'
import { TaskList } from '@/features/tasks/components/TaskList'
import { TaskSearchBox } from '@/features/tasks/components/TaskSearchBox'
import { NewProjectModal } from '@/features/tasks/components/NewProjectModal'
import { ProjectLock } from '@/features/tasks/components/ProjectLock'
import { ProjectMark } from '@/components/common/ProjectMark'
import { isTaskNotFound, taskUnavailableDescription } from '@/features/tasks/taskAvailability'
import { switchWorkspaceHref } from '@/features/workspaces/navigation'
import { quickSearchTasks, resolveStatusId } from '@/features/tasks/tasksLib'
import { useMatchingTaskIds } from '@/features/search/api'
import { TaskTimeline, type TimelineHandle } from '@/features/tasks/timeline/TaskTimeline'
import { TimelineControls } from '@/features/tasks/timeline/TimelineControls'
import { useTimelineZoom } from '@/features/tasks/timeline/useTimelineZoom'
import { taskRedirect } from '@/features/tasks/taskNavigation'
import { useTaskQuery } from '@/features/views/api/taskQuery'
import { useSavedView, useViewPreference } from '@/features/views/api/views'
import { useFilterTaskRefs } from '@/features/views/useFilterTaskRefs'
import { createDefaultsFromFilter, type GroupContext } from '@/features/views/grouping'
import { groupCreateFields, type GroupValues } from '@/features/views/layoutGroups'
import { AdvancedFilterDialog } from '@/features/views/components/AdvancedFilterDialog'
import { DisplayPopover } from '@/features/views/components/DisplayPopover'
import { displayFields } from '@/features/views/displayMeta'
import { useProjectTaskFields, useTaskFields } from '@/features/tasks/api/fields'
import { FilterBar, FilterButton } from '@/features/views/components/FilterBar'
import { SaveViewDialog, type SaveViewMode } from '@/features/views/components/SaveViewDialog'
import { ViewChanges } from '@/features/views/components/ViewChanges'
import { ViewHeader, ViewNotFound, ViewStateBanner } from '@/features/views/components/ViewHeader'
import { PRESET_LABEL, type FilterOptions } from '@/features/views/filterFields'
import { useCommand } from '@/shortcuts/useCommand'
import { useCreateTaskDefaults, useOpenNewTask } from '@/features/tasks/newTask'
import { rebaseViewSessionEdit, useViewState, type ViewSource } from '@/features/views/useViewState'
import { validateFilterOnServer } from '@/features/views/validateFilter'
import { tasksPageEntity, useAssistantContext } from '@/features/assistant/useAssistantContext'
import { countConditions, DEFAULT_DISPLAY, emptyFilter, isTaskPreset, normalizeViewState, pageDisplay, pageKeyFor, shownFilter, type TaskPreset } from '@/features/views/viewState'

const EMPTY_PROJECTS: NonNullable<ReturnType<typeof useProjects>['data']> = []
const EMPTY_LABELS: NonNullable<ReturnType<typeof useLabels>['data']> = []
const EMPTY_FIELDS: NonNullable<ReturnType<typeof useTaskFields>['data']> = []
const OPEN_WAIT_MS = 300
/** The last task open from each list page (its path and query): back on the list, that row has the keyboard focus. */
const lastOpenTask = new Map<string, string>()

/** History state of a task URL: the project page it was opened from, where closing returns, and whether the
 * previous history entry is another task (closing then returns to it). */
type TaskOrigin = { originProject: string | null; fromTask?: boolean }

const PRESET_TITLE: Record<TaskPreset, string> = {
  mine: 'My tasks',
  overdue: 'Overdue',
  due_soon: 'Due soon',
  current_week: 'This week',
  my_week: 'My week',
}

export function TasksPage() {
  const { workspace } = useWorkspace()
  const { taskId: taskParam } = useParams()
  // the URL names the task by identifier (`ENG-12`) or id; the provider and every query use the id
  const { taskId } = useTaskRouteId(workspace.id, taskParam)
  return (
    <TaskTargetProvider key={workspace.id} openTaskId={taskId ?? null}>
      <WorkspaceTasksPage />
    </TaskTargetProvider>
  )
}

function WorkspaceTasksPage() {
  const { workspace, workspaces } = useWorkspace()
  const { taskId: taskParam, viewId } = useParams()
  const taskRoute = useTaskRouteId(workspace.id, taskParam)
  /** The open task's id, once the route segment is resolved. */
  const taskId = taskRoute.taskId
  /** A task URL is open (it may still be resolving). */
  const detailOpen = Boolean(taskParam)
  const navigate = useNavigate()
  const location = useLocation()
  const [searchParams, setSearchParams] = useSearchParams()
  const projectsQuery = useProjects(workspace.id)
  const projects = projectsQuery.data ?? EMPTY_PROJECTS
  const statusesQuery = useAllStatuses(workspace.id, projects)
  const membersQuery = useTeamMembers(workspace.id)
  const labelsQuery = useLabels(workspace.id)
  const currentUser = useCurrentUser()
  const queryClient = useQueryClient()
  const [showNewProject, setShowNewProject] = useState(false)
  const [pxPerDay, setPxPerDay] = useTimelineZoom()
  const timelineRef = useRef<TimelineHandle>(null)

  // A saved view (`/views/:viewId`) or a page (`/tasks`, `?project=`, `?view=<preset>`) drives filters and display.
  const basePath = viewId ? `/views/${viewId}` : '/tasks'
  const projectFilter = viewId ? null : searchParams.get('project')
  // an open task registers after the list, so it wins
  useAssistantContext(tasksPageEntity(viewId, projectFilter))
  const presetParam = searchParams.get('view')
  const preset: TaskPreset | null = !viewId && isTaskPreset(presetParam) ? presetParam : null
  const source = useMemo<ViewSource>(() => viewId
    ? { kind: 'view', viewId }
    : { kind: 'page', pageKey: pageKeyFor({ projectId: projectFilter, preset }), preset, projectId: projectFilter },
  [viewId, projectFilter, preset])
  const viewState = useViewState(workspace.id, source)
  const savedView = useSavedView(workspace.id, viewId)
  // the same query useViewState reads: a page stays loading after a failed load, so the error shows from here
  const preference = useViewPreference(workspace.id, source.kind === 'page' ? source.pageKey : 'all', source.kind === 'page')
  // a saved view that failed to load has no state: never run the task query with defaults in its place
  const viewUnavailable = source.kind === 'view' && !viewState.isLoading && viewState.view === undefined
  // milestone and cycle groupings belong to a single project's page
  // so do the built-in properties the workspace hides: their saved groupings, orderings and conditions read as unset
  const display = pageDisplay(viewState.state.display, projectFilter, workspace)
  const userFilter = shownFilter(viewState.state.filter, workspace)
  const effectiveFilter = shownFilter(viewState.effective, workspace)
  const layout = display.layout
  const tasksQuery = useTaskQuery(workspace.id, effectiveFilter, display, !viewState.isLoading && !viewUnavailable)
  const taskRefs = useFilterTaskRefs(workspace.id, userFilter)

  // Quick search is local and never saved (spec §3); another preset or view starts with an empty box.
  const [search, setSearch] = useState('')
  const [advancedOpen, setAdvancedOpen] = useState(false)
  // `instant`: opened from the keyboard (Cmd/Ctrl+S), so the dialog skips its entrance animation
  const [saveDialog, setSaveDialog] = useState<{ mode: SaveViewMode; instant: boolean } | null>(null)
  const openSaveDialog = (mode: SaveViewMode, instant = false) => setSaveDialog({ mode, instant })
  // the Views page's "New view" opens the Save view dialog on a task page, once
  const wantsSaveView = source.kind === 'page' && searchParams.get('save_view') === '1'
  useEffect(() => {
    if (!wantsSaveView) return
    setSaveDialog({ mode: 'create', instant: false })
    const next = new URLSearchParams(searchParams)
    next.delete('save_view')
    setSearchParams(next, { replace: true })
  }, [wantsSaveView, searchParams, setSearchParams])
  const scopeKey = viewId ? `view:${viewId}` : `preset:${preset ?? 'all'}`
  const lastScope = useRef(scopeKey)
  useEffect(() => {
    if (lastScope.current !== scopeKey) {
      setSearch('')
      lastScope.current = scopeKey
    }
  }, [scopeKey])

  const detailQuery = useTask(workspace.id, taskId)
  const commentsQuery = useTaskComments(workspace.id, taskId)
  const activityQuery = useTaskActivity(workspace.id, taskId)
  const attachmentsQuery = useTaskAttachments(workspace.id, taskId)
  const commentAttachments = useCommentAttachments(workspace.id, taskId, commentsQuery.data ?? [])
  // TaskDetail reads these from the same cache; waiting here keeps the first paint stable
  // (GitHub links decide whether the title and description are editable)
  const githubLinksQuery = useTaskGithubLinks(workspace.id, taskId)
  const relationsQuery = useTaskRelations(workspace.id, taskId)
  const subIssuesQuery = useSubIssues(workspace.id, taskId)
  const detailPending = detailQuery.isPending || activityQuery.isPending || commentsQuery.isPending || attachmentsQuery.isPending
    || commentAttachments.isPending || githubLinksQuery.isPending || relationsQuery.isPending || subIssuesQuery.isPending
  // wait only for the first paint: a new comment adds a pending attachments query, which must not blank the open task
  const [shownTaskId, setShownTaskId] = useState<string>()
  if (taskId && !detailPending && shownTaskId !== taskId) setShownTaskId(taskId)
  const detailLoading = detailPending && shownTaskId !== taskId

  // A task link does not name its workspace: one this workspace does not have opens in the user's workspace that
  // has it. A link that names its workspace (`?workspace=`) is not searched elsewhere.
  const taskNotFound = isTaskNotFound(taskRoute.error) || isTaskNotFound(detailQuery.error)
  const workspaceIds = useMemo(() => workspaces.map((item) => item.id), [workspaces])
  const taskWorkspace = useTaskWorkspace(workspace.id, workspaceIds, taskParam, taskNotFound && !searchParams.has('workspace'))
  const taskElsewhere = taskNotFound && (taskWorkspace.isFetching || Boolean(taskWorkspace.data))
  useEffect(() => {
    if (taskNotFound && taskWorkspace.data) {
      navigate(switchWorkspaceHref(location.pathname, location.search, taskWorkspace.data), { replace: true, state: location.state })
    }
  }, [location.pathname, location.search, location.state, navigate, taskNotFound, taskWorkspace.data])

  const records = tasksQuery.tasks
  const tasks = useMemo(() => records.map((record) => taskFromRecord(record, projects.find((project) => project.id === record.project_id))), [projects, records])
  // the server matches words in any order, word forms and comments; until it answers, the local filter stands in
  const matchingIds = useMatchingTaskIds(workspace.id, search)
  const visibleTasks = useMemo(() => {
    if (!matchingIds) return quickSearchTasks(tasks, search)
    // past the server's cap a loaded task may be left out: the local filter still keeps it
    const local = matchingIds.complete ? null : new Set(quickSearchTasks(tasks, search).map((task) => task.id))
    return tasks.filter((task) => matchingIds.ids.has(task.id) || local?.has(task.id))
  }, [tasks, search, matchingIds])
  // a project page knows its project's milestones and cycles; other pages load those the loaded tasks name
  const milestones = useProjectsMilestones(workspace.id, projectFilter ? [projectFilter] : tasks.flatMap((task) => (task.milestoneId ? [task.projectId] : [])))
  const cycles = useProjectsCycles(workspace.id, projectFilter ? [projectFilter] : tasks.flatMap((task) => (task.cycleId ? [task.projectId] : [])))
  // tasks the activity feed may name: the loaded rows, relations and sub-issues
  const knownNumbers = new Map<string, number>([
    ...records.map((record) => [record.id, record.number] as const),
    ...(relationsQuery.data ?? []).map((relation) => [relation.task.id, relation.task.number] as const),
    ...(subIssuesQuery.data?.items ?? []).map((record) => [record.id, record.number] as const),
  ])
  const activeTask = detailQuery.data
    ? taskFromRecord(detailQuery.data, projects.find((project) => project.id === detailQuery.data?.project_id), commentsQuery.data, [...(attachmentsQuery.data ?? []), ...commentAttachments.data], activityQuery.data, projects, knownNumbers)
    : undefined
  const users = membersQuery.data ?? []
  const labels = labelsQuery.data ?? EMPTY_LABELS
  const taskFields = useTaskFields(workspace.id).data ?? EMPTY_FIELDS
  const projectTaskFields = useProjectTaskFields(workspace.id, projectFilter ?? undefined).data
  // Display offers a project page's own fields; filters offer the whole gallery (a value counts in any project)
  const displayTaskFields = displayFields(taskFields, projectFilter ? projectTaskFields ?? EMPTY_FIELDS : null, display)
  // a project page offers only its project's labels; other pages merge same-named labels of every project
  const pageLabels = projectFilter ? projectLabels(labels, projectFilter) : labels
  const filterOptions: FilterOptions = {
    statuses: statusesQuery.data,
    members: users,
    labels,
    projectId: projectFilter,
    projects,
    milestones,
    cycles,
    currentUserId: currentUser.data?.id ?? '',
    taskRefs,
    taskFields,
    workspace,
  }
  const presetLabel = source.kind === 'page' && source.preset ? PRESET_LABEL[source.preset] : null
  const state = {
    currentUserId: currentUser.data?.id ?? '',
    users,
    statuses: statusesQuery.data,
    labels,
    tasks,
  }
  // Grouping and new-task defaults see only the page's own workflow: a project page knows only its project and its statuses.
  const groupContext: GroupContext = {
    statuses: projectFilter ? statusesQuery.data.filter((status) => status.projectId === projectFilter) : statusesQuery.data,
    members: users,
    labels: pageLabels,
    projects: projectFilter ? projects.filter((project) => project.id === projectFilter) : projects,
    milestones,
    cycles,
    currentUserId: state.currentUserId,
    showEmpty: display.show_empty_groups,
  }
  // collapsed groups are remembered per page (not part of the view state)
  const collapseScope = source.kind === 'view' ? `view:${source.viewId}` : source.pageKey

  const detailParams = new URLSearchParams(searchParams)
  detailParams.delete('project')
  const detailSearch = detailParams.toString()
  const detailSearchSuffix = detailSearch ? `?${detailSearch}` : ''

  // Closing a task returns to the page it was opened from: a list page passes its project along in the
  // history state, and related tasks opened from the detail keep it. Without one (a link) it is `/tasks`.
  const originProject = viewId ? null : detailOpen ? (location.state as TaskOrigin | null)?.originProject ?? null : projectFilter
  const originState: TaskOrigin = { originProject }
  const closeParams = new URLSearchParams(detailParams)
  closeParams.delete('redirect')
  if (originProject) closeParams.set('project', originProject)
  const closeSearch = closeParams.toString()
  const closeSearchSuffix = closeSearch ? `?${closeSearch}` : ''
  const redirect = taskRedirect(searchParams)

  const setProjectFilter = (projectId: string | null) => {
    const next = new URLSearchParams(searchParams)
    if (projectId) next.set('project', projectId)
    else next.delete('project')
    if (detailOpen || viewId) navigate(`/tasks${next.size > 0 ? `?${next}` : ''}`)
    else setSearchParams(next, { replace: true })
  }
  // keep the current view on screen until the task can render complete (at most OPEN_WAIT_MS)
  const opening = useRef<string | null>(null)
  const { order, pointer } = useTaskTarget()
  const openTask = (id: string) => {
    opening.current = id
    // the rows as shown now: next and previous in task detail follow this order
    const shown = visibleTaskIds(pointer)
    if (shown.length > 0) order.current = shown
    const wait = new Promise((resolve) => setTimeout(resolve, OPEN_WAIT_MS))
    void Promise.race([prefetchTaskDetail(queryClient, workspace.id, id), wait]).then(() => {
      // the identifier once the task is cached (the URL says ENG-12); the id if the prefetch is still running
      if (opening.current === id) navigate(`${basePath}/${cachedTaskSlug(queryClient, workspace.id, id)}${detailSearchSuffix}`, { state: { ...originState, fromTask: detailOpen } satisfies TaskOrigin })
    })
  }
  const closeTask = () => {
    if ((location.state as TaskOrigin | null)?.fromTask) navigate(-1)
    else navigate(redirect ?? `${basePath}${closeSearchSuffix}`)
  }

  useEffect(() => {
    if (!taskParam || !searchParams.has('project')) return
    navigate(`${basePath}/${encodeURIComponent(taskParam)}${detailSearchSuffix}`, { replace: true, state: { originProject: viewId ? null : searchParams.get('project') } satisfies TaskOrigin })
  }, [basePath, detailSearchSuffix, navigate, searchParams, taskParam, viewId])

  // The URL follows the task's identifier: an id URL (an old link) and a stale identifier (the task moved to another
  // project, or its project key changed) are replaced. The new segment is primed, so it resolves without a request.
  const detailRecord = detailQuery.data
  const detailProjectKey = projects.find((project) => project.id === detailRecord?.project_id)?.key
  const canonicalSlug = detailRecord && detailProjectKey ? taskSlug({ id: detailRecord.id, number: detailRecord.number, projectKey: detailProjectKey }) : null
  useEffect(() => {
    if (!taskParam || !taskId || !canonicalSlug || canonicalSlug === taskParam) return
    primeTaskAlias(queryClient, workspace.id, canonicalSlug, taskId)
    navigate(`${taskPath({ id: taskId, number: detailRecord?.number, projectKey: detailProjectKey }, basePath)}${location.search}`, { replace: true, state: location.state })
  }, [basePath, canonicalSlug, detailProjectKey, detailRecord?.number, location.search, location.state, navigate, queryClient, taskId, taskParam, workspace.id])

  // Esc closes the task, unless it belongs to a field, an open menu or a dialog
  useCommand('detail.close', detailOpen ? closeTask : null)
  const stepTask = (step: 1 | -1) => {
    const ids = order.current.length > 0 ? order.current : visibleTasks.map((task) => task.id)
    const next = taskId ? ids[ids.indexOf(taskId) + step] : undefined
    if (taskId && ids.includes(taskId) && next) openTask(next)
  }
  useCommand('detail.next', taskId ? () => stepTask(1) : null)
  useCommand('detail.prev', taskId ? () => stepTask(-1) : null)

  // `viewState.isLoading` too: after a page or view switch the disabled task query still shows the previous
  // page's tasks as placeholder data, which must not render under the new page's title and placeholder display.
  const pending = viewState.isLoading || projectsQuery.isPending || statusesQuery.isPending || membersQuery.isPending || labelsQuery.isPending
  const tasksShown = !detailOpen && !pending && !tasksQuery.isLoading && !tasksQuery.error
  // closing a task returns to the list as it was: same scroll position, and the task's row has the focus
  const listKey = `${basePath}${closeSearchSuffix}`
  useEffect(() => {
    if (taskId) lastOpenTask.set(listKey, taskId)
  }, [listKey, taskId])
  useEffect(() => {
    const id = tasksShown ? lastOpenTask.get(listKey) : undefined
    if (!id || !visibleTaskIds(pointer).includes(id)) return
    // next frame: a virtual list puts its rows in the DOM only after it has measured its scroller
    const frame = requestAnimationFrame(() => focusTaskRow(id, pointer))
    return () => cancelAnimationFrame(frame)
  }, [listKey, pointer, tasksShown])
  // list keys work in every layout; rows can be selected in the list only (it has the bulk toolbar)
  useListNavigation(detailOpen ? null : openTask, { selectable: layout === 'list' })

  /** Starting properties of a new task; each group value wins over the filter default for its field. */
  const newTaskDefaults = (values: GroupValues) => {
    const fromGroup = groupCreateFields(values)
    const fromFilter = createDefaultsFromFilter(effectiveFilter, {
      ...groupContext,
      targetProjectId: fromGroup.projectId ?? projectFilter ?? projects[0]?.id ?? null,
    })
    // a project group wins; otherwise the filter's single project, then the page or first project
    const projectId = fromGroup.projectId ?? fromFilter.project_id
    // the filter's status was resolved in the filter's project; only reuse it for that project
    const filterStatusId = fromFilter.project_id === projectId ? fromFilter.status_id : undefined
    const statusId = !projectId ? undefined : fromGroup.statusKey
      ? resolveStatusId(statusesQuery.data, projectId, fromGroup.statusKey)
      : filterStatusId ?? resolveStatusId(statusesQuery.data, projectId, null)
    return { ...fromFilter, ...fromGroup.body, project_id: projectId, status_id: statusId }
  }

  useCreateTaskDefaults({ defaults: newTaskDefaults, onOpenTask: (task) => openTask(task.id) })
  const openNewTask = useOpenNewTask()
  const newTaskTitle = useShortcutTitle('task.create', 'New task')

  const activeProject = projects.find((project) => project.id === projectFilter)
  // the user's own conditions (a preset page's chip is not one): only then can they be cleared or saved as a view.
  // A changed display alone is not offered as a view: the page already remembers it.
  const filtered = countConditions(userFilter) > 0
  // the user's conditions go; a page's preset chip stays. A page saves at once, so the toast offers the way back.
  const clearFilters = () => {
    const previous = viewState.state.filter
    viewState.setFilter(emptyFilter())
    toast('Filters cleared', { duration: UNDO_TOAST_DURATION, action: { label: 'Undo', onClick: () => viewState.setFilter(previous) } })
  }
  const viewTitle = preset ? PRESET_TITLE[preset] : 'All tasks'

  if (viewUnavailable) {
    // a 404 is a deleted view or someone else's personal view; any other error keeps the generic boundary
    if (savedView.error instanceof ApiProblem && savedView.error.status === 404) return <ViewNotFound />
    return <TaskBoundary title="View unavailable" description="The server could not load this view." />
  }
  if (loadFailed(preference)) {
    return <TaskBoundary title="Tasks unavailable" description="The server could not load the settings for this page." />
  }
  // On a list, the task query loads and fails inside the list area, so the filter stays reachable to fix it.
  if (taskElsewhere) return <div className="flex-1 bg-background" />
  if (taskRoute.error) {
    return <TaskBoundary title="Task unavailable" description={taskUnavailableDescription(taskRoute.error)} />
  }
  // a task opens straight from a blank canvas: a loading message in between reads as a flicker
  if (detailOpen && (!taskId || pending || tasksQuery.isLoading || detailLoading)) return <div className="flex-1 bg-background" />
  if (pending) {
    return <TaskBoundary title="Loading tasks" description="Loading persisted workspace tasks." />
  }
  // With the task from before, a refetch that could not reach the server keeps it on screen; a 4xx (deleted, no access) does not.
  if (loadFailed(detailQuery)) {
    return <TaskBoundary title="Task unavailable" description={taskUnavailableDescription(detailQuery.error)} />
  }
  if (taskId && (loadFailed(commentsQuery) || loadFailed(activityQuery) || loadFailed(attachmentsQuery) || commentAttachments.isError)) {
    return <TaskBoundary title="Task unavailable" description="The server could not load this task." />
  }
  if (loadFailed(projectsQuery) || statusesQuery.isError || loadFailed(membersQuery) || loadFailed(labelsQuery) || (detailOpen && tasksQuery.error)) {
    return <TaskBoundary title="Tasks unavailable" description="The server could not load this workspace." />
  }

  return (
    <div className="flex min-h-0 min-w-0 flex-1 overflow-hidden bg-background" data-view={taskId ? 'detail' : 'list'}>
      <TaskCommands tasks={taskId ? (activeTask ? [activeTask] : []) : visibleTasks} users={users} labels={labels} statuses={statusesQuery.data} groupContext={groupContext} currentUserId={currentUser.data?.id ?? ''} />
      {taskId ? (
        <TaskDetail key={taskId} task={activeTask} project={projects.find((project) => project.id === activeTask?.projectId)} state={state} onClose={closeTask} onOpenTask={openTask} onOpenProject={(projectId) => navigate(`/tasks?project=${projectId}`)} />
      ) : (
        <Pane className="relative">
          <PaneHeader className="bg-background text-foreground max-[899px]:min-h-11 max-[899px]:flex-wrap max-[899px]:px-2 max-[899px]:py-1.5">
            {source.kind === 'view' ? (
              <ViewHeader
                workspaceId={workspace.id}
                controller={viewState}
                onEdit={() => openSaveDialog('edit')}
                onDuplicate={() => openSaveDialog('duplicate')}
                onDeleted={() => navigate('/views')}
              />
            ) : (
              <>
                <DropdownMenu>
                  <DropdownMenuTrigger
                    render={
                      <Button type="button" variant="ghost" className="min-w-0 gap-[7px] px-[7px] font-normal text-muted-foreground max-[899px]:max-w-[30vw]" aria-label="Select project">
                        {activeProject ? <ProjectMark project={activeProject} /> : null}
                        <span className="truncate">{activeProject?.name ?? 'All projects'}</span>{activeProject ? <ProjectLock project={activeProject} /> : null}<ChevronDown className="size-3.5 shrink-0" />
                      </Button>
                    }
                  />
                  <DropdownMenuContent className="w-auto min-w-[190px]">
                    <DropdownMenuItem className="data-active:bg-accent data-active:font-medium" data-active={projectFilter === null || undefined} onClick={() => setProjectFilter(null)}><SquareCheck />All projects</DropdownMenuItem>
                    {projects.map((project) => <div key={project.id} className="relative flex items-center">
                      <DropdownMenuItem className="min-w-0 flex-1 pr-8 data-active:bg-accent data-active:font-medium" data-active={project.id === projectFilter || undefined} onClick={() => setProjectFilter(project.id)}>
                        <ProjectMark project={project} />
                        <span className="min-w-0 flex-1 truncate">{project.name}</span>
                        <ProjectLock project={project} />
                      </DropdownMenuItem>
                      <Tip label="Project settings" side="right"><DropdownMenuItem className="absolute right-1 size-6 justify-center p-0 text-muted-foreground" aria-label={`${project.name} settings`} onClick={() => navigate(`/tasks/projects/${project.id}/settings`)}><Settings className="size-3.5" /></DropdownMenuItem></Tip>
                    </div>)}
                    <DropdownMenuSeparator />
                    <DropdownMenuItem onClick={() => setShowNewProject(true)}><Plus />New project</DropdownMenuItem>
                    <DropdownMenuItem onClick={() => navigate('/tasks-import')}><Import />Import from Asana</DropdownMenuItem>
                    <DropdownMenuItem onClick={() => navigate('/tasks-import/linear')}><Import />Import from Linear</DropdownMenuItem>
                    <DropdownMenuItem onClick={() => navigate('/tasks-import/trello')}><Import />Import from Trello</DropdownMenuItem>
                  </DropdownMenuContent>
                </DropdownMenu>
                <PaneTitle className="max-[899px]:min-w-0 max-[899px]:flex-1 max-[899px]:basis-0">{viewTitle}</PaneTitle>
                <div className="flex-1 max-[899px]:hidden" />
              </>
            )}
            {layout === 'timeline' ? <TimelineControls pxPerDay={pxPerDay} onZoomChange={setPxPerDay} onToday={() => timelineRef.current?.scrollToToday()} /> : null}
            <TaskSearchBox value={search} onChange={setSearch} />
            <FilterButton filter={userFilter} options={filterOptions} onChange={viewState.setFilter} onOpenAdvanced={() => setAdvancedOpen(true)} />
            <DisplayPopover
              display={display}
              // a view resets to its saved display (normalized like useViewState's dirty base), a page to the default
              defaultDisplay={viewState.view?.state ? normalizeViewState(viewState.view.state).display : DEFAULT_DISPLAY}
              onChange={viewState.setDisplay}
              projectPage={Boolean(projectFilter)}
              fields={displayTaskFields}
            />
            <Tip label={newTaskTitle} side="bottom"><Button aria-label="New task" className="max-[899px]:w-8 max-[899px]:px-0" onClick={() => openNewTask()}><Plus className="size-4" /><span className="max-[899px]:hidden">New task</span></Button></Tip>
          </PaneHeader>
          {viewState.stateError ? <ViewStateBanner /> : null}
          <FilterBar
            key={source.kind === 'view' ? source.viewId : source.pageKey}
            filter={userFilter}
            options={filterOptions}
            onChange={viewState.setFilter}
            presetLabel={presetLabel}
            onOpenAdvanced={() => setAdvancedOpen(true)}
            // saving sits beside the filter it saves, and only once the page differs from how it opens
            // the row's right end always holds what can be done with the current filter:
            // a page offers Clear all · Save view; a saved view with edits offers Reset · Save as new view · Update view
            actions={source.kind === 'view' ? (
              viewState.dirty ? <ViewChanges controller={viewState} onSaveAsNew={(options) => openSaveDialog('save_as_new', options?.instant)} /> : undefined
            ) : filtered ? (
              <>
                <Button type="button" variant="ghost" size="sm" className="animate-view-bar-enter text-muted-foreground" onClick={clearFilters}>
                  Clear all
                </Button>
                <Button type="button" variant="outline" size="sm" className="animate-view-bar-enter" onClick={() => openSaveDialog('create')}>
                  <Bookmark className="size-3.5" />
                  Save view
                </Button>
              </>
            ) : undefined}
          />
          <AdvancedFilterDialog
            open={advancedOpen}
            onOpenChange={setAdvancedOpen}
            filter={userFilter}
            options={filterOptions}
            onApply={viewState.setFilter}
            validate={(next) => validateFilterOnServer(workspace.id, next)}
          />
          <SaveViewDialog
            open={saveDialog !== null}
            onOpenChange={(open) => {
              if (!open) setSaveDialog(null)
            }}
            mode={saveDialog?.mode ?? 'create'}
            instant={saveDialog?.instant}
            workspaceId={workspace.id}
            // a page's preset and project scope become ordinary, editable conditions in the view
            state={{ filter: viewState.effective, display: viewState.state.display }}
            view={viewState.view}
            onSaved={(saved) => {
              if (saveDialog?.mode === 'save_as_new') viewState.discard()
              // our own rename moved the version: unsaved edits now build on it (another tab's change still conflicts)
              if (saveDialog?.mode === 'edit' && viewState.view) rebaseViewSessionEdit(workspace.id, saved.id, viewState.view.version, saved.version)
              if (saveDialog?.mode !== 'edit') navigate(`/views/${saved.id}`)
            }}
          />
          {showNewProject ? <NewProjectModal onClose={() => setShowNewProject(false)} onCreated={(project) => { setProjectFilter(project.id); setShowNewProject(false) }} /> : null}
          <div className={cn('min-h-0 flex-1', layout === 'timeline' ? 'overflow-hidden' : 'overflow-y-auto')}>
            {tasksQuery.error || tasksQuery.isLoading ? (
              <div className="flex h-full flex-col p-2 *:flex-1">
                {tasksQuery.error
                  ? <EmptyState icon={SquareCheck} title="Tasks unavailable" description="The server could not load tasks for this view. Change the filter or try again." action={<Button type="button" variant="outline" onClick={tasksQuery.retry}>Retry</Button>} />
                  : <EmptyState icon={SquareCheck} title="Loading tasks" description="Loading persisted workspace tasks." />}
              </div>
            ) : (
                <TaskContextMenu tasks={visibleTasks} users={users} labels={labels} statuses={statusesQuery.data} groupContext={groupContext} currentUserId={currentUser.data?.id ?? ''}>
                  {layout === 'timeline'
                    ? <TaskTimeline ref={timelineRef} key={workspace.id} tasks={visibleTasks} projects={projects} statuses={statusesQuery.data} users={users} groupBy={display.group_by} properties={display.properties} groupContext={groupContext} pxPerDay={pxPerDay} onZoomChange={setPxPerDay} onOpen={openTask} planning={projectFilter ? { milestones: showsTaskProperty(workspace, 'milestone') ? milestones : [], cycles: showsTaskProperty(workspace, 'cycle') ? cycles : [] } : null} />
                    : layout === 'board'
                    ? <TaskBoard key={`${workspace.id}:${collapseScope}`} tasks={visibleTasks} users={users} labels={labels} statuses={statusesQuery.data} projects={projects} taskFields={taskFields} display={display} groupContext={groupContext} collapseScope={collapseScope} activeTaskId={null} onOpen={openTask} />
                    : <TaskList key={`${workspace.id}:${collapseScope}`} tasks={visibleTasks} users={users} labels={labels} statuses={statusesQuery.data} projects={projects} taskFields={taskFields} display={display} groupContext={groupContext} collapseScope={collapseScope} onOpen={openTask} onAdd={(values) => openNewTask({ values })} />}
                </TaskContextMenu>
              )}
          </div>
        </Pane>
      )}
    </div>
  )
}

function TaskBoundary({ title, description }: { title: string; description: string }) {
  return <div className="flex min-h-0 min-w-0 flex-1 overflow-hidden bg-background"><Pane><EmptyState icon={SquareCheck} title={title} description={description} /></Pane></div>
}
