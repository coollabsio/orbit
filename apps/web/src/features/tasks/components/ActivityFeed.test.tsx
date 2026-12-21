import { expect, mock, test } from 'bun:test'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render } from '@testing-library/react'
import type { ReactNode } from 'react'
import { MemoryRouter } from 'react-router'
import { WorkspaceContext } from '@/features/workspaces/workspaceContext'
import type { Task, TaskViewState, TimeEntry } from '@/features/tasks/api/models'
import { queryKeys } from '@/api/queryKeys'
import { ActivityFeed } from './ActivityFeed'
import { testWorkspace } from '@/test/workspace'
import { NO_MEMBER_ABILITIES } from '@/features/workspaces/models'

const workspace = testWorkspace()

function Wrapper({ children, path = '/tasks/ORB-1' }: { children: ReactNode; path?: string }) {
  return (
    <MemoryRouter initialEntries={[path]}>
      <QueryClientProvider client={new QueryClient()}>
        <WorkspaceContext.Provider value={{ workspace, workspaces: [workspace], selectWorkspace: mock(() => {}) }}>
          {children}
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </MemoryRouter>
  )
}

const task: Task = {
  id: 'task-1', identifier: 'ORB-1', title: 'Activity test', description: '', statusId: 'todo',
  position: 0, priority: 'none', assigneeIds: [], creatorId: 'user-1', projectId: 'project-1',
  labels: [], attachments: [], dueAt: null, createdAt: '', updatedAt: '', comments: [], version: 1,
  activity: Array.from({ length: 7 }, (_, index) => ({
    id: `activity-${index + 1}`,
    actorId: 'user-1',
    text: `Activity ${index + 1}`,
    createdAt: `2026-09-17T10:0${index}:00.000Z`,
  })),
}
const state: TaskViewState = {
  currentUserId: 'user-1',
  users: [{
    id: 'user-1', membershipId: 'membership-1', name: 'Andras', handle: 'andras',
    email: 'andras@example.com', role: 'Owner', color: '#16a34a',
    title: '', roleIds: [], can: NO_MEMBER_ABILITIES, version: 1,
  }],
  statuses: [], labels: [], tasks: [task],
}

test('shows the first and the latest activities, with the hidden ones behind a row between them', () => {
  const view = render(<ActivityFeed task={task} state={state} />, { wrapper: Wrapper })

  expect(view.getByText(/Activity 1/)).toBeTruthy()
  expect(view.queryAllByText(/Activity [23]\b/)).toHaveLength(0)
  expect(view.getByText(/Activity 4/)).toBeTruthy()
  expect(view.getByText(/Activity 7/)).toBeTruthy()

  const toggle = view.getByRole('button', { name: 'Show 2 more' })
  expect(toggle.getAttribute('aria-expanded')).toBe('false')
  fireEvent.click(toggle)

  expect(view.getByText(/Activity 2/)).toBeTruthy()
  // the row sits right after the first activity
  expect(view.getAllByRole('listitem').map((row) => row.textContent?.includes('Show less')).indexOf(true)).toBe(1)
  expect(view.getByRole('button', { name: 'Show less' }).getAttribute('aria-expanded')).toBe('true')
})

test('shows a service account as the activity actor', () => {
  const serviceTask = {
    ...task,
    activity: [{
      id: 'service-activity', actorId: '', actorName: 'Discord', actorServiceAccountId: 'service-1',
      text: 'created task', createdAt: '2026-09-17T10:00:00.000Z',
    }],
  }
  const view = render(<ActivityFeed task={serviceTask} state={{ ...state, tasks: [serviceTask] }} />, { wrapper: Wrapper })

  expect(view.getByText('Discord')).toBeTruthy()
  expect(view.queryByText('Andras')).toBeNull()
})

test('a change made through the assistant names the member and the assistant', () => {
  const viaTask = {
    ...task,
    activity: [{ id: 'via-activity', actorId: 'user-1', actorVia: 'Orbit assistant', text: 'created task', createdAt: '2026-09-17T10:00:00.000Z' }],
  }
  const view = render(<ActivityFeed task={viaTask} state={{ ...state, tasks: [viaTask] }} />, { wrapper: Wrapper })
  expect(view.getByText('Andras')).toBeTruthy()
  expect(view.getByText('via Orbit assistant')).toBeTruthy()
})

test('relation activity links the other task', () => {
  const opened: string[] = []
  const relationTask: Task = {
    ...task,
    activity: [{
      id: 'relation-activity', actorId: 'user-1', text: 'added blocker ORB-77AA',
      related: { taskId: 'task-77aa', identifier: 'ORB-77AA' }, createdAt: '2026-09-17T10:00:00.000Z',
    }],
  }
  const view = render(<ActivityFeed task={relationTask} state={{ ...state, tasks: [relationTask] }} onOpenTask={(id) => opened.push(id)} />, { wrapper: Wrapper })
  expect(view.getByRole('listitem').textContent).toContain('added blocker ORB-77AA')
  fireEvent.click(view.getByRole('button', { name: 'ORB-77AA' }))
  expect(opened).toEqual(['task-77aa'])
})

test('shows logged time between the activities, by when it was logged', () => {
  const client = new QueryClient()
  const entry: TimeEntry = {
    id: 'time-1', workspace_id: workspace.id, task_id: task.id, project_id: 'project-1', user_id: 'user-1',
    minutes: 90, worked_on: '2026-09-10', note: 'Fixed the **parser**', billable: true, created_by: 'user-1', comment_id: null, version: 0,
    created_at: '2026-09-17T10:01:30.000Z', updated_at: '2026-09-17T10:01:30.000Z', can_edit: true,
  }
  client.setQueryData(queryKeys.timeEntries(workspace.id, task.id), { items: [entry], total_minutes: 90, sub_issues_minutes: 0 })
  const twoEvents = { ...task, activity: task.activity.slice(0, 3) }
  const view = render(
    <MemoryRouter>
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={{ workspace, workspaces: [workspace], selectWorkspace: mock(() => {}) }}>
          <ActivityFeed task={twoEvents} state={{ ...state, tasks: [twoEvents] }} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </MemoryRouter>,
  )

  const card = view.container.querySelector('[data-slot="time-entry"]')!
  expect(card.textContent).toContain('Andras logged 1h 30m')
  expect(card.textContent).toContain('Billable')
  expect(card.querySelector('strong')?.textContent).toBe('parser')
  expect(view.getByRole('button', { name: 'Time entry actions' })).toBeTruthy()
  // logged after the second activity, before the third: it splits the run
  const order = [...view.container.querySelectorAll('li, [data-slot="time-entry"]')].map((node) => node.getAttribute('data-slot') === 'time-entry' ? 'time' : node.textContent?.match(/Activity \d/)?.[0])
  expect(order).toEqual(['Activity 1', 'Activity 2', 'time', 'Activity 3'])
})

test('shows time logged with a comment as a badge on that comment, not as its own card', () => {
  const client = new QueryClient()
  const comment = { id: 'comment-1', authorId: 'user-1', body: 'Paired on it', bodyJson: null, canEdit: true, canDelete: true, createdAt: '2026-09-17T10:01:30.000Z', version: 0 }
  const entry: TimeEntry = {
    id: 'time-1', workspace_id: workspace.id, task_id: task.id, project_id: 'project-1', user_id: 'user-1',
    minutes: 45, worked_on: '2026-09-17', note: 'Paired on it', billable: false, created_by: 'user-1', comment_id: 'comment-1', version: 0,
    created_at: '2026-09-17T10:01:30.000Z', updated_at: '2026-09-17T10:01:30.000Z', can_edit: true,
  }
  client.setQueryData(queryKeys.timeEntries(workspace.id, task.id), { items: [entry], total_minutes: 45, sub_issues_minutes: 0 })
  const withComment = { ...task, comments: [comment] }
  const view = render(
    <MemoryRouter>
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={{ workspace, workspaces: [workspace], selectWorkspace: mock(() => {}) }}>
          <ActivityFeed task={withComment} state={{ ...state, tasks: [withComment] }} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </MemoryRouter>,
  )

  expect(view.container.querySelector('[data-slot="time-entry"]')).toBeNull()
  expect(view.container.querySelector('[data-slot="comment-time"]')?.textContent?.trim()).toBe('45m')
})

test('a link to one comment (?comment=, from search) scrolls to it and marks it', () => {
  const comment = (id: string, minute: number) => ({ id, authorId: 'user-1', body: id, bodyJson: null, canEdit: true, canDelete: true, createdAt: `2026-09-17T10:0${minute}:30.000Z`, version: 0 })
  const withComments = { ...task, comments: [comment('comment-1', 1), comment('comment-2', 2)] }
  const scrolled: string[] = []
  const original = HTMLElement.prototype.scrollIntoView
  HTMLElement.prototype.scrollIntoView = function (this: HTMLElement) { scrolled.push(this.dataset.commentId ?? '') }
  try {
    const view = render(<ActivityFeed task={withComments} state={{ ...state, tasks: [withComments] }} />, {
      wrapper: ({ children }) => <Wrapper path="/tasks/ORB-1?comment=comment-2">{children}</Wrapper>,
    })
    expect(scrolled).toEqual(['comment-2'])
    expect([...view.container.querySelectorAll('[data-targeted]')].map((node) => node.getAttribute('data-comment-id'))).toEqual(['comment-2'])
  } finally {
    HTMLElement.prototype.scrollIntoView = original
  }
})
