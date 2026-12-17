import { expect, test } from 'bun:test'
import { modelRequestBody, keepsSavedKey } from './settings'

const saved = { provider: 'openai_compatible', base_url: 'https://llm.example.com/v1', has_key: true }

test('a saved key stays only with the provider and server it was saved for', () => {
  expect(keepsSavedKey(saved, { provider: 'openai_compatible', base_url: ' https://llm.example.com/v1 ' })).toBe(true)
  expect(keepsSavedKey(saved, { provider: 'openai_compatible', base_url: 'https://elsewhere.example.net/v1' })).toBe(false)
  expect(keepsSavedKey(saved, { provider: 'openai', base_url: 'https://llm.example.com/v1' })).toBe(false)
  expect(keepsSavedKey({ ...saved, has_key: false }, { provider: 'openai_compatible', base_url: 'https://llm.example.com/v1' })).toBe(false)
})

test('the request body sends a base URL only for a compatible server, and a key only when one is typed', () => {
  expect(modelRequestBody({ provider: 'anthropic', base_url: 'https://x', model: ' claude ', api_key: '' })).toEqual({ provider: 'anthropic', base_url: '', model: 'claude' })
  expect(modelRequestBody({ provider: 'openai_compatible', base_url: ' https://x/v1 ', model: 'm', api_key: 'k' })).toEqual({ provider: 'openai_compatible', base_url: 'https://x/v1', model: 'm', api_key: 'k' })
})
