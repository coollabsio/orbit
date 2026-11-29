import { expect, test } from 'bun:test'
import type { DriveAccessList } from '@orbit/api/generated/types.gen'

import { accessGroups, chatFileSource, driveDisplayName, drivePeople, inlineFileSource, heldProjectIds, mailPartSource, memberRoleOptions, saveBody, saveErrorMessage, saveTargets, shareRoleOptions, taskAttachmentSource } from './shareLib'
import { ApiProblem } from '@orbit/api/problem'

test('an editor cannot pick manager-only roles', () => {
  expect(shareRoleOptions('editor')).toEqual(['viewer', 'commenter', 'editor'])
  expect(shareRoleOptions('manager')).not.toContain('manager')
  expect(shareRoleOptions('commenter')).toEqual([])
  expect(shareRoleOptions('viewer')).toEqual([])
  expect(memberRoleOptions('manager')).toContain('manager')
  expect(memberRoleOptions('editor')).toEqual([])
})

test('access groups: direct, from folder, drive members, project', () => {
  const access = {
    shares: [{ user_id: 'a', role: 'viewer' }],
    inherited: [
      { user_id: 'b', role: 'editor', from_item_id: 'f1' },
      { user_id: 'c', role: 'viewer', from_item_id: 'f1' },
    ],
    drive_members: [{ user_id: 'd', role: 'manager' }],
    project: { id: 'p', name: 'Orbit' },
  } as unknown as DriveAccessList
  const groups = accessGroups(access, () => 'Docs')
  expect(groups.map((group) => group.key)).toEqual(['direct', 'folder:f1', 'drive', 'project'])
  expect(groups[0]?.direct).toBe(true)
  expect(groups[1]).toMatchObject({ label: 'From folder “Docs”', direct: false })
  expect(groups[1]?.rows).toHaveLength(2)
  expect(groups[3]?.label).toBe('Project “Orbit”')
  const empty = accessGroups({ shares: [], inherited: [], drive_members: [], project: null } as unknown as DriveAccessList, () => '')
  expect(empty).toEqual([])
})

test('people to add are non-guests, not you, not already added', () => {
  const members = [
    { user_id: 'me', display_name: 'Me', role: 'owner' },
    { user_id: 'g', display_name: 'Guest', role: 'guest' },
    { user_id: 's', display_name: 'Suspended', role: 'member', suspended_at: '2026-01-01' },
    { user_id: 'z', display_name: 'Zed', role: 'member' },
    { user_id: 'a', display_name: 'Ann', role: 'admin' },
    { user_id: 'x', display_name: 'Added', role: 'member' },
  ]
  expect(drivePeople(members, 'me', ['x']).map((person) => person.id)).toEqual(['a', 'z'])
  expect(drivePeople(members, null).map((person) => person.id)).toContain('me')
})

test('a project held by another drive is not offered', () => {
  const drives = [{ id: '1', project_id: 'p1' }, { id: '2', project_id: 'p2' }, { id: '3', project_id: null }]
  expect([...heldProjectIds(drives, '1')]).toEqual(['p2'])
})

test('save targets: My Drive and shared drives the user edits', () => {
  const drives = [
    { kind: 'personal', role: 'owner', name: null },
    { kind: 'shared', role: 'viewer', name: 'V' },
    { kind: 'shared', role: 'editor', name: 'E' },
    { kind: 'shared', role: 'manager', name: null },
  ]
  expect(saveTargets(drives).map(driveDisplayName)).toEqual(['My Drive', 'E', 'Shared drive'])
})

test('the save body carries the source kind and ids', () => {
  expect(saveBody('d', null, taskAttachmentSource('t'))).toEqual({ drive_id: 'd', parent_id: null, source: { kind: 'task_attachment', id: 't' } })
  expect(saveBody('d', 'f', chatFileSource('c')).source).toEqual({ kind: 'chat_file', id: 'c' })
  expect(saveBody('d', 'f', mailPartSource('m', 'p')).source).toEqual({ kind: 'mail_part', id: 'm', part_id: 'p' })
})

const problem = (status: number, code: string, detail = '') => new ApiProblem({ status, code, detail } as ConstructorParameters<typeof ApiProblem>[0])

test('save errors map to short messages', () => {
  expect(saveErrorMessage(problem(413, 'storage_quota_exceeded'))).toBe('Not enough storage')
  expect(saveErrorMessage(problem(413, 'drive_file_too_large'))).toContain('larger than the Drive limit')
  expect(saveErrorMessage(problem(403, 'forbidden'))).toBe("You can't save this file")
  expect(saveErrorMessage(problem(404, 'not_found'))).toBe("You can't save this file")
  expect(saveErrorMessage(new Error('x'))).toBe('The file was not saved.')
})

test('inlineFileSource: a file in task text is saved from its attachment', () => {
  const id = (digit: string) => [8, 4, 4, 4, 12].map((length) => digit.repeat(length)).join('-')
  const task = `/api/v1/workspaces/${id('1')}/tasks/${id('2')}`
  expect(inlineFileSource(`${task}/attachments/${id('3')}/download`)).toEqual({ kind: 'task_attachment', id: id('3') })
  expect(inlineFileSource(`${task}/comments/${id('4')}/attachments/${id('3')}/download`)).toEqual({ kind: 'task_attachment', id: id('3') })
  expect(inlineFileSource('https://example.com/a.png')).toBeUndefined()
})
