import { expect, test } from 'bun:test'
import {
  chatEnabled,
  coreSettingsPaths,
  disabledProductPaths,
  disabledProductPathsFor,
  isChatConversationPath,
  isDisabledProductPath,
  mobileDockPaths,
  mobileDockPathsFor,
  primaryProductPath,
  guestHomePath,
  guestMayOpen,
} from './productNavigation'

test('a guest opens only chat and its own account settings', () => {
  expect(guestMayOpen(guestHomePath)).toBeTrue()
  for (const path of ['/chat', '/chat/c1', '/chat/c1/thread/m1', '/chat/unreads', '/profile', '/profile/general', '/profile/appearance', '/profile/notifications', '/admin', '/admin/general']) {
    expect(guestMayOpen(path)).toBeTrue()
  }
  for (const path of ['/', '/tasks', '/tasks/t1', '/docs', '/views', '/activity', '/settings', '/settings/general', '/settings/members', '/chatroom', '/profiles', '/profile/agentic', '/profile/shortcuts', '/profile/storage']) {
    expect(guestMayOpen(path)).toBeFalse()
  }
})

test('tasks are the landing page, and docs and mail are enabled', () => {
  expect(primaryProductPath).toBe('/tasks')
  expect(coreSettingsPaths).toEqual(['/settings', '/settings/members', '/settings/sessions', '/settings/danger-zone', '/tasks-trash'])

  for (const path of ['/tasks', '/tasks/one', '/tasks-trash', '/docs', '/docs/one', '/docs/trash', '/drive', '/drive/shared', '/mail', '/mail/t/thread', '/settings', '/profile', '/activity']) {
    expect(isDisabledProductPath(path)).toBeFalse()
  }
})

test('chat is a product only while it is turned on, and direct messages are not a product of their own', () => {
  expect(disabledProductPathsFor(false)).toEqual(['/chat'])
  expect(mobileDockPathsFor(false)).toEqual(['/', '/tasks', '/docs', '/drive', '/mail', '/settings'])
  expect(disabledProductPathsFor(true)).toEqual([])
  expect(mobileDockPathsFor(true)).toEqual(['/', '/tasks', '/docs', '/drive', '/chat', '/mail', '/settings'])

  // this build follows its own setting
  expect(disabledProductPaths).toEqual(disabledProductPathsFor(chatEnabled))
  expect(mobileDockPaths).toEqual(mobileDockPathsFor(chatEnabled))
  expect(isDisabledProductPath('/chat/general')).toBe(!chatEnabled)
})

test('chat is on in every build', () => {
  expect(chatEnabled).toBeTrue()
})

test('everything below /chat is a full screen on a phone', () => {
  for (const path of ['/chat/c1', '/chat/c1/thread/m1', '/chat/unreads', '/chat/threads']) {
    expect(isChatConversationPath(path)).toBeTrue()
  }
  for (const path of ['/chat', '/chat/', '/chats/c1', '/tasks/chat/c1', '/']) {
    expect(isChatConversationPath(path)).toBeFalse()
  }
})
