import { confirmAction } from '@/components/common/confirmAction'
import { keepPreviousData, queryOptions, useMutation, useInfiniteQuery, useQueries, useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query'
import { apiClient } from '@/api/client'
import type { createApiClient } from '@/api/client'
import { fetchAllPages } from '@/api/pagination'
import {
  bulkTasks,
  createComment,
  createTask,
  createTaskRelation,
  deleteComment,
  deleteTask,
  deleteTaskAttachment,
  deleteTaskRelation,
  emptyTaskTrash,
  getTask,
  getTrashedTask,
  listComments,
  listGithubLinks,
  listTaskActivity,
  listCommentAttachments,
  listTaskAttachments,
  listTaskRelations,
  listTaskTrash,
  purgeTask,
  listTasks,
  reorderTasks,
  restoreTask,
  updateComment,
  updateTask,
} from '@orbit/api/generated/sdk.gen'
import type {
  BulkItem,
  CreateTaskBody,
  ProjectRecord,
  CreateTaskRelationData,
  ListTasksData,
  PageTaskRecord,
  ReorderItem,
  TaskRecord,
  TaskRelationRecord,
  TaskUpdateBody,
  CommentRecord,
} from '@orbit/api/generated/types.gen'
import { queryKeys } from '@/api/queryKeys'
import { announceAutoClosed } from './autoClosed'
import { isTaskVersionConflict } from './conflicts'
import { findCachedTask, patchWorkspaceTask, reconcileWorkspaceTask, restoreWorkspaceTasks, snapshotTasks, type WorkspaceTaskSnapshot } from './optimistic'
import { isTaskUuid, normalizeTaskParam, taskSlug } from '@/lib/taskLinks'
import { loadFailed } from '@/lib/connection'
import { toast } from 'sonner'
import { isEmptyRichText } from '@/features/tasks/lib/richText'
import { takeSpend, todayLocalDate } from '@/features/tasks/timeLib'
import { invalidateTimeEntries, postTimeEntry } from './timeEntries'

type ApiClient = ReturnType<typeof createApiClient>
export type TaskFilters = NonNullable<ListTasksData['query']>
export const MAX_BULK_TASK_UPDATES = 100

export class BulkTaskLimitError extends Error {
  count: number

  constructor(count: number) {
    super(`Bulk task operations accept at most ${MAX_BULK_TASK_UPDATES} updates; received ${count}.`)
    this.count = count
  }
}

export async function taskListPage(
  client: ApiClient,
  workspaceId: string,
  filters: TaskFilters,
  cursor?: string,
): Promise<PageTaskRecord> {
  const { data } = await listTasks({
    client,
    path: { workspace_id: workspaceId },
    query: { ...filters, cursor },
    throwOnError: true,
  })
  if (!data) throw new Error('Tasks response was empty.')
  return data
}

export async function taskListAllPages(
  client: ApiClient,
  workspaceId: string,
  filters: TaskFilters,
): Promise<PageTaskRecord> {
  const items: TaskRecord[] = []
  let cursor: string | undefined
  do {
    const page = await taskListPage(client, workspaceId, filters, cursor)
    items.push(...page.items)
    cursor = nextTaskCursor(page)
  } while (cursor)
  return { items, next_cursor: null }
}

export function nextTaskCursor(page: PageTaskRecord): string | undefined {
  return page.next_cursor ?? undefined
}

function required<T>(data: T | undefined, message: string): T {
  if (data === undefined) throw new Error(message)
  return data
}

export function useTasks(workspaceId: string, filters: TaskFilters = {}, { exhaustive = false, enabled = true } = {}) {
  return useInfiniteQuery({
    queryKey: queryKeys.tasks.list(workspaceId, { ...filters, exhaustive }),
    enabled,
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam }) => exhaustive
      ? taskListAllPages(apiClient, workspaceId, filters)
      : taskListPage(apiClient, workspaceId, filters, pageParam),
    getNextPageParam: nextTaskCursor,
    placeholderData: keepPreviousData,
  })
}

// shared by the hooks and prefetchTaskDetail, so a prefetch fills exactly the cache the task view reads
function taskDetailQueries(workspaceId: string, taskId: string | undefined) {
  const id = taskId ?? ''
  const enabled = Boolean(taskId)
  return {
    task: queryOptions({
      queryKey: queryKeys.tasks.detail(workspaceId, id),
      enabled,
      queryFn: async () => {
        const { data } = await getTask({ client: apiClient, path: { workspace_id: workspaceId, task_id: id }, throwOnError: true })
        return required(data, 'Task response was empty.')
      },
    }),
    githubLinks: queryOptions({
      queryKey: [...queryKeys.tasks.detail(workspaceId, id), 'github-links'],
      enabled,
      queryFn: async () => {
        const { data } = await listGithubLinks({ client: apiClient, path: { workspace_id: workspaceId, task_id: id }, throwOnError: true })
        return required(data, 'GitHub links response was empty.')
      },
    }),
    comments: queryOptions({
      queryKey: queryKeys.comments(workspaceId, id),
      enabled,
      queryFn: async () => {
        const page = await fetchAllPages(async (cursor) => {
          const { data } = await listComments({ client: apiClient, path: { workspace_id: workspaceId, task_id: id }, query: { limit: 100, cursor }, throwOnError: true })
          return required(data, 'Comments response was empty.')
        })
        return page.items
      },
    }),
    activity: queryOptions({
      queryKey: queryKeys.taskActivity(workspaceId, id),
      enabled,
      queryFn: async () => {
        const page = await fetchAllPages(async (cursor) => {
          const { data } = await listTaskActivity({ client: apiClient, path: { workspace_id: workspaceId, task_id: id }, query: { limit: 100, cursor }, throwOnError: true })
          return required(data, 'Task activity response was empty.')
        })
        return page.items
      },
    }),
    attachments: queryOptions({
      queryKey: queryKeys.attachments(workspaceId, id),
      enabled,
      queryFn: async () => {
        const page = await fetchAllPages(async (cursor) => {
          const { data } = await listTaskAttachments({ client: apiClient, path: { workspace_id: workspaceId, task_id: id }, query: { limit: 100, cursor }, throwOnError: true })
          return required(data, 'Attachments response was empty.')
        })
        return page.items
      },
    }),
    relations: queryOptions({
      queryKey: queryKeys.taskRelations(workspaceId, id),
      enabled,
      queryFn: async (): Promise<TaskRelationRecord[]> => {
        const { data } = await listTaskRelations({ client: apiClient, path: { workspace_id: workspaceId, task_id: id }, throwOnError: true })
        return required(data, 'Task relations response was empty.')
      },
    }),
    subIssues: queryOptions({
      // under tasks.all: every task mutation's invalidation and optimistic patch reaches it
      queryKey: [...queryKeys.tasks.all(workspaceId), 'sub-issues', id],
      enabled,
      queryFn: () => taskListAllPages(apiClient, workspaceId, { parent_task_id: id, sort: 'created_at', order: 'asc', limit: 100 }),
    }),
  }
}

function commentAttachmentsQuery(workspaceId: string, taskId: string, commentId: string) {
  return queryOptions({
    queryKey: queryKeys.commentAttachments(workspaceId, taskId, commentId),
    queryFn: async () => {
      const page = await fetchAllPages(async (cursor) => {
        const { data } = await listCommentAttachments({ client: apiClient, path: { workspace_id: workspaceId, task_id: taskId, comment_id: commentId }, query: { limit: 100, cursor }, throwOnError: true })
        return required(data, 'Comment attachments response was empty.')
      })
      return page.items
    },
  })
}

/** Loads everything the task view shows, so it can open fully rendered. Never throws: the view reports errors itself. */
export async function prefetchTaskDetail(queryClient: QueryClient, workspaceId: string, taskId: string) {
  const queries = taskDetailQueries(workspaceId, taskId)
  await Promise.all([
    queryClient.prefetchQuery(queries.task),
    queryClient.prefetchQuery(queries.githubLinks),
    queryClient.prefetchQuery(queries.activity),
    queryClient.prefetchQuery(queries.attachments),
    queryClient.prefetchQuery(queries.relations),
    queryClient.prefetchQuery(queries.subIssues),
    queryClient.fetchQuery(queries.comments)
      .then((comments) => Promise.all(comments.map((comment) => queryClient.prefetchQuery(commentAttachmentsQuery(workspaceId, taskId, comment.id)))))
      .catch(() => undefined),
  ])
}

export function useTask(workspaceId: string, taskId: string | undefined) {
  return useQuery(taskDetailQueries(workspaceId, taskId).task)
}

/**
 * Route segments that name a task by identifier (`ENG-12`), resolved to its id. Outside `tasks.all` on purpose: an
 * identifier always names the same task, so a task write has nothing to refetch here and an entry never goes stale.
 * Numbers are never reused and the server keeps resolving a task's old identifiers after it moves to another
 * project; the task page then replaces the URL with the current one.
 */
const taskAliasKey = (workspaceId: string, param: string) => ['task-alias', workspaceId, normalizeTaskParam(param)] as const

/** Remembers that `slug` names `taskId`, so navigating to `/tasks/<slug>` needs no extra request. */
export function primeTaskAlias(queryClient: QueryClient, workspaceId: string, slug: string, taskId: string) {
  if (slug !== taskId) queryClient.setQueryData(taskAliasKey(workspaceId, slug), taskId)
}

/** The route segment of a cached task: its identifier when the task and its project are cached, else its id. */
export function cachedTaskSlug(queryClient: QueryClient, workspaceId: string, taskId: string): string {
  const record = queryClient.getQueryData<TaskRecord>(queryKeys.tasks.detail(workspaceId, taskId)) ?? findCachedTask(queryClient, workspaceId, taskId)
  const project = record && queryClient.getQueryData<ProjectRecord[]>(queryKeys.projects(workspaceId))?.find((item) => item.id === record.project_id)
  const slug = taskSlug({ id: taskId, number: record?.number, projectKey: project?.key })
  primeTaskAlias(queryClient, workspaceId, slug, taskId)
  return slug
}

/**
 * The task id a route segment names: a UUID as is, an identifier (`ENG-12`) through one GET that also fills the
 * detail cache. `taskId` stays undefined while it resolves and when it fails (`error`).
 */
export function useTaskRouteId(workspaceId: string, param: string | undefined): { taskId: string | undefined; error: Error | null } {
  const queryClient = useQueryClient()
  const byId = !param || isTaskUuid(param)
  const alias = useQuery({
    queryKey: taskAliasKey(workspaceId, param ?? ''),
    enabled: !byId,
    staleTime: Infinity,
    retry: false,
    queryFn: async () => {
      const { data } = await getTask({ client: apiClient, path: { workspace_id: workspaceId, task_id: param ?? '' }, throwOnError: true })
      const record = required(data, 'Task response was empty.')
      queryClient.setQueryData(queryKeys.tasks.detail(workspaceId, record.id), record)
      return record.id
    },
  })
  if (byId) return { taskId: param?.toLowerCase(), error: null }
  return { taskId: alias.data, error: alias.data ? null : alias.error }
}

/**
 * The workspace of a task URL that the active workspace does not have: task URLs do not name their workspace, so a
 * link opened while another workspace is active finds the task in the user's other workspaces (first match, in the
 * switcher's order). `null` when no other workspace has it. The found task is cached, so it opens without a request.
 */
export function useTaskWorkspace(workspaceId: string, workspaceIds: string[], param: string | undefined, enabled: boolean) {
  const queryClient = useQueryClient()
  const others = workspaceIds.filter((id) => id !== workspaceId)
  return useQuery({
    queryKey: ['task-workspace', normalizeTaskParam(param ?? ''), others] as const,
    enabled: enabled && Boolean(param) && others.length > 0,
    staleTime: Infinity,
    retry: false,
    queryFn: async () => {
      const records = await Promise.all(others.map(async (id) => {
        const { data } = await getTask({ client: apiClient, path: { workspace_id: id, task_id: param ?? '' } })
        return data ? { workspaceId: id, record: data } : null
      }))
      const found = records.find((item) => item !== null)
      if (!found) return null
      queryClient.setQueryData(queryKeys.tasks.detail(found.workspaceId, found.record.id), found.record)
      primeTaskAlias(queryClient, found.workspaceId, param ?? '', found.record.id)
      return found.workspaceId
    },
  })
}

/** The detail task `queryOptions`, same cache as `useTask` — used to load a task by id without mounting the detail view. */
export function taskRecordQuery(workspaceId: string, taskId: string) {
  return taskDetailQueries(workspaceId, taskId).task
}

/** Direct sub-issues of a task, oldest first (the detail's Sub-issues section; each nested level asks for its own). */
export function useSubIssues(workspaceId: string, parentId: string | undefined) {
  return useQuery(taskDetailQueries(workspaceId, parentId).subIssues)
}

/** The sub-issues `queryOptions` of one parent: the composer appends a created sub-issue to it at once. */
export function subIssuesQuery(workspaceId: string, parentId: string) {
  return taskDetailQueries(workspaceId, parentId).subIssues
}

export function useTaskGithubLinks(workspaceId: string, taskId: string | undefined) {
  return useQuery(taskDetailQueries(workspaceId, taskId).githubLinks)
}

export function useTaskComments(workspaceId: string, taskId: string | undefined) {
  return useQuery(taskDetailQueries(workspaceId, taskId).comments)
}

export function useTaskActivity(workspaceId: string, taskId: string | undefined) {
  return useQuery(taskDetailQueries(workspaceId, taskId).activity)
}

export function useTaskAttachments(workspaceId: string, taskId: string | undefined) {
  return useQuery(taskDetailQueries(workspaceId, taskId).attachments)
}

export function useCommentAttachments(workspaceId: string, taskId: string | undefined, comments: CommentRecord[]) {
  const results = useQueries({
    queries: taskId ? comments.map((comment) => commentAttachmentsQuery(workspaceId, taskId, comment.id)) : [],
  })
  return {
    data: results.flatMap((result) => result.data ?? []),
    isPending: results.some((result) => result.isPending),
    // A failed refetch of attachments that are already here is not an error for the page.
    isError: results.some(loadFailed),
  }
}

export function useTaskTrash(workspaceId: string) {
  return useQuery({
    queryKey: queryKeys.taskTrash(workspaceId),
    queryFn: async () => {
      const page = await fetchAllPages(async (cursor) => {
        const { data } = await listTaskTrash({ client: apiClient, path: { workspace_id: workspaceId }, query: { limit: 100, cursor }, throwOnError: true })
        return required(data, 'Task trash response was empty.')
      })
      return page.items
    },
  })
}

/** A task the trash shows (trashed, or in a trashed project), for its read-only preview. */
export function useTrashedTask(workspaceId: string, taskId: string) {
  return useQuery({
    queryKey: [...queryKeys.taskTrash(workspaceId), 'preview', taskId],
    queryFn: async () => {
      const { data } = await getTrashedTask({ client: apiClient, path: { workspace_id: workspaceId, task_id: taskId }, throwOnError: true })
      return required(data, 'Trashed task response was empty.')
    },
    retry: false,
  })
}

/** Deletes a trashed task forever with the sub-issues trashed with it. */
export function usePurgeTask(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (taskId: string) => {
      await purgeTask({ client: apiClient, path: { workspace_id: workspaceId, task_id: taskId }, throwOnError: true })
    },
    onSettled: () => void queryClient.invalidateQueries({ queryKey: queryKeys.taskTrash(workspaceId) }),
  })
}

async function promptForConflict(error: Error, refresh: () => void) {
  if (isTaskVersionConflict(error) && await confirmAction({ title: 'Refresh task?', description: 'This task changed on the server. Refresh it now?', confirmLabel: 'Refresh' })) refresh()
}

/** Cache patch for an optimistic update. `duplicate_of_id` is not a task field; the server response reconciles it. */
/** Fields where `null` clears the value, so the optimistic patch must apply it. */
const CLEARABLE_FIELDS = new Set(['due_at', 'due_start_at', 'source_url', 'parent_task_id', 'recurrence', 'milestone_id', 'cycle_id', 'estimate'])

export function optimisticTaskPatch(body: Omit<TaskUpdateBody, 'expected_version'>): Partial<TaskRecord> {
  // A project move waits for the server: it maps the status and assigns the new number (and so the identifier).
  const { duplicate_of_id: _duplicateOf, project_id: _project, ...fields } = body
  return Object.fromEntries(Object.entries(fields).filter(([key, value]) => value != null || CLEARABLE_FIELDS.has(key))) as Partial<TaskRecord>
}

export function useCreateTask(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (body: CreateTaskBody) => {
      const { data } = await createTask({ client: apiClient, path: { workspace_id: workspaceId }, body, throwOnError: true })
      return required(data, 'Create task response was empty.')
    },
    onSuccess: (record) => {
      queryClient.setQueryData(queryKeys.tasks.detail(workspaceId, record.id), record)
      // a sub-issue created in a closed status can close its parent
      announceAutoClosed(queryClient, workspaceId, [record], record)
      void queryClient.invalidateQueries({ queryKey: queryKeys.tasks.all(workspaceId) })
    },
  })
}

export function useUpdateTask(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation<TaskRecord, Error, { taskId: string; body: TaskUpdateBody }, WorkspaceTaskSnapshot>({
    mutationFn: async ({ taskId, body }) => {
      const { data } = await updateTask({ client: apiClient, path: { workspace_id: workspaceId, task_id: taskId }, body, throwOnError: true })
      return required(data, 'Update task response was empty.')
    },
    onMutate: async ({ taskId, body }) => {
      await queryClient.cancelQueries({ queryKey: queryKeys.tasks.all(workspaceId) })
      const { expected_version: _version, ...patch } = body
      return patchWorkspaceTask(queryClient, workspaceId, taskId, optimisticTaskPatch(patch))
    },
    onError: (error, _input, snapshot) => {
      if (snapshot) restoreWorkspaceTasks(queryClient, snapshot)
      return promptForConflict(error, () => void queryClient.invalidateQueries({ queryKey: queryKeys.tasks.all(workspaceId) }))
    },
    onSuccess: (record, _input, snapshot) => {
      reconcileWorkspaceTask(queryClient, workspaceId, record)
      // the pre-patch record too: a drag to root level clears parent_task_id, and a closed old parent is still a parent
      announceAutoClosed(queryClient, workspaceId, [record, ...snapshotTasks(snapshot, [record.id])], record)
    },
    onSettled: () => void queryClient.invalidateQueries({ queryKey: queryKeys.tasks.all(workspaceId) }),
  })
}

function snapshotBulk(queryClient: ReturnType<typeof useQueryClient>, workspaceId: string, updates: BulkItem[]): WorkspaceTaskSnapshot {
  const [first, ...rest] = updates
  if (!first) return { entries: [] }
  const { expected_version: _version, id, ...patch } = first
  const snapshot = patchWorkspaceTask(queryClient, workspaceId, id, optimisticTaskPatch(patch))
  for (const update of rest) {
    const { expected_version: _otherVersion, id: taskId, ...otherPatch } = update
    patchWorkspaceTask(queryClient, workspaceId, taskId, optimisticTaskPatch(otherPatch))
  }
  return snapshot
}

export function useBulkTasks(workspaceId: string) {
  const queryClient = useQueryClient()
  const mutation = useMutation<PageTaskRecord, Error, BulkItem[], WorkspaceTaskSnapshot>({
    mutationFn: async (updates) => {
      if (updates.length > MAX_BULK_TASK_UPDATES) throw new BulkTaskLimitError(updates.length)
      const { data } = await bulkTasks({ client: apiClient, path: { workspace_id: workspaceId }, body: { updates }, throwOnError: true })
      return required(data, 'Bulk task response was empty.')
    },
    onMutate: async (updates) => {
      if (updates.length > MAX_BULK_TASK_UPDATES) return { entries: [] }
      await queryClient.cancelQueries({ queryKey: queryKeys.tasks.all(workspaceId) })
      return snapshotBulk(queryClient, workspaceId, updates)
    },
    onError: (error, _input, snapshot) => {
      if (snapshot) restoreWorkspaceTasks(queryClient, snapshot)
      return promptForConflict(error, () => void queryClient.invalidateQueries({ queryKey: queryKeys.tasks.all(workspaceId) }))
    },
    onSuccess: (page, _updates, snapshot) => {
      page.items.forEach((record) => reconcileWorkspaceTask(queryClient, workspaceId, record))
      announceAutoClosed(queryClient, workspaceId, [...page.items, ...snapshotTasks(snapshot, page.items.map((record) => record.id))], page)
    },
    onSettled: () => void queryClient.invalidateQueries({ queryKey: queryKeys.tasks.all(workspaceId) }),
  })
  return {
    ...mutation,
    retry: () => {
      if (mutation.variables && !(mutation.error instanceof BulkTaskLimitError)) mutation.mutate(mutation.variables)
    },
  }
}

export function useReorderTasks(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation<PageTaskRecord, Error, ReorderItem[], WorkspaceTaskSnapshot>({
    mutationFn: async (items) => {
      const { data } = await reorderTasks({ client: apiClient, path: { workspace_id: workspaceId }, body: { items }, throwOnError: true })
      return required(data, 'Reorder response was empty.')
    },
    onMutate: async (items) => {
      await queryClient.cancelQueries({ queryKey: queryKeys.tasks.all(workspaceId) })
      return snapshotBulk(queryClient, workspaceId, items.map((item) => ({ ...item })))
    },
    onError: (error, _input, snapshot) => {
      if (snapshot) restoreWorkspaceTasks(queryClient, snapshot)
      return promptForConflict(error, () => void queryClient.invalidateQueries({ queryKey: queryKeys.tasks.all(workspaceId) }))
    },
    onSuccess: (page) => page.items.forEach((record) => reconcileWorkspaceTask(queryClient, workspaceId, record)),
    onSettled: () => void queryClient.invalidateQueries({ queryKey: queryKeys.tasks.all(workspaceId) }),
  })
}

export type VersionedTask = { id: string; version: number }
export type TaskRelationInput = NonNullable<CreateTaskRelationData['body']>

/** Bulk items that mark (`duplicateOfId`) or unmark (`null`) every task in one atomic call. */
export function markDuplicateUpdates(tasks: ReadonlyArray<VersionedTask>, duplicateOfId: string | null): BulkItem[] {
  return tasks.map((task) => ({ id: task.id, expected_version: task.version, duplicate_of_id: duplicateOfId }))
}

export async function setTaskDuplicateOf(
  client: ApiClient,
  workspaceId: string,
  task: VersionedTask,
  duplicateOfId: string | null,
): Promise<TaskRecord> {
  const { data } = await updateTask({
    client,
    path: { workspace_id: workspaceId, task_id: task.id },
    body: { expected_version: task.version, duplicate_of_id: duplicateOfId },
    throwOnError: true,
  })
  return required(data, 'Update task response was empty.')
}

export async function bulkSetTaskDuplicateOf(
  client: ApiClient,
  workspaceId: string,
  tasks: ReadonlyArray<VersionedTask>,
  duplicateOfId: string | null,
): Promise<PageTaskRecord> {
  return bulkTaskDuplicateUpdates(client, workspaceId, markDuplicateUpdates(tasks, duplicateOfId))
}

/** One atomic bulk call where every item carries its own `duplicate_of_id` (Undo restores per-task targets). */
export async function bulkTaskDuplicateUpdates(client: ApiClient, workspaceId: string, updates: BulkItem[]): Promise<PageTaskRecord> {
  if (updates.length > MAX_BULK_TASK_UPDATES) throw new BulkTaskLimitError(updates.length)
  const { data } = await bulkTasks({ client, path: { workspace_id: workspaceId }, body: { updates }, throwOnError: true })
  return required(data, 'Bulk task response was empty.')
}

export function useTaskRelations(workspaceId: string, taskId: string | undefined) {
  return useQuery(taskDetailQueries(workspaceId, taskId).relations)
}

export function useAddTaskRelation(workspaceId: string, taskId: string) {
  const queryClient = useQueryClient()
  return useMutation<TaskRelationRecord, Error, TaskRelationInput>({
    mutationFn: async (body) => {
      const { data } = await createTaskRelation({ client: apiClient, path: { workspace_id: workspaceId, task_id: taskId }, body, throwOnError: true })
      return required(data, 'Create relation response was empty.')
    },
    // both tasks' relations and `blocked` flags change: refresh every task query of the workspace
    onSettled: () => void queryClient.invalidateQueries({ queryKey: queryKeys.tasks.all(workspaceId) }),
  })
}

export function useRemoveTaskRelation(workspaceId: string, taskId: string) {
  const queryClient = useQueryClient()
  return useMutation<void, Error, string>({
    mutationFn: async (relationId) => {
      await deleteTaskRelation({ client: apiClient, path: { workspace_id: workspaceId, task_id: taskId, relation_id: relationId }, throwOnError: true })
    },
    onSettled: () => void queryClient.invalidateQueries({ queryKey: queryKeys.tasks.all(workspaceId) }),
  })
}

export function useDeleteTask(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({ taskId, version }: { taskId: string; version: number }) => {
      await deleteTask({ client: apiClient, path: { workspace_id: workspaceId, task_id: taskId }, query: { expected_version: version }, throwOnError: true })
      return taskId
    },
    onSuccess: (taskId) => {
      queryClient.removeQueries({ queryKey: queryKeys.tasks.detail(workspaceId, taskId) })
      void queryClient.invalidateQueries({ queryKey: queryKeys.tasks.all(workspaceId) })
      void queryClient.invalidateQueries({ queryKey: queryKeys.taskTrash(workspaceId) })
    },
  })
}

export function useRestoreTask(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({ taskId, version }: { taskId: string; version: number }) => {
      const { data } = await restoreTask({ client: apiClient, path: { workspace_id: workspaceId, task_id: taskId }, body: { expected_version: version }, throwOnError: true })
      return required(data, 'Restore task response was empty.')
    },
    onError: (error) => promptForConflict(error, () => void queryClient.invalidateQueries({ queryKey: queryKeys.taskTrash(workspaceId) })),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.tasks.all(workspaceId) })
      void queryClient.invalidateQueries({ queryKey: queryKeys.taskTrash(workspaceId) })
    },
  })
}

/** Deletes forever every trashed task and every trashed project with its tasks. */
export function useEmptyTaskTrash(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async () => {
      const { data } = await emptyTaskTrash({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })
      return required(data, 'Empty trash response was empty.')
    },
    onSettled: () => void queryClient.invalidateQueries({ queryKey: queryKeys.workspace(workspaceId) }),
  })
}

/** Sends a comment (or a reply with `parentId`); files are already in it as inline attachments. */
/**
 * Sends a comment. With `timeTracking` (the project shows the time tracking field), a `/spend 1h 30m` line in it also
 * logs the caller's time, in the same write, with the comment as the note; a comment of only that line logs the time
 * without a comment (null). Without it, the line is text like any other.
 */
export function useCreateTaskComment(workspaceId: string, taskId: string, timeTracking: boolean) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({ bodyJson, parentId }: { bodyJson: unknown[]; parentId?: string }) => {
      let taken: ReturnType<typeof takeSpend>
      try {
        taken = timeTracking ? takeSpend(bodyJson) : { blocks: bodyJson, spend: null }
      } catch (failure) {
        toast.error((failure as Error).message)
        throw failure
      }
      const { blocks, spend } = taken
      // the local day, as the Log time dialog sends: the server's default is the profile's timezone
      const time = spend ? { minutes: spend.minutes, worked_on: spend.workedOn ?? todayLocalDate() } : undefined
      if (time && isEmptyRichText(blocks)) {
        await postTimeEntry(workspaceId, taskId, time)
        return null
      }
      const response = await createComment({
        client: apiClient,
        path: { workspace_id: workspaceId, task_id: taskId },
        body: { body_json: blocks as Array<Record<string, unknown>>, parent_id: parentId, time },
        throwOnError: true,
      })
      return required(response.data, 'Create comment response was empty.')
    },
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.comments(workspaceId, taskId) })
      invalidateTimeEntries(queryClient, workspaceId)
    },
  })
}

export function useUpdateTaskComment(workspaceId: string, taskId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({ commentId, bodyJson, version }: { commentId: string; bodyJson: unknown[]; version: number }) => {
      const { data } = await updateComment({ client: apiClient, path: { workspace_id: workspaceId, task_id: taskId, comment_id: commentId }, body: { body_json: bodyJson as Array<Record<string, unknown>>, expected_version: version }, throwOnError: true })
      return required(data, 'Update comment response was empty.')
    },
    onSuccess: () => void queryClient.invalidateQueries({ queryKey: queryKeys.comments(workspaceId, taskId) }),
  })
}

export function useDeleteTaskComment(workspaceId: string, taskId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({ commentId, version }: { commentId: string; version: number }) => {
      await deleteComment({ client: apiClient, path: { workspace_id: workspaceId, task_id: taskId, comment_id: commentId }, query: { expected_version: version }, throwOnError: true })
    },
    onSuccess: () => void queryClient.invalidateQueries({ queryKey: queryKeys.comments(workspaceId, taskId) }),
  })
}

export function useDeleteTaskAttachment(workspaceId: string, taskId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (attachmentId: string) => {
      await deleteTaskAttachment({ client: apiClient, path: { workspace_id: workspaceId, task_id: taskId, attachment_id: attachmentId }, throwOnError: true })
    },
    onSuccess: () => void queryClient.invalidateQueries({ queryKey: queryKeys.attachments(workspaceId, taskId) }),
  })
}
