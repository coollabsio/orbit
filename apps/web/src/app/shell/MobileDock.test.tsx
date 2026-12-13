import { expect, test } from 'bun:test'
import { fireEvent, render, within } from '@testing-library/react'
import { MemoryRouter, useLocation } from 'react-router'
import { MobileDock } from './MobileDock'

function Location() {
  return <output data-testid="location">{useLocation().pathname}</output>
}

test('upcoming mobile sections are visible but cannot navigate', () => {
  const view = render(<MemoryRouter initialEntries={['/tasks']}><MobileDock chatEnabled={false} mailEnabled /><Location /></MemoryRouter>)
  const dock = within(view.getByRole('navigation'))
  const button = dock.getByRole('button', { name: 'Chat' }) as HTMLButtonElement
  expect(button.disabled).toBe(true)
  expect(button.textContent).not.toContain('Soon')
  fireEvent.click(button)
  expect(view.getByTestId('location').textContent).toBe('/tasks')
  expect(dock.queryAllByText('DMs')).toHaveLength(0)
  expect(dock.getAllByRole('link')).toHaveLength(5)
  fireEvent.click(dock.getByRole('link', { name: 'Mail' }))
  expect(view.getByTestId('location').textContent).toBe('/mail')
  fireEvent.click(dock.getByRole('link', { name: 'Docs' }))
  expect(view.getByTestId('location').textContent).toBe('/docs')
  fireEvent.click(dock.getByRole('link', { name: 'Settings' }))
  expect(view.getByTestId('location').textContent).toBe('/settings')
  fireEvent.click(dock.getByRole('link', { name: 'Tasks' }))
  expect(view.getByTestId('location').textContent).toBe('/tasks')
  // Home is active only on its own page
  expect(dock.getByRole('link', { name: 'Home' }).getAttribute('aria-current')).toBeNull()
  fireEvent.click(dock.getByRole('link', { name: 'Home' }))
  expect(view.getByTestId('location').textContent).toBe('/')
  expect(dock.getByRole('link', { name: 'Home' }).getAttribute('aria-current')).toBe('page')
})

test('the dock lists the products in the sidebar order', () => {
  const view = render(<MemoryRouter initialEntries={['/tasks']}><MobileDock chatEnabled mailEnabled /></MemoryRouter>)
  const labels = [...view.container.querySelectorAll('[data-slot="mobile-dock-item"]')].map((item) => item.textContent)
  expect(labels).toEqual(['Home', 'Tasks', 'Docs', 'Chat', 'Mail', 'Settings'])
})

test('Mail is a disabled dock item while Mail is off for the server', () => {
  const view = render(<MemoryRouter initialEntries={['/tasks']}><MobileDock chatEnabled /></MemoryRouter>)
  const dock = within(view.getByRole('navigation'))
  expect((dock.getByRole('button', { name: 'Mail' }) as HTMLButtonElement).disabled).toBe(true)
  expect(dock.queryByRole('link', { name: 'Mail' })).toBeNull()
})

test('in a development build Chat is a dock link', () => {
  const view = render(<MemoryRouter initialEntries={['/tasks']}><MobileDock chatEnabled mailEnabled /><Location /></MemoryRouter>)
  const dock = within(view.getByRole('navigation'))
  expect(dock.getAllByRole('link')).toHaveLength(6)
  fireEvent.click(dock.getByRole('link', { name: 'Chat' }))
  expect(view.getByTestId('location').textContent).toBe('/chat')
  // the chat list keeps the dock
  expect(view.getAllByRole('navigation')).toHaveLength(1)
})

test('the dock is hidden inside a chat conversation', () => {
  for (const path of ['/chat/c1', '/chat/c1/thread/m1', '/chat/unreads', '/chat/threads']) {
    const view = render(<MemoryRouter initialEntries={[path]}><MobileDock chatEnabled /></MemoryRouter>)
    expect(view.queryAllByRole('navigation')).toHaveLength(0)
    view.unmount()
  }
})

test('the Chat dock link shows the unread count and names it', () => {
  const view = render(<MemoryRouter initialEntries={['/tasks']}><MobileDock chatEnabled chatBadge={3} /></MemoryRouter>)
  const dock = within(view.getByRole('navigation'))
  expect(dock.getByRole('link', { name: 'Chat, 3 unread' }).textContent).toContain('3')
  view.unmount()
  // nothing shows for zero, and never on the disabled entry
  const none = render(<MemoryRouter initialEntries={['/tasks']}><MobileDock chatEnabled={false} chatBadge={3} /></MemoryRouter>)
  expect(none.container.querySelectorAll('[data-slot="mobile-dock-badge"]')).toHaveLength(0)
})

test('the Chat dock link shows a dot when chat is unread without a count', () => {
  const view = render(<MemoryRouter initialEntries={['/tasks']}><MobileDock chatEnabled chatUnread /></MemoryRouter>)
  const dock = within(view.getByRole('navigation'))
  expect(dock.getByRole('link', { name: 'Chat, unread' })).toBeTruthy()
  expect(view.container.querySelectorAll('[data-slot="mobile-dock-dot"]')).toHaveLength(1)
  view.unmount()
  // the count wins over the dot
  const counted = render(<MemoryRouter initialEntries={['/tasks']}><MobileDock chatEnabled chatBadge={2} chatUnread /></MemoryRouter>)
  expect(counted.container.querySelectorAll('[data-slot="mobile-dock-dot"]')).toHaveLength(0)
})

test('the Chat dock link shows a wave while a call is live', () => {
  const view = render(<MemoryRouter initialEntries={['/tasks']}><MobileDock chatEnabled chatBadge={2} chatLive="Live call: #general" /></MemoryRouter>)
  expect(within(view.getByRole('navigation')).getByRole('link', { name: 'Chat, 2 unread, Live call: #general' })).toBeTruthy()
  expect(view.container.querySelectorAll('[data-slot="mobile-dock-live"]')).toHaveLength(1)
  view.unmount()
  const none = render(<MemoryRouter initialEntries={['/tasks']}><MobileDock chatEnabled={false} chatLive="Live call: #general" /></MemoryRouter>)
  expect(none.container.querySelectorAll('[data-slot="mobile-dock-live"]')).toHaveLength(0)
})
