import { createExtension } from '@blocknote/core'
import type { Node } from '@tiptap/pm/model'
import { Plugin, PluginKey } from '@tiptap/pm/state'
import { Decoration, DecorationSet } from '@tiptap/pm/view'

/** Code reads left to right whatever its comments are written in. */
const FIXED_LTR = new Set(['codeBlock'])

const key = new PluginKey<DecorationSet>('orbitTextDirection')

/**
 * `dir="auto"` on every block: each block takes the direction of its first strong letter, so an Arabic or Hebrew
 * paragraph reads and aligns right to left (list markers and check boxes too) next to English ones. A block with
 * an explicit alignment keeps it.
 */
export function textDirectionDecorations(doc: Node): DecorationSet {
  const decorations: Decoration[] = []
  doc.descendants((node, pos) => {
    if (!node.type.isInGroup('blockContent')) return true
    decorations.push(Decoration.node(pos, pos + node.nodeSize, { dir: FIXED_LTR.has(node.type.name) ? 'ltr' : 'auto' }))
    return false
  })
  return DecorationSet.create(doc, decorations)
}

export function textDirectionExtension() {
  return createExtension({
    key: 'orbitTextDirection',
    prosemirrorPlugins: [
      new Plugin<DecorationSet>({
        key,
        state: {
          init: (_, state) => textDirectionDecorations(state.doc),
          apply: (tr, set) => (tr.docChanged ? textDirectionDecorations(tr.doc) : set),
        },
        props: { decorations: (state) => key.getState(state) },
      }),
    ],
  })
}
