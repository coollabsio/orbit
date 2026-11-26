import { expect, test } from 'bun:test'
import type { NotificationRecord } from '@orbit/api/generated/types.gen'
import { isMention, notificationCopy, notificationLine, notificationTarget } from './api'

const base: NotificationRecord = {
  id: 'n1',
  workspace_id: 'w1',
  recipient_user_id: 'u1',
  actor_user_id: 'u2',
  kind: 'chat_mentioned',
  created_at: '2026-10-02T08:00:00Z',
}

test('a chat mention opens the conversation at the message', () => {
  const notification = { ...base, chat_conversation_id: 'c1', chat_message_id: 'm 1' }
  expect(notificationTarget(notification)).toBe('/chat/c1?m=m%201')
  expect(isMention(notification)).toBe(true)
  // Without its conversation there is nowhere to go.
  expect(notificationTarget(base)).toBeNull()
})

test('a description mention is a mention that opens the task', () => {
  const notification = { kind: 'description_mentioned', task_id: 'task-1' } as NotificationRecord
  expect(isMention(notification)).toBe(true)
  expect(notificationTarget(notification)).toBe('/tasks/task-1')
  expect(notificationCopy(notification).body).toBe('Someone mentioned you in a task description.')
})

test('an import notice opens its import and names how it ended', () => {
  const done = { kind: 'import_finished', import_source: 'linear', import_id: 'imp-1', import_status: 'completed' } as NotificationRecord
  expect(notificationTarget(done)).toBe('/tasks-import/linear/imp-1')
  expect(notificationCopy(done)).toEqual({ title: 'Linear import complete', body: 'Open the import to see what was imported.' })
  const failed = { ...done, import_source: 'notion', import_status: 'failed' } as NotificationRecord
  expect(notificationTarget(failed)).toBe('/docs/import/imp-1')
  expect(notificationCopy(failed).title).toBe('Notion import failed')
  expect(notificationTarget({ ...done, import_source: 'asana' })).toBe('/tasks-import/imp-1')
  expect(isMention(done)).toBe(false)
})

test('GitHub notices open the pull request and say who did what', () => {
  const github = { kind: 'github_review', github_repository: 'acme/repo', github_pull_number: 12, github_actor_login: 'octo', github_review_state: 'approved' } as NotificationRecord
  expect(notificationTarget(github)).toBe('/tasks/pulls/acme/repo/12')
  expect(notificationCopy(github)).toEqual({ title: 'octo approved your pull request', body: 'acme/repo#12' })
  expect(notificationCopy({ ...github, github_review_state: 'changes_requested' }).title).toBe('octo requested changes')
  expect(notificationCopy({ ...github, github_review_state: 'commented' }).title).toBe('octo commented on your pull request')
  expect(notificationCopy({ ...github, kind: 'github_review_requested', github_review_state: null }).title).toBe('octo asked for your review')
  expect(notificationCopy({ ...github, kind: 'github_merged', github_review_state: null }).title).toBe('octo merged your pull request')
  expect(isMention(github)).toBe(false)
})

test('the second line names the Orbit actor, except for imports and GitHub notices (their title names the GitHub account)', () => {
  const task = { ...base, kind: 'task_assigned' } as NotificationRecord
  expect(notificationLine(task, 'Body', 'Ada')).toBe('Ada · Body')
  expect(notificationLine({ ...task, kind: 'github_review' }, 'acme/repo#12', 'Bob')).toBe('acme/repo#12')
  expect(notificationLine({ ...task, kind: 'import_finished', import_id: 'i1' }, 'Done', 'Ada')).toBe('Done')
  expect(notificationLine(task, 'Body', undefined)).toBe('Body')
})

test('a chat report opens the reports page and names the reporter', () => {
  const report = { ...base, kind: 'chat_reported', chat_report_id: 'r1' } satisfies NotificationRecord
  expect(notificationTarget(report)).toBe('/settings/reports')
  expect(notificationCopy(report, undefined, 'Ada')).toEqual({ title: 'Ada reported a chat message', body: 'Open the reports to see the message.' })
  expect(isMention(report)).toBe(false)
})

test('drive_shared notification copy and target', () => {
  const item = { ...base, kind: 'drive_shared', drive_item_id: 'i1', drive_id: null, drive_item_name: 'launch.mp4', drive_item_kind: 'file' } as NotificationRecord
  expect(notificationCopy(item, undefined, 'Ada').title).toBe('Ada shared “launch.mp4” with you')
  // The name is not loaded (or the item is gone): the notice still reads well.
  expect(notificationCopy({ ...item, drive_item_name: null }, undefined, 'Ada').title).toBe('Ada shared an item with you')
  expect(notificationTarget(item)).toBe('/drive/file/i1')
  expect(notificationTarget({ ...item, drive_item_kind: 'folder' })).toBe('/drive/folder/i1')

  const drive = { ...base, kind: 'drive_shared', drive_item_id: null, drive_id: 'd1', drive_name: 'Design' } as NotificationRecord
  expect(notificationCopy(drive, undefined, 'Ada')).toEqual({ title: 'Ada added you to a shared drive', body: 'Design' })
  expect(notificationTarget(drive)).toBe('/drive/d1')
  expect(isMention(drive)).toBe(false)
})
