import { describe, expect, test } from 'bun:test'
import { SCOPES, nextScope, scopeHint, takeScope, targetHint, targetQuery } from './searchScopes'

describe('takeScope', () => {
  test('a keyword with a colon picks its tab', () => {
    expect(takeScope('mail: login', SCOPES)).toEqual({ scope: 'mail', rest: 'login' })
    expect(takeScope('M:', SCOPES)).toEqual({ scope: 'mail', rest: '' })
    expect(takeScope('tasks:ENG-12', SCOPES)).toEqual({ scope: 'tasks', rest: 'ENG-12' })
  })

  test('other words and unavailable tabs stay text', () => {
    expect(takeScope('login', SCOPES)).toBeNull()
    expect(takeScope('from:sam', SCOPES)).toBeNull()
    expect(takeScope('https://example.com', SCOPES)).toBeNull()
    expect(takeScope('mail: x', ['tasks', 'docs'])).toBeNull()
  })
})

describe('scopeHint', () => {
  test('the start of one tab name offers that tab', () => {
    expect(scopeHint('ma', SCOPES)).toBe('mail')
    expect(scopeHint('Mail', SCOPES)).toBe('mail')
    expect(scopeHint('peo', SCOPES)).toBe('people')
  })

  test('nothing for one letter, several words, or no tab', () => {
    expect(scopeHint('m', SCOPES)).toBeNull()
    expect(scopeHint('mail plan', SCOPES)).toBeNull()
    expect(scopeHint('login', SCOPES)).toBeNull()
    expect(scopeHint('ma', ['tasks'])).toBeNull()
  })
})

describe('nextScope', () => {
  test('goes round the tabs through All', () => {
    expect(nextScope(null, SCOPES)).toBe('tasks')
    expect(nextScope('people', SCOPES)).toBeNull()
    expect(nextScope(null, SCOPES, true)).toBe('people')
    expect(nextScope('tasks', SCOPES, true)).toBeNull()
  })
})

test('targetHint names one channel after # and one project by key or name', () => {
  const channels = [{ name: 'general' }, { name: 'design' }, { name: 'dev-ops' }, { name: 'Release notes' }]
  const projects = [{ key: 'ENG', name: 'Engineering' }, { key: 'OPS', name: 'Operations' }, { key: 'ENGX', name: 'Experiments' }]
  const all = ['tasks', 'docs', 'chat', 'mail', 'people'] as const
  expect(targetHint('#gen', all, channels, projects)).toEqual({ scope: 'chat', token: 'in:#general', label: '#general' })
  expect(targetHint('#de', all, channels, projects)).toBeNull()
  expect(targetHint('#rel', all, channels, projects)).toEqual({ scope: 'chat', token: 'in:"#Release notes"', label: '#Release notes' })
  expect(targetHint('#gen', ['tasks'], channels, projects)).toBeNull()
  expect(targetHint('eng', all, channels, projects)).toEqual({ scope: 'tasks', token: 'in:ENG', label: 'Engineering' })
  expect(targetHint('oper', all, channels, projects)).toEqual({ scope: 'tasks', token: 'in:OPS', label: 'Operations' })
  expect(targetHint('e', all, channels, projects)).toBeNull()
  expect(targetHint('eng login', all, channels, projects)).toBeNull()
  expect(targetHint('eng', ['chat'], channels, projects)).toBeNull()
})

test('targetQuery puts the filter before the typed words', () => {
  expect(targetQuery({ scope: 'chat', token: 'in:#general', label: '#general' }, ' deploy ')).toBe('in:#general deploy')
  expect(targetQuery({ scope: 'chat', token: 'in:#general', label: '#general' }, '')).toBe('in:#general')
  expect(targetQuery(null, ' deploy ')).toBe('deploy')
})
