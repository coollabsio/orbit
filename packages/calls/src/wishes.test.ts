import { expect, test } from 'bun:test'
import { layerWishes } from './wishes'

const ids = (count: number) => ['me', ...Array.from({ length: count }, (_, index) => `p${index}`)]

test('the small panel wants only the preview, at a low layer', () => {
  expect(layerWishes({ participants: ids(3), selfId: 'me', view: 'panel', previewId: 'p1' })).toEqual({ p0: 'off', p1: 'l', p2: 'off' })
})

test('a popped-out window wants the preview at a medium layer', () => {
  expect(layerWishes({ participants: ids(2), selfId: 'me', view: 'popout', previewId: 'p0' })).toEqual({ p0: 'm', p1: 'off' })
})

test('the full view: big tiles for two people, smaller as the grid fills', () => {
  expect(layerWishes({ participants: ids(1), selfId: 'me', view: 'full', previewId: null })).toEqual({ p0: 'h' })
  expect(layerWishes({ participants: ids(4), selfId: 'me', view: 'full', previewId: null })).toEqual({ p0: 'm', p1: 'm', p2: 'm', p3: 'm' })
  expect(layerWishes({ participants: ids(8), selfId: 'me', view: 'full', previewId: null }).p7).toBe('l')
})

test('beside a screen share, the people are small', () => {
  expect(layerWishes({ participants: ids(2), selfId: 'me', view: 'full', previewId: null, sharing: true })).toEqual({ p0: 'l', p1: 'l' })
})

test('nothing shown: no video', () => {
  expect(layerWishes({ participants: ids(2), selfId: 'me', view: 'none', previewId: null })).toEqual({ p0: 'off', p1: 'off' })
})
