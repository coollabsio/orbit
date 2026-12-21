import { expect, test } from 'bun:test'
import { entityHref } from './entity-href'

test('an entity the assistant names opens its screen; a project opens the task list on it', () => {
  expect(entityHref('task', 't 1')).toBe('/tasks/t%201')
  expect(entityHref('doc', 'd1')).toBe('/docs/d1')
  expect(entityHref('mail_thread', 'm1')).toBe('/mail/m1')
  expect(entityHref('project', 'p1')).toBe('/tasks?project=p1')
  expect(entityHref('label', 'l1')).toBeNull()
})
