import { expect, test } from 'bun:test'

import { pushRoute, pushUrl, pushUserId } from './push-route'

test('maps the paths the server sends to app routes', () => {
  expect(pushRoute('/chat/c1')).toBe('/chat/c1')
  expect(pushRoute('/chat/c1?thread=m9')).toBe('/chat/thread/m9')
  expect(pushRoute('/chat/c1/thread/m9')).toBe('/chat/thread/m9')
  expect(pushRoute('/chat/unreads')).toBe('/chat/unreads')
  expect(pushRoute('/activity')).toBe('/activity')
  expect(pushRoute('/inbox')).toBe('/activity')
  expect(pushRoute('/profile/notifications')).toBe('/settings/notifications')
  expect(pushRoute('/settings/notifications')).toBe('/settings/notifications')
})

test('maps tasks, views and docs', () => {
  expect(pushRoute('/tasks/t1')).toBe('/tasks/t1')
  expect(pushRoute('/tasks/projects/p1/settings')).toBe('/tasks')
  expect(pushRoute('/views/v1/t1')).toBe('/tasks/t1')
  expect(pushRoute('/views/v1')).toBe('/tasks/view/v1')
  expect(pushRoute('/views')).toBe('/tasks/views')
  expect(pushRoute('/docs/p1')).toBe('/docs/p1')
  expect(pushRoute('/docs/trash')).toBe('/docs/trash')
  expect(pushRoute('/docs')).toBe('/docs')
})

test('accepts a full URL, the root, and refuses what the app has no screen for', () => {
  expect(pushRoute('https://app.orbit.so/chat/c1#x')).toBe('/chat/c1')
  expect(pushRoute('/')).toBe('/')
  expect(pushRoute('/admin/users')).toBeNull()
})

test('reads the url from the iOS remote payload, then from data', () => {
  const remote = { content: { data: null }, trigger: { type: 'push', payload: { aps: {}, url: '/chat/c1' } } }
  expect(pushUrl(remote)).toBe('/chat/c1')
  expect(pushUrl({ content: { data: { url: '/activity' } }, trigger: null })).toBe('/activity')
  // Android: the FCM `data` of the message
  expect(pushUrl({ content: { data: { url: '/chat/c1?thread=m9' } }, trigger: { type: 'push', remoteMessage: { data: { url: '/chat/c1?thread=m9' } } } })).toBe('/chat/c1?thread=m9')
  expect(pushUrl({ content: { data: {} }, trigger: { type: 'push', payload: { aps: {} } } })).toBeNull()
})

test('reads the user a notification is for', () => {
  expect(pushUserId({ content: { data: null }, trigger: { type: 'push', payload: { url: '/chat/c1', user_id: 'u1' } } })).toBe('u1')
  expect(pushUserId({ content: { data: { url: '/activity', user_id: 'u2' } }, trigger: null })).toBe('u2')
  expect(pushUserId({ content: { data: { url: '/activity' } }, trigger: null })).toBeNull()
})

test('pull request paths open the pull request screens', () => {
  expect(pushRoute('https://orbit.test/tasks/pulls/acme/repo/12')).toBe('/pulls/acme/repo/12')
  expect(pushRoute('/tasks/pulls/acme/repo/12?comment=5')).toBe('/pulls/acme/repo/12?comment=5')
  expect(pushRoute('/tasks/pulls/my%20org/repo/12')).toBe('/pulls/my%20org/repo/12')
  expect(pushRoute('/tasks/projects/p1/pulls')).toBe('/tasks/project/p1/pulls')
  expect(pushRoute('/tasks/projects/p1/settings')).toBe('/tasks')
  expect(pushRoute('/tasks/pulls/acme')).toBe('/tasks')
})

test('maps mail threads and folders', () => {
  expect(pushRoute('/mail')).toBe('/mail')
  expect(pushRoute('https://orbit.test/mail/t/th1')).toBe('/mail/th1')
  expect(pushRoute('/mail/m1/inbox/t/th2')).toBe('/mail/th2')
  expect(pushRoute('/mail/search/t/th3?q=from%3Aana')).toBe('/mail/th3')
  expect(pushRoute('/mail/archive')).toBe('/mail?tab=archive')
})

test('an automation notice opens its run in the assistant, or the assistant settings', () => {
  expect(pushRoute('/activity?assistant=conv-1')).toBe('/assistant?conversation=conv-1')
  expect(pushRoute('/activity?x=1&assistant=conv%2F2')).toBe('/assistant?conversation=conv%2F2')
  expect(pushRoute('/profile/assistant')).toBe('/settings/assistant')
})
