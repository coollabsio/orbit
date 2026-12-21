import { expect, test } from 'bun:test'

import { savedViewState, viewSections, type SavedView } from './saved-views'

const view = (id: string, patch: Partial<SavedView> = {}) => ({ id, name: id, description: '', is_favorite: false, favorite_position: null, visibility: 'personal', state: null, ...patch }) as SavedView

test('lists favorites first in their order, then own views, then workspace views', () => {
  const views = [view('w', { visibility: 'workspace' }), view('f2', { is_favorite: true, favorite_position: 2 }), view('m'), view('f1', { is_favorite: true, favorite_position: 1, visibility: 'workspace' })]
  expect(viewSections(views, '').map((section) => [section.key, section.views.map((item) => item.id)])).toEqual([
    ['favorites', ['f1', 'f2']],
    ['mine', ['m']],
    ['workspace', ['w']],
  ])
})

test('a search keeps the views whose name or description match', () => {
  const views = [view('Bugs', { description: 'open defects' }), view('Roadmap')]
  expect(viewSections(views, ' DEFECT').flatMap((section) => section.views.map((item) => item.id))).toEqual(['Bugs'])
  expect(viewSections(views, 'nothing')).toEqual([])
})

test('an unreadable state reads as an empty filter with the default display', () => {
  expect(savedViewState(view('x')).filter).toEqual({ op: 'and', children: [] })
  const state = savedViewState(view('y', { state: { filter: { op: 'or', children: [] }, display: { group_by: 'none' } } as unknown as SavedView['state'] }))
  expect(state.filter.op).toBe('or')
  expect(state.display.group_by).toBe('none')
})
