import { expect, test } from 'bun:test'
import { appDefaults, canSaveEndpoint, previewMapping, samplePaths } from './apps'

test('automatic tasks can skip chat and grouping, review requires both destinations', () => {
  const task = { ...appDefaults, mode: 'automatic', status_id: 'backlog' }
  expect(canSaveEndpoint(task)).toBeTrue()
  expect(canSaveEndpoint({ ...task, mode: 'review' })).toBeFalse()
  expect(canSaveEndpoint({ ...task, mode: 'review', channel_id: 'ops' })).toBeTrue()
  expect(canSaveEndpoint({ ...task, status_id: '' })).toBeFalse()
  expect(canSaveEndpoint({ ...appDefaults, mode: 'notify', channel_id: 'ops' })).toBeTrue()
})

test('custom secrets cannot use request metadata headers', () => {
  const endpoint = { ...appDefaults, auth: 'header', mode: 'notify', channel_id: 'ops' }
  for (const header of ['X-Forwarded-For', 'x-REQUEST-id', 'X-Real-IP', 'Cookie', 'X-Token\n']) {
    expect(canSaveEndpoint({ ...endpoint, header })).toBeFalse()
  }
  expect(canSaveEndpoint({ ...endpoint, header: 'X-Alert-Key' })).toBeTrue()
})

test('captured paths and preview support nested arrays without exposing sample values', () => {
  const endpoint = { ...appDefaults, title_field: '[{{env}}] {{ alerts.0.title }}', sample: 'Fields: alerts.0.title, env' }
  expect(samplePaths(endpoint)).toEqual(['alerts.0.title', 'env'])
  expect(samplePaths({ ...endpoint, sample: 'Waiting for a sample' })).toEqual([])
  expect(previewMapping(endpoint)).toBe('[‹env›] ‹alerts.0.title›')
})
