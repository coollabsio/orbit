import { createExtension } from '@blocknote/core'
import type { Node } from '@tiptap/pm/model'
import { Plugin, PluginKey, type Transaction } from '@tiptap/pm/state'
import { Mapping, StepMap } from '@tiptap/pm/transform'
import { Decoration, DecorationSet } from '@tiptap/pm/view'

/** Code reads left to right whatever its comments are written in. */
const SKIP = new Set(['codeBlock'])

/** A right-to-left letter: Hebrew, Arabic, Syriac, Thaana, NKo, Samaritan, Mandaic and their presentation forms. */
const RTL = /[֐-ࣿיִ-﷿ﹰ-﻿]/

const key = new PluginKey<DecorationSet>('orbitTextDirection')

/**
 * `dir="auto"` on each text block (paragraph, heading, list item, callout, table cell) that holds a right-to-left
 * letter: it takes the direction of its first strong letter, so an Arabic or Hebrew paragraph reads and aligns right
 * to left (list markers and check boxes too) next to English ones. A block with an explicit alignment keeps it.
 * Every other block already reads left to right, so it needs no decoration (a large English page carries none).
 * Blocks whose body is UI (database, file, image, the table grid) keep the page's direction: an Arabic title must
 * not mirror their controls.
 */
export function textDirectionDecorations(doc: Node): DecorationSet {
  return DecorationSet.create(doc, decorate(doc, 0, doc.content.size))
}

/** The decorations of the text blocks that overlap `from`–`to` (or hold it, when the range is empty). */
function decorate(doc: Node, from: number, to: number): Decoration[] {
  const decorations: Decoration[] = []
  doc.nodesBetween(from, to, (node, pos) => {
    if (!node.isTextblock) return true
    if (!SKIP.has(node.type.name) && RTL.test(node.textContent)) decorations.push(Decoration.node(pos, pos + node.nodeSize, { dir: 'auto' }))
    return false
  })
  return decorations
}

/**
 * Decorates again only the text blocks that changed. It finds them by comparing the two pages, not from the
 * transaction's steps: Yjs applies each remote edit and each undo as one replacement of the whole page. Unchanged
 * nodes are the same objects, so the compare skips them. A full rebuild costs time in the square of the page's
 * blocks.
 */
export function updateTextDirection(set: DecorationSet, tr: Transaction): DecorationSet {
  if (!tr.docChanged) return set
  const before = tr.before.content
  const after = tr.doc.content
  const start = before.findDiffStart(after)
  const end = before.findDiffEnd(after)
  if (start === null || !end) return set
  // Before `start`–`oldEnd` became after `start`–`newEnd`. With repeated content the two ends can be before `start`.
  const overlap = Math.max(0, start - Math.min(end.a, end.b))
  const oldEnd = end.a + overlap
  const newEnd = end.b + overlap
  const mapped = set.map(new Mapping([new StepMap([start, oldEnd - start, newEnd - start])]), tr.doc)
  // The same blocks `decorate` visits: those that overlap the range, or hold it when it is empty.
  const stale = mapped.find(start, newEnd).filter((decoration) => decoration.from < newEnd && decoration.to > start)
  return mapped.remove(stale).add(tr.doc, decorate(tr.doc, start, newEnd))
}

export function textDirectionExtension() {
  return createExtension({
    key: 'orbitTextDirection',
    prosemirrorPlugins: [
      new Plugin<DecorationSet>({
        key,
        state: {
          init: (_, state) => textDirectionDecorations(state.doc),
          apply: (tr, set) => updateTextDirection(set, tr),
        },
        props: { decorations: (state) => key.getState(state) },
      }),
    ],
  })
}
