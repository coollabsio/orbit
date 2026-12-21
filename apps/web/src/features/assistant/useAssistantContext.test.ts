import { afterEach, expect, test } from 'bun:test'
import { act, renderHook } from '@testing-library/react'
import { openAssistant, resetAssistantPanel, tasksPageEntity, useAssistantPanel, useRememberedPanel } from './useAssistantContext'

afterEach(() => {
  resetAssistantPanel()
  sessionStorage.clear()
})

/** A reload: the page's state is gone, the tab's session storage stays. */
function reload() {
  resetAssistantPanel()
}

test('the open conversation comes back after a reload, in its own workspace only', () => {
  const first = renderHook(() => useRememberedPanel('w1'))
  act(() => openAssistant('c1'))
  first.unmount()
  reload()

  const again = renderHook(() => {
    useRememberedPanel('w1')
    return useAssistantPanel()
  })
  expect(again.result.current).toEqual({ open: true, conversationId: 'c1' })
  again.unmount()
  reload()

  const other = renderHook(() => {
    useRememberedPanel('w2')
    return useAssistantPanel()
  })
  expect(other.result.current).toEqual({ open: false, conversationId: null })
})

test('a link that opened a conversation wins over the remembered one', () => {
  const first = renderHook(() => useRememberedPanel('w1'))
  act(() => openAssistant('c1'))
  first.unmount()
  reload()
  openAssistant('c2')
  const again = renderHook(() => {
    useRememberedPanel('w1')
    return useAssistantPanel()
  })
  expect(again.result.current).toEqual({ open: true, conversationId: 'c2' })
})

test('a task list tells the assistant the saved view or the project it shows', () => {
  expect(tasksPageEntity('v1', null)).toEqual({ type: 'view', id: 'v1' })
  expect(tasksPageEntity(undefined, 'p1')).toEqual({ type: 'project', id: 'p1' })
  expect(tasksPageEntity(undefined, null)).toBeNull()
})
