import { expect, test } from 'bun:test'
import { HOME_SECTIONS, START_PAGES, moveSection, resolveSections, sectionsToSave, startPageOf } from './home-layout'

const ids = (sections: { id: string }[]) => sections.map((section) => section.id)

test('a saved layout keeps its order and unknown ids, and new sections join at the end', () => {
  const sections = resolveSections({ columns: 2, sections: [{ id: 'docs', hidden: true }, { id: 'later', hidden: false }] })
  expect(ids(sections)).toEqual(['docs', 'later', 'overdue', 'week', 'inbox', 'pages'])
  expect(sections[0]!.hidden).toBeTrue()
  expect(ids(resolveSections({ columns: 2, sections: [] }))).toEqual([...HOME_SECTIONS])
})

test('a move skips the sections this app does not list', () => {
  const sections = resolveSections({ columns: 2, sections: [] })
  // the web does not list `pages`
  const web = (id: string) => id !== 'pages'
  expect(ids(moveSection(sections, 'docs', -1, web))).toEqual(['overdue', 'week', 'docs', 'pages', 'inbox'])
  expect(moveSection(sections, 'overdue', -1, web)).toBe(sections)
  expect(moveSection(sections, 'docs', 1, web)).toBe(sections)
})

test('the device choice wins over the user choice, and a page the app cannot open is Home', () => {
  const layout = { start_page: 'mail', columns: 2, sections: [] }
  expect(startPageOf(null, layout, START_PAGES)).toBe('mail')
  expect(startPageOf('chat', layout, START_PAGES)).toBe('chat')
  expect(startPageOf('chat', layout, ['home', 'tasks'])).toBe('home')
  expect(startPageOf(null, { columns: 2, sections: [] }, START_PAGES)).toBe('home')
  expect(startPageOf('later', layout, START_PAGES)).toBe('home')
})

test('a save leaves out the default sections at the end, and resolveSections adds them back', () => {
  const unknown = Array.from({ length: 31 }, (_, index) => ({ id: `later${index}`, hidden: false }))
  const sections = resolveSections({ columns: 2, sections: [{ id: 'overdue', hidden: false }, ...unknown] })
  const hidden = sections.map((section) => (section.id === 'overdue' ? { ...section, hidden: true } : section))
  const saved = sectionsToSave(hidden)
  expect(saved).toEqual([{ id: 'overdue', hidden: true }, ...unknown])
  expect(resolveSections({ columns: 2, sections: saved })).toEqual(hidden)
  expect(sectionsToSave(resolveSections({ columns: 2, sections: [] }))).toEqual([])
  const moved = moveSection(resolveSections({ columns: 2, sections: [] }), 'docs', -1, () => true)
  expect(ids(sectionsToSave(moved))).toEqual(['overdue', 'week', 'inbox', 'docs'])
  expect(resolveSections({ columns: 2, sections: sectionsToSave(moved) })).toEqual(moved)
})
